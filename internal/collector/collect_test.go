package collector

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/firebolt-db/otel-exporter/internal/fetcher"
)

func Test_Collector_Start(t *testing.T) {
	t.Parallel()

	acctName := "acct"
	f := newFetcherMock()
	exp := newExporterMock()
	c, err := NewCollector(f, []string{acctName}, WithExporter(exp), WithExportInterval(30*time.Millisecond))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	t.Cleanup(cancel)

	interval := 25 * time.Millisecond

	eng := []fetcher.Engine{
		{Name: "engine1", Status: "RUNNING"},
		{Name: "engine2", Status: "RESIZING"},
	}
	f.fetchEnginesFn = func(ctx context.Context, accountName string) ([]fetcher.Engine, error) {
		require.Equal(t, acctName, accountName)
		return eng, nil
	}
	rCh := make(chan fetcher.EngineRuntimePoint)
	f.fetchRuntimePointsFn = func(ctx context.Context, account string, engines []fetcher.Engine, since, till time.Time) <-chan fetcher.EngineRuntimePoint {
		require.Equal(t, acctName, account)
		require.Equal(t, eng, engines)
		return rCh
	}
	qhCh := make(chan fetcher.QueryHistoryPoint)
	f.fetchQueryHistoryPointsFn = func(ctx context.Context, account string, engines []fetcher.Engine, since, till time.Time) <-chan fetcher.QueryHistoryPoint {
		require.Equal(t, acctName, account)
		require.Equal(t, eng, engines)
		return qhCh
	}
	mCh := make(chan fetcher.EngineMeteringPoint)
	f.fetchMeteringPointsFn = func(ctx context.Context, account string, engine fetcher.Engine, since, till time.Time) <-chan fetcher.EngineMeteringPoint {
		require.Equal(t, acctName, account)
		return mCh
	}
	exportCalled := atomic.Bool{}
	exportCalled.Store(false)
	exp.exportFn = func(ctx context.Context, metrics *metricdata.ResourceMetrics) error {
		require.NotNil(t, metrics)
		require.Equal(t, semconv.SchemaURL, metrics.Resource.SchemaURL())
		attrs := metrics.Resource.Attributes()
		require.Contains(t, attrs, attribute.Key("service.name").String(serviceName))
		require.Contains(t, attrs, attribute.Key("service.version").String(Version))
		require.NotEmpty(t, metrics.ScopeMetrics)

		exportCalled.Store(true)
		return nil
	}

	// push some data as metrics
	sentCh := make(chan struct{})
	go func() {
		rCh <- fetcher.EngineRuntimePoint{
			EngineName:   "eng1",
			EngineStatus: "RUNNING",
			EventTime:    sql.Null[time.Time]{Valid: true, V: time.Now()},
			CPUUsed:      sql.NullFloat64{Valid: true, Float64: 10},
		}

		qhCh <- fetcher.QueryHistoryPoint{
			EngineName:           "eng2",
			EngineStatus:         "RESIZING",
			DurationMicroSeconds: sql.NullInt64{Valid: true, Int64: 10},
		}

		mCh <- fetcher.EngineMeteringPoint{
			EngineName:  "eng1",
			ConsumedFBU: sql.NullFloat64{Valid: true, Float64: 5.5},
		}
		sentCh <- struct{}{}
	}()

	doneCh := make(chan struct{})
	go func() {
		err := c.Start(ctx, interval)
		require.NoError(t, err)
		doneCh <- struct{}{}
	}()

	<-sentCh
	close(rCh)
	close(qhCh)
	close(mCh)
	<-doneCh

	require.Eventually(t, func() bool {
		return exportCalled.Load()
	}, 1000*time.Millisecond, 10*time.Millisecond)
}

func Test_Collector_QueryHistory_ExcludedAttributes(t *testing.T) {
	t.Parallel()

	users := []string{"user_1", "user_2", "user_3"}

	tests := []struct {
		name               string
		excludedAttributes []string
		wantSeries         int
		wantUserName       bool
	}{
		{name: "user name kept by default", wantSeries: 3, wantUserName: true},
		{name: "user name excluded", excludedAttributes: []string{"firebolt.user.name"}, wantSeries: 1, wantUserName: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			series, scannedRows := collectQueryHistoryForUsers(t, tt.excludedAttributes, users)

			// all 10 query history instruments are reported
			require.Len(t, series, 10)

			for name, sets := range series {
				require.Len(t, sets, tt.wantSeries, name)

				for _, attrs := range sets {
					_, hasUser := attrs.Value("firebolt.user.name")
					require.Equal(t, tt.wantUserName, hasUser, name)

					account, ok := attrs.Value("firebolt.account.name")
					require.True(t, ok, name)
					require.Equal(t, "acct", account.AsString(), name)
				}
			}

			// totals are the same whether or not the user name is reported
			require.Equal(t, int64(30), scannedRows)
		})
	}
}

// collectQueryHistoryForUsers runs one query history collection through the collector, where each user ran
// one query that scanned 10 rows. It returns the attribute sets of the exported query history data points
// per metric name, and the exported total of scanned rows.
func collectQueryHistoryForUsers(t *testing.T, excludedAttributes []string, users []string) (map[string][]attribute.Set, int64) {
	t.Helper()

	var (
		mu          sync.Mutex
		series      map[string][]attribute.Set
		scannedRows int64
	)

	exp := newExporterMock()
	exp.exportFn = func(ctx context.Context, rm *metricdata.ResourceMetrics) error {
		mu.Lock()
		defer mu.Unlock()

		// the SDK reuses export buffers, so only immutable values are kept here
		for _, sm := range rm.ScopeMetrics {
			if sm.Scope.Name != "firebolt.engine.query_history" {
				continue
			}

			series = map[string][]attribute.Set{}
			scannedRows = 0

			for _, m := range sm.Metrics {
				switch data := m.Data.(type) {
				case metricdata.Sum[int64]:
					for _, dp := range data.DataPoints {
						series[m.Name] = append(series[m.Name], dp.Attributes)
						if m.Name == "firebolt.query.scanned.rows" {
							scannedRows += dp.Value
						}
					}
				case metricdata.Sum[float64]:
					for _, dp := range data.DataPoints {
						series[m.Name] = append(series[m.Name], dp.Attributes)
					}
				case metricdata.Histogram[float64]:
					for _, dp := range data.DataPoints {
						series[m.Name] = append(series[m.Name], dp.Attributes)
					}
				default:
					return fmt.Errorf("unexpected data type %T for metric %s", m.Data, m.Name)
				}
			}
		}

		return nil
	}

	f := newFetcherMock()
	f.fetchQueryHistoryPointsFn = func(ctx context.Context, account string, engines []fetcher.Engine, since, till time.Time) <-chan fetcher.QueryHistoryPoint {
		ch := make(chan fetcher.QueryHistoryPoint, len(users))
		for _, user := range users {
			ch <- fetcher.QueryHistoryPoint{
				EngineName:           "engine1",
				EngineStatus:         "RUNNING",
				UserName:             sql.NullString{Valid: true, String: user},
				Status:               sql.NullString{Valid: true, String: "ENDED_SUCCESSFULLY"},
				DurationMicroSeconds: sql.NullInt64{Valid: true, Int64: 1000},
				ScannedRows:          sql.NullInt64{Valid: true, Int64: 10},
			}
		}
		close(ch)
		return ch
	}

	col, err := NewCollector(f, []string{"acct"},
		WithExporter(exp),
		WithExcludedAttributes(excludedAttributes),
	)
	require.NoError(t, err)

	c := col.(*collector)
	t.Cleanup(func() {
		_ = c.Close(context.Background())
	})

	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(1)
	c.collectQueryHistoryMetrics(ctx, &wg, "acct", []fetcher.Engine{{Name: "engine1", Status: "RUNNING"}},
		time.Now().Add(-time.Minute), time.Now())
	wg.Wait()

	require.NoError(t, c.meterProvider.ForceFlush(ctx))

	mu.Lock()
	defer mu.Unlock()

	require.NotNil(t, series, "query history metrics were not exported")

	return series, scannedRows
}
