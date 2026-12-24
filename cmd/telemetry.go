package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-toolkit/telemetry/logging"
	"github.com/giantswarm/mcp-toolkit/telemetry/metrics"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	"github.com/giantswarm/mcp-toolkit/toolpolicy"
	policymcpgo "github.com/giantswarm/mcp-toolkit/toolpolicy/mcpgo"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const serviceName = "marge"

// initTelemetry installs the OpenTelemetry tracer and meter providers the
// standard OTEL_* variables configure. OTEL_METRICS_EXPORTER=prometheus
// serves /metrics on OTEL_EXPORTER_PROMETHEUS_PORT; traces go to
// OTEL_EXPORTER_OTLP_ENDPOINT when it is set. A tracing setup failure only
// costs the traces; a metrics setup failure stops the server. The returned
// function flushes traces, metrics and logs.
func initTelemetry(ctx context.Context) (func(), error) {
	shutdownTracing, err := tracing.Init(ctx, tracing.WithServiceName(serviceName), tracing.WithServiceVersion(version))
	if err != nil {
		slog.Warn("tracing setup failed; serving without traces", "error", err)
		shutdownTracing = func(context.Context) error { return nil }
	}
	shutdownMetrics, err := metrics.Init(ctx, metrics.WithServiceName(serviceName), metrics.WithServiceVersion(version))
	if err != nil {
		flush(shutdownTracing)
		return nil, fmt.Errorf("metrics: %w", err)
	}
	logger := slog.New(logging.WithTraceContextAttrs(slog.NewJSONHandler(os.Stderr, nil)))
	var shutdownLogging logging.Shutdown
	if exporter := os.Getenv("OTEL_LOGS_EXPORTER"); exporter != "none" && (exporter != "" || os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") != "") {
		logger, shutdownLogging, err = logging.Init(ctx, logging.WithServiceName(serviceName), logging.WithServiceVersion(version))
		if err != nil {
			flush(shutdownMetrics)
			flush(shutdownTracing)
			return nil, fmt.Errorf("logging: %w", err)
		}
	}
	previousLogger := slog.Default()
	slog.SetDefault(logger)
	return func() {
		defer slog.SetDefault(previousLogger)
		if shutdownLogging != nil {
			flush(shutdownLogging)
		}
		flush(shutdownMetrics)
		flush(shutdownTracing)
	}, nil
}

func flush(shutdown func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = shutdown(ctx)
}

// toolPolicy records mcp_server_operation_duration_seconds per tool and an
// audit record of each call: the tool, its outcome and the validated caller's
// issuer, subject and actor, never argument values or emails. The deadline and
// result limit stay off: tool calls run as long as they did before and return
// whole results.
func toolPolicy() mcpserver.ServerOption {
	return policymcpgo.New(toolpolicy.Options{Timeout: -1, Logger: slog.Default(), User: validatedUser})
}

// validatedUser is the caller mcp-oauth validated, logged by its LogValue.
func validatedUser(ctx context.Context) slog.LogValuer {
	user, ok := handler.UserInfoFromContext(ctx)
	if !ok || user == nil {
		return nil
	}
	return user
}

// traced turns an inbound W3C traceparent into a server span per request,
// the probes excepted.
func traced(h http.Handler) http.Handler {
	type requestTargetKey struct{}
	type requestTarget struct {
		url *url.URL
		uri string
	}
	instrumented := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if target, ok := r.Context().Value(requestTargetKey{}).(requestTarget); ok {
			request := *r
			request.URL = target.url
			request.RequestURI = target.uri
			h.ServeHTTP(w, &request)
			r.Pattern = request.Pattern
			return
		}
		h.ServeHTTP(w, r)
	}), serviceName,
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Pattern
			}
			return r.Method
		}),
		otelhttp.WithFilter(func(r *http.Request) bool {
			return r.URL.Path != "/healthz" && r.URL.Path != "/readyz"
		}),
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			target := requestTarget{url: r.URL, uri: r.RequestURI}
			r = r.WithContext(context.WithValue(r.Context(), requestTargetKey{}, target))
			sanitized := *r.URL
			sanitized.RawQuery = ""
			sanitized.ForceQuery = false
			r.URL = &sanitized
			r.RequestURI = sanitized.RequestURI()
		}
		instrumented.ServeHTTP(w, r)
	})
}
