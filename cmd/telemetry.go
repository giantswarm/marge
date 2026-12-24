package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-toolkit/telemetry/logging"
	"github.com/giantswarm/mcp-toolkit/telemetry/metrics"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	"github.com/giantswarm/mcp-toolkit/toolpolicy"
	policymcpgo "github.com/giantswarm/mcp-toolkit/toolpolicy/mcpgo"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const serviceName = "marge"

// flushTimeout bounds the export of the last telemetry at exit.
const flushTimeout = 5 * time.Second

// initTelemetry sets up the logs, traces and metrics the standard OTEL_*
// variables configure (mcp-toolkit's telemetry packages) and makes the logger
// slog's default. The returned function flushes them.
func initTelemetry(ctx context.Context) (flush func(), err error) {
	var shutdowns []func(context.Context) error
	flush = func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
		defer cancel()
		var errs []error
		for _, shutdown := range shutdowns {
			errs = append(errs, shutdown(ctx))
		}
		if err := errors.Join(errs...); err != nil {
			slog.Warn("flushing telemetry failed", "error", err)
		}
	}
	defer func() {
		if err != nil {
			flush()
		}
	}()

	shutdownTracing, err := tracing.Init(ctx, tracing.WithServiceName(serviceName), tracing.WithServiceVersion(version))
	if err != nil {
		return nil, fmt.Errorf("tracing: %w", err)
	}
	shutdowns = append(shutdowns, shutdownTracing)
	shutdownMetrics, err := metrics.Init(ctx, metrics.WithServiceName(serviceName), metrics.WithServiceVersion(version))
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	shutdowns = append(shutdowns, shutdownMetrics)
	logger, shutdownLogging, err := logging.Init(ctx, logging.WithServiceName(serviceName), logging.WithServiceVersion(version), logging.WithStderrMirror())
	if err != nil {
		return nil, fmt.Errorf("logging: %w", err)
	}
	shutdowns = append(shutdowns, shutdownLogging)
	slog.SetDefault(logger)
	return flush, nil
}

// toolPolicy records mcp_server_operation_duration_seconds per tool and an
// audit record of each call: the tool, its outcome and the validated caller's
// issuer, subject and actor, never argument values or emails. The deadline and
// result limit are off: a sweep runs as long as it needs and returns whole
// results.
func toolPolicy() mcpserver.ServerOption {
	return policymcpgo.New(toolpolicy.Options{Timeout: -1, Logger: slog.Default(), User: handler.UserLogValuer})
}
