package collector

import (
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

const (
	serviceName = "firebolt-otel-exporter"
)

var Version = "v0.0.0-dev"

// newMeterProvider create a new opentelemetry meter provider, and instruments it with basic resource.
// Attribute keys listed in excludedAttributes are dropped from all the reported metrics.
func newMeterProvider(exporter metric.Exporter, interval time.Duration, excludedAttributes []string) (*metric.MeterProvider, error) {
	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(Version),
		),
	)
	if err != nil {
		return nil, err
	}

	opts := []metric.Option{
		metric.WithResource(res),
		metric.WithReader(
			metric.NewPeriodicReader(exporter,
				metric.WithInterval(interval),
			),
		),
	}

	if view := excludedAttributesView(excludedAttributes); view != nil {
		opts = append(opts, metric.WithView(view))
	}

	return metric.NewMeterProvider(opts...), nil
}

// excludedAttributesView returns a view that drops the provided attribute keys from every instrument,
// or nil if no keys are provided. Measurements that differ only by a dropped attribute are aggregated
// into a single time series, so counters and histograms keep correct totals. Gauges keep only the last
// recorded value, so attributes that gauges rely on, such as firebolt.engine.name, should not be excluded.
func excludedAttributesView(keys []string) metric.View {
	deny := make([]attribute.Key, 0, len(keys))
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			deny = append(deny, attribute.Key(k))
		}
	}

	if len(deny) == 0 {
		return nil
	}

	return metric.NewView(
		metric.Instrument{Name: "*"},
		metric.Stream{AttributeFilter: attribute.NewDenyKeysFilter(deny...)},
	)
}
