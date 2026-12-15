package otel

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type (
	// Option allows to configure the OpenTelemetry initialization
	Option func(*config)
	// TracerProviderOption allows to configure the tracer provider
	TracerProviderOption func(providerConfig *tracerProviderConfig)
	// MeterProviderOption allows to configure the meter provider
	MeterProviderOption func(providerConfig *meterProviderConfig)
	// SpanExporter can be used to set a custom span exporter (e.g. for testing purposes)
	SpanExporter = sdktrace.SpanExporter
)

// WithRetryConfig allows to set the retry configuration
func WithRetryConfig(rc RetryConfig) Option {
	return func(c *config) {
		c.retryConfig = &rc
	}
}

// WithInsecure allows to set the GRPC connection to be insecure
func WithInsecure() Option {
	return func(c *config) {
		// Note the use of insecure transport here. TLS is recommended in production.
		c.withInsecure = true
	}
}

// WithTextMapPropagator allows to set the text map propagator
// e.g. propagation.TraceContext{}
func WithTextMapPropagator(tmp propagation.TextMapPropagator) Option {
	return func(c *config) {
		c.tracerProviderConfig.textMapPropagator = tmp
	}
}

// WithCustomTracerProvider forces the usage of a custom exporter for the tracer provider
func WithCustomTracerProvider(se SpanExporter, opts ...TracerProviderOption) Option {
	return func(c *config) {
		c.tracerProviderConfig.enabled = true
		c.tracerProviderConfig.customSpanExporter = se
		for _, opt := range opts {
			opt(&c.tracerProviderConfig)
		}
	}
}

// WithTracerProvider allows to set the tracer provider and specify if it should be the global one
func WithTracerProvider(endpoint string, opts ...TracerProviderOption) Option {
	return func(c *config) {
		c.tracerProviderConfig.enabled = true
		c.tracesEndpoint = endpoint
		for _, opt := range opts {
			opt(&c.tracerProviderConfig)
		}
	}
}

// WithTracingSamplingRate allows to set the sampling rate for the tracer provider
// samplingRate >= 1 will always sample.
// samplingRate < 0 is treated as zero.
func WithTracingSamplingRate(rate float64) TracerProviderOption {
	return func(c *tracerProviderConfig) {
		c.samplingRate = rate
	}
}

// WithTracingSyncer lets you register the exporter with a synchronous SimpleSpanProcessor (e.g. instead of a batching
// asynchronous one).
// NOT RECOMMENDED FOR PRODUCTION USE (use for testing and debugging only).
func WithTracingSyncer() TracerProviderOption {
	return func(c *tracerProviderConfig) {
		c.withSyncer = true
	}
}

// WithOTLPHTTP configures the tracer provider to use OTLP over HTTP instead of gRPC.
// The endpoint should be in the format "host:port" (without scheme).
func WithOTLPHTTP() TracerProviderOption {
	return func(c *tracerProviderConfig) {
		c.withOTLPHTTP = true
	}
}

// WithGlobalTracerProvider allows to set the tracer provider as the global one
func WithGlobalTracerProvider() TracerProviderOption {
	return func(c *tracerProviderConfig) {
		c.global = true
	}
}

// WithMeterProvider allows to set the meter provider and specify if it should be the global one plus other options.
func WithMeterProvider(opts ...MeterProviderOption) Option {
	return func(c *config) {
		c.meterProviderConfig.enabled = true
		for _, opt := range opts {
			opt(&c.meterProviderConfig)
		}
	}
}

// WithGlobalMeterProvider allows to set the meter provider as the global one
func WithGlobalMeterProvider() MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.global = true
	}
}

// WithGRPCMeterProvider allows to set the meter provider to use GRPC
func WithGRPCMeterProvider(grpcEndpoint string) MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.grpcEndpoint = &grpcEndpoint
	}
}

// WithMeterProviderExportsInterval configures the intervening time between exports (if less than or equal to zero,
// 60 seconds is used)
func WithMeterProviderExportsInterval(interval time.Duration) MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.exportsInterval = interval
	}
}

// WithPrometheusExporter allows to enable the Prometheus exporter
func WithPrometheusExporter(registerer prometheus.Registerer) MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.prometheusRegisterer = registerer
	}
}

// WithCardinalityLimit sets the global cardinality limit for the MeterProvider.
// A positive value caps the number of unique attribute sets per instrument per collect cycle.
// Zero or a negative value disables the limit.
func WithCardinalityLimit(limit int) MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.cardinalityLimit = &limit
	}
}

// WithDefaultHistogramBucketBoundaries lets you overwrite the default buckets for all histograms.
func WithDefaultHistogramBucketBoundaries(boundaries []float64) MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.defaultHistogramBuckets = sdkmetric.NewView(
			sdkmetric.Instrument{
				Kind: sdkmetric.InstrumentKindHistogram,
			},
			sdkmetric.Stream{
				Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
					Boundaries: boundaries,
				},
			},
		)
	}
}

// WithHistogramBucketBoundaries allows the creation of a view to overwrite the default buckets of a given histogram.
// meterName is optional.
func WithHistogramBucketBoundaries(instrumentName, meterName string, boundaries []float64) MeterProviderOption {
	var scope instrumentation.Scope
	if meterName != "" {
		scope.Name = meterName
	}
	newView := sdkmetric.NewView(
		sdkmetric.Instrument{
			Name:  instrumentName,
			Scope: scope,
			Kind:  sdkmetric.InstrumentKindHistogram,
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: boundaries,
			},
		},
	)
	return func(c *meterProviderConfig) {
		c.views = append(c.views, newView)
	}
}

// WithDefaultExponentialHistogram configures all histograms to use exponential bucketing.
// Exponential histograms provide better accuracy and lower memory usage for high-dynamic-range metrics.
// maxSize controls the maximum number of buckets (default: 160, min: 1, max: 160).
// maxScale is the starting (highest) resolution the SDK downscales from; OTel accepts [-10, 20], but the
// Prometheus exporter caps native-histogram schema at 8 and downscales anything higher at export, so values
// above 8 only waste aggregation work. 0 means scale 0 (coarse 2x buckets); 8 is the finest Prometheus resolution.
// See https://github.com/open-telemetry/opentelemetry-go/blob/sdk/metric/v1.43.0/sdk/metric/aggregation.go#L145-L153
func WithDefaultExponentialHistogram(maxSize, maxScale int32) MeterProviderOption {
	return func(c *meterProviderConfig) {
		c.defaultHistogramBuckets = sdkmetric.NewView(
			sdkmetric.Instrument{
				Kind: sdkmetric.InstrumentKindHistogram,
			},
			sdkmetric.Stream{
				Aggregation: sdkmetric.AggregationBase2ExponentialHistogram{
					MaxSize:  maxSize,
					MaxScale: maxScale,
				},
			},
		)
	}
}

// WithExponentialHistogram configures a specific histogram to use exponential bucketing.
// Exponential histograms provide better accuracy and lower memory usage for high-dynamic-range metrics.
// meterName is optional.
// maxSize controls the maximum number of buckets (default: 160, min: 1, max: 160).
// maxScale is the starting (highest) resolution; OTel accepts [-10, 20], but the Prometheus exporter caps
// native-histogram schema at 8 and downscales anything higher at export, so values above 8 only waste
// aggregation work. 0 means scale 0 (coarse 2x buckets); 8 is the finest Prometheus resolution.
// See WithDefaultExponentialHistogram.
func WithExponentialHistogram(instrumentName, meterName string, maxSize, maxScale int32) MeterProviderOption {
	var scope instrumentation.Scope
	if meterName != "" {
		scope.Name = meterName
	}
	newView := sdkmetric.NewView(
		sdkmetric.Instrument{
			Name:  instrumentName,
			Scope: scope,
			Kind:  sdkmetric.InstrumentKindHistogram,
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationBase2ExponentialHistogram{
				MaxSize:  maxSize,
				MaxScale: maxScale,
			},
		},
	)
	return func(c *meterProviderConfig) {
		c.views = append(c.views, newView)
	}
}

// WithLogger allows to set the logger
func WithLogger(l logger) Option {
	return func(c *config) { c.logger = l }
}
