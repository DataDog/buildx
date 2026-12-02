package progress

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/docker/buildx/util/tracing"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type startupCollector struct {
	collectortrace.UnimplementedTraceServiceServer
	mu       sync.Mutex
	requests []*collectortrace.ExportTraceServiceRequest
}

func (c *startupCollector) Export(_ context.Context, req *collectortrace.ExportTraceServiceRequest) (*collectortrace.ExportTraceServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	return &collectortrace.ExportTraceServiceResponse{}, nil
}

func wireAttribute(attrs []*commonpb.KeyValue, key string) string {
	for _, attr := range attrs {
		if attr.Key == key {
			return attr.Value.GetStringValue()
		}
	}
	return ""
}

// Verify the SLO inputs on the actual OTLP wire, including command-exit flush.
// A quick failure must be bad even though its duration is below five seconds.
func TestBuildStartupOTLPExport(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	collector := &startupCollector{}
	server := grpc.NewServer()
	collectortrace.RegisterTraceServiceServer(server, collector)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	t.Setenv("CI", "true")
	t.Setenv("CI_JOB_ID", "startup-export-test")
	t.Setenv("OTEL_SERVICE_NAME", "buildx")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=staging")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+listener.Addr().String())
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")

	for _, tc := range []struct {
		name, driver, outcome string
		elapsed               time.Duration
		progress              bool
		err                   error
		good, bad             bool
	}{
		{name: "fast_remote", driver: "remote", outcome: "first_progress", progress: true, good: true},
		{name: "slow_remote", driver: "remote", outcome: "first_progress", elapsed: 6 * time.Second, progress: true, bad: true},
		{name: "cached_kubernetes", driver: "kubernetes", outcome: "first_progress", progress: true, good: true},
		{name: "failed_before_driver_lookup", outcome: "error", err: errors.New("builder lookup failed"), bad: true},
		{name: "deadline", outcome: "deadline_exceeded", err: context.DeadlineExceeded, bad: true},
		{name: "canceled", outcome: "canceled", err: context.Canceled, bad: true},
		{name: "grpc_canceled", outcome: "canceled", err: status.Error(grpccodes.Canceled, "context canceled"), bad: true},
		{name: "grpc_deadline", outcome: "deadline_exceeded", err: status.Error(grpccodes.DeadlineExceeded, "deadline exceeded"), bad: true},
		{name: "build_fails_after_fast_start", driver: "remote", outcome: "first_progress", progress: true, err: errors.New("Dockerfile failed"), good: true},
		{name: "no_progress", driver: "remote", outcome: "completed_without_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, end, err := tracing.TraceCurrentCommand(context.Background(), []string{"build", "."})
			require.NoError(t, err)
			ctx, finish := TrackBuildStartup(ctx, time.Now().Add(-tc.elapsed))
			if tc.driver != "" {
				SetBuildStartupDriver(ctx, tc.driver)
			}
			if tc.progress {
				now := time.Now()
				WithBuildStartup(ctx, discardStartupWriter{}).Write(&client.SolveStatus{Vertexes: []*client.Vertex{{Started: &now, Cached: true}}})
			}
			finish(tc.err)
			end(tc.err)

			collector.mu.Lock()
			requests := collector.requests
			collector.requests = nil
			collector.mu.Unlock()
			var startups []*tracepb.Span
			for _, req := range requests {
				for _, rs := range req.ResourceSpans {
					require.Equal(t, "buildx", wireAttribute(rs.Resource.Attributes, "service.name"))
					require.Equal(t, "startup-export-test", wireAttribute(rs.Resource.Attributes, "ci.job.id"))
					for _, scope := range rs.ScopeSpans {
						for _, span := range scope.Spans {
							if span.Name == "buildx.build.startup" {
								startups = append(startups, span)
							}
						}
					}
				}
			}
			require.Len(t, startups, 1)
			span := startups[0]
			require.Equal(t, tc.outcome, wireAttribute(span.Attributes, "buildx.startup.outcome"))
			require.Equal(t, tc.driver, wireAttribute(span.Attributes, "driver"))
			require.GreaterOrEqual(t, span.EndTimeUnixNano, span.StartTimeUnixNano)
			duration := time.Duration(span.EndTimeUnixNano - span.StartTimeUnixNano)
			good := tc.outcome == "first_progress" && duration < 5*time.Second
			bad := (tc.outcome == "first_progress" && duration >= 5*time.Second) || tc.outcome == "error" || tc.outcome == "deadline_exceeded" || tc.outcome == "canceled"
			require.Equal(t, tc.good, good)
			require.Equal(t, tc.bad, bad)
			t.Logf("OTLP outcome=%s driver=%q duration=%s good=%t bad=%t", tc.outcome, tc.driver, duration, good, bad)
		})
	}
}
