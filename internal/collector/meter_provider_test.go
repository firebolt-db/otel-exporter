package collector

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func Test_excludedAttributesView_NoKeys(t *testing.T) {
	t.Parallel()

	require.Nil(t, excludedAttributesView(nil))
	require.Nil(t, excludedAttributesView([]string{}))
	require.Nil(t, excludedAttributesView([]string{"", "  "}))
}

func Test_excludedAttributesView_DropsAttributeAndMergesSeries(t *testing.T) {
	t.Parallel()

	view := excludedAttributesView([]string{" firebolt.user.name "})
	require.NotNil(t, view)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithView(view))

	counter, err := mp.Meter("firebolt.engine.query_history").Int64Counter("firebolt.query.scanned.rows")
	require.NoError(t, err)

	histogram, err := mp.Meter("firebolt.engine.query_history").Float64Histogram("firebolt.query.duration")
	require.NoError(t, err)

	ctx := context.Background()
	for _, user := range []string{"user_1", "user_2", "user_3"} {
		attrs := otelmetric.WithAttributes(
			attribute.String("firebolt.account.name", "acc1"),
			attribute.String("firebolt.user.name", user),
		)
		counter.Add(ctx, 10, attrs)
		histogram.Record(ctx, 1.5, attrs)
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 2)

	for _, m := range rm.ScopeMetrics[0].Metrics {
		var attrs attribute.Set

		switch data := m.Data.(type) {
		case metricdata.Sum[int64]:
			// measurements of all three users are merged into one series
			require.Len(t, data.DataPoints, 1)
			require.Equal(t, int64(30), data.DataPoints[0].Value)
			attrs = data.DataPoints[0].Attributes
		case metricdata.Histogram[float64]:
			require.Len(t, data.DataPoints, 1)
			require.Equal(t, uint64(3), data.DataPoints[0].Count)
			attrs = data.DataPoints[0].Attributes
		default:
			t.Fatalf("unexpected metric data type %T", m.Data)
		}

		_, hasUser := attrs.Value("firebolt.user.name")
		require.False(t, hasUser)

		account, hasAccount := attrs.Value("firebolt.account.name")
		require.True(t, hasAccount)
		require.Equal(t, "acc1", account.AsString())
	}
}
