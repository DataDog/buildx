package commands

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/cli/cli/command"
	"github.com/moby/buildkit/util/tracing/detect"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestBuildStartupExportsEarlyFailure(t *testing.T) {
	exporter := &createSpanExporter{tracetest.NewInMemoryExporter()}
	detect.Register("buildx-startup-command-test", detect.TraceExporterDetector(func() (sdktrace.SpanExporter, error) {
		if os.Getenv("OTEL_TRACES_EXPORTER") != "buildx-startup-command-test" {
			return nil, nil
		}
		return exporter, nil
	}), 1000)
	t.Setenv("CI", "true")
	t.Setenv("HOST_IP", "127.0.0.1")
	// detect.Resource caches process-wide resource identity; use the same CI
	// identity as the create command export test in this test binary.
	t.Setenv("CI_JOB_ID", "create-test")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "buildx-startup-command-test")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")
	config := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(config, []byte("invalid config directory"), 0600))
	t.Setenv("BUILDX_CONFIG", config)
	cli, err := command.NewDockerCli()
	require.NoError(t, err)
	err = runBuild(context.Background(), cli, nil, buildOptions{
		builder:     "missing-startup-test-builder",
		contextPath: ".",
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "not a directory")
	var startups []tracetest.SpanStub
	for _, span := range exporter.GetSpans() {
		if span.Name == "buildx.build.startup" {
			startups = append(startups, span)
		}
	}
	require.Len(t, startups, 1, "an early handler failure must be exported before command shutdown")
	attrs := attribute.NewSet(startups[0].Attributes...)
	outcome, ok := attrs.Value("buildx.startup.outcome")
	require.True(t, ok)
	require.Equal(t, "error", outcome.AsString())
	require.False(t, startups[0].EndTime.Before(startups[0].StartTime))
}
