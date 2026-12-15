package stats

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/config"
	"github.com/rudderlabs/rudder-go-kit/logger"
	"github.com/rudderlabs/rudder-go-kit/stats/metric"
)

func TestOTelMetricsCardinalityLimit(t *testing.T) {
	const (
		metricName   = "cardinality_limit_test_counter"
		sdkDefault   = 2000
		aboveDefault = 2005
	)

	unsetEnv := func(t *testing.T, key string) {
		t.Helper()
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}

	newTestConfig := func(t *testing.T, opts ...config.Opt) *config.Config {
		t.Helper()
		t.Setenv("CONFIG_PATH", filepath.Join(t.TempDir(), "missing.yaml"))
		return config.New(opts...)
	}

	newYAMLConfig := func(t *testing.T, yamlBody string, opts ...config.Opt) *config.Config {
		t.Helper()
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(yamlBody), 0o600))
		t.Setenv("CONFIG_PATH", cfgPath)
		return config.New(opts...)
	}

	pinFixture := func(conf *config.Config) {
		conf.Set("enableStats", true)
		conf.Set("statsExcludedTags", []string{})
		conf.Set("OpenTelemetry.enabled", true)
		conf.Set("OpenTelemetry.traces.endpoint", "")
		conf.Set("OpenTelemetry.metrics.endpoint", "")
		conf.Set("OpenTelemetry.metrics.prometheus.enabled", true)
		conf.Set("OpenTelemetry.metrics.prometheus.port", 0)
		conf.Set("RuntimeStats.enabled", false)
	}

	gatherCounter := func(t *testing.T, reg *prometheus.Registry) (series int, hasOverflow bool) {
		t.Helper()
		families, err := reg.Gather()
		require.NoError(t, err)

		var found *dto.MetricFamily
		for _, f := range families {
			if f.GetName() == metricName {
				found = f
				break
			}
		}
		require.NotNil(t, found, "expected metric %s in Prometheus scrape", metricName)

		for _, m := range found.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "otel_metric_overflow" && lp.GetValue() == "true" {
					hasOverflow = true
				}
			}
		}
		return len(found.GetMetric()), hasOverflow
	}

	collectCounter := func(t *testing.T, conf *config.Config, seriesCount int, opts ...Option) (series int, hasOverflow bool) {
		t.Helper()

		reg := prometheus.NewRegistry()
		pinFixture(conf)

		allOpts := append([]Option{WithPrometheusRegistry(reg, reg)}, opts...)
		s := NewStats(conf, logger.NewFactory(conf), metric.NewManager(), allOpts...)
		require.NoError(t, s.Start(context.Background(), DefaultGoRoutineFactory))
		t.Cleanup(s.Stop)

		for i := range seriesCount {
			s.NewTaggedStat(metricName, CountType, Tags{"source": strconv.Itoa(i)}).Increment()
		}

		return gatherCounter(t, reg)
	}

	t.Run("default uses OTel SDK limit of 2000", func(t *testing.T) {
		unsetEnv(t, "OTEL_GO_X_CARDINALITY_LIMIT")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		series, hasOverflow := collectCounter(t, newTestConfig(t), aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})

	t.Run("positive OTEL_GO_X_CARDINALITY_LIMIT raises cap above SDK default", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "2010")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		series, hasOverflow := collectCounter(t, newTestConfig(t), aboveDefault)
		require.Equal(t, aboveDefault, series)
		require.False(t, hasOverflow)
	})

	t.Run("positive OTEL_GO_X_CARDINALITY_LIMIT with whitespace enforces lower cap", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", " 5 ")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		series, hasOverflow := collectCounter(t, newTestConfig(t), 8)
		require.Equal(t, 5, series)
		require.True(t, hasOverflow)
	})

	t.Run("zero OTEL_GO_X_CARDINALITY_LIMIT disables limit", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "0")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		series, hasOverflow := collectCounter(t, newTestConfig(t), aboveDefault)
		require.Equal(t, aboveDefault, series)
		require.False(t, hasOverflow)
	})

	t.Run("negative OTEL_GO_X_CARDINALITY_LIMIT disables limit", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "-1")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		series, hasOverflow := collectCounter(t, newTestConfig(t), aboveDefault)
		require.Equal(t, aboveDefault, series)
		require.False(t, hasOverflow)
	})

	t.Run("unprefixed OTEL_GO_X_CARDINALITY_LIMIT works with custom env prefix and late env update before Start", func(t *testing.T) {
		unsetEnv(t, "OTEL_GO_X_CARDINALITY_LIMIT")
		unsetEnv(t, "INGESTION_SVC_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newTestConfig(t, config.WithEnvPrefix("INGESTION_SVC"))
		reg := prometheus.NewRegistry()
		pinFixture(conf)

		s := NewStats(conf, logger.NewFactory(conf), metric.NewManager(), WithPrometheusRegistry(reg, reg))
		// Set env var after NewStats and before Start to match OTel v1.47.0 provider creation timing.
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "5")
		require.NoError(t, s.Start(context.Background(), DefaultGoRoutineFactory))
		t.Cleanup(s.Stop)

		for i := range 8 {
			s.NewTaggedStat(metricName, CountType, Tags{"source": strconv.Itoa(i)}).Increment()
		}

		series, hasOverflow := gatherCounter(t, reg)
		require.Equal(t, 5, series)
		require.True(t, hasOverflow)
	})

	t.Run("YAML OTEL_GO_X_CARDINALITY_LIMIT does not disable cap when env var is unset", func(t *testing.T) {
		unsetEnv(t, "OTEL_GO_X_CARDINALITY_LIMIT")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newYAMLConfig(t, "OTEL_GO_X_CARDINALITY_LIMIT: 0\n")

		series, hasOverflow := collectCounter(t, conf, aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})

	t.Run("explicit config key overrides OTEL_GO_X_CARDINALITY_LIMIT", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "2010")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newTestConfig(t)
		conf.Set("OpenTelemetry.metrics.cardinalityLimit", 5)

		series, hasOverflow := collectCounter(t, conf, 8)
		require.Equal(t, 5, series)
		require.True(t, hasOverflow)
	})

	t.Run("explicit config key set to zero disables limit even when env is set", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "5")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newTestConfig(t)
		conf.Set("OpenTelemetry.metrics.cardinalityLimit", 0)

		series, hasOverflow := collectCounter(t, conf, aboveDefault)
		require.Equal(t, aboveDefault, series)
		require.False(t, hasOverflow)
	})

	t.Run("prefixed config env var overrides OTEL_GO_X_CARDINALITY_LIMIT", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "2010")
		t.Setenv("RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT", "4")

		series, hasOverflow := collectCounter(t, newTestConfig(t), 8)
		require.Equal(t, 4, series)
		require.True(t, hasOverflow)
	})

	t.Run("WithCardinalityLimit option overrides config key and env", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "2010")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newTestConfig(t)
		conf.Set("OpenTelemetry.metrics.cardinalityLimit", 100)

		series, hasOverflow := collectCounter(t, conf, 8, WithCardinalityLimit(3))
		require.Equal(t, 3, series)
		require.True(t, hasOverflow)
	})

	t.Run("invalid OTEL_GO_X_CARDINALITY_LIMIT falls back to SDK default 2000", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "not-a-number")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		series, hasOverflow := collectCounter(t, newTestConfig(t), aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})

	t.Run("invalid string config key falls back to SDK default 2000 instead of env or unlimited", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "0")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newTestConfig(t)
		conf.Set("OpenTelemetry.metrics.cardinalityLimit", "abc")

		series, hasOverflow := collectCounter(t, conf, aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})

	t.Run("blank YAML config string falls back to SDK default 2000 instead of legacy env", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "0")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newYAMLConfig(t, "OpenTelemetry:\n  metrics:\n    cardinalityLimit: \" \"\n")

		series, hasOverflow := collectCounter(t, conf, aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})

	t.Run("YAML list config value falls back to SDK default 2000 instead of legacy env", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "0")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newYAMLConfig(t, "OpenTelemetry:\n  metrics:\n    cardinalityLimit: [5]\n")

		series, hasOverflow := collectCounter(t, conf, aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})

	t.Run("YAML float 0.0 config value falls back to SDK default 2000 instead of unlimited", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_CARDINALITY_LIMIT", "0")
		unsetEnv(t, "RSERVER_OPEN_TELEMETRY_METRICS_CARDINALITY_LIMIT")

		conf := newYAMLConfig(t, "OpenTelemetry:\n  metrics:\n    cardinalityLimit: 0.0\n")

		series, hasOverflow := collectCounter(t, conf, aboveDefault)
		require.Equal(t, sdkDefault, series)
		require.True(t, hasOverflow)
	})
}
