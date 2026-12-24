package cmd

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

func TestTracesUseOTLPHTTP(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	type export struct {
		path, contentType string
		payload           []byte
	}
	exports := make(chan export, 2)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		exports <- export{path: r.URL.Path, contentType: r.Header.Get("Content-Type"), payload: payload}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")
	t.Setenv("OTEL_LOGS_EXPORTER", "otlp")
	flushTelemetry, err := initTelemetry(t.Context())
	require.NoError(t, err)

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const queryValue = "private-query-fixture"
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/connect/github/callback?code="+queryValue, nil)
	request.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	tracing.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, queryValue, r.URL.Query().Get("code"))
		slog.InfoContext(r.Context(), "handled test callback")
		w.WriteHeader(http.StatusNoContent)
	}), serviceName).ServeHTTP(httptest.NewRecorder(), request)
	flushTelemetry()

	traceBytes, err := hex.DecodeString(traceID)
	require.NoError(t, err)
	paths := map[string]bool{}
	for range 2 {
		select {
		case got := <-exports:
			paths[got.path] = true
			require.Equal(t, "application/x-protobuf", got.contentType)
			require.Contains(t, string(got.payload), string(traceBytes))
			require.NotContains(t, string(got.payload), queryValue)
		default:
			t.Fatal("collector did not receive traces and logs")
		}
	}
	require.Equal(t, map[string]bool{"/v1/traces": true, "/v1/logs": true}, paths)
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

func TestToolDurationsServedOnMetricsPort(t *testing.T) {
	port := freePort(t)
	t.Setenv("OTEL_METRICS_EXPORTER", "prometheus")
	t.Setenv("OTEL_EXPORTER_PROMETHEUS_HOST", "127.0.0.1")
	t.Setenv("OTEL_EXPORTER_PROMETHEUS_PORT", strconv.Itoa(port))
	t.Setenv("OTEL_TRACES_EXPORTER", "none")

	flushTelemetry, err := initTelemetry(t.Context())
	require.NoError(t, err)
	t.Cleanup(flushTelemetry)

	server := mcpserver.NewMCPServer("marge", "test", toolPolicy())
	server.AddTool(mcp.NewTool("list"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	mcpClient, err := client.NewInProcessClient(server)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mcpClient.Close() })
	_, err = mcpClient.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)
	request := mcp.CallToolRequest{}
	request.Params.Name = "list"
	result, err := mcpClient.CallTool(t.Context(), request)
	require.NoError(t, err)
	require.False(t, result.IsError)

	var body string
	require.Eventually(t, func() bool {
		response, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/metrics")
		if err != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			return false
		}
		body = string(raw)
		return response.StatusCode == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond)
	require.Contains(t, body, "mcp_server_operation_duration_seconds")
	require.Contains(t, body, `gen_ai_tool_name="list"`)
}

// TestToolCallAuditNamesTheCallerWithoutTheirEmail: the audit record of a
// call carries the validated issuer and subject, never the email.
func TestToolCallAuditNamesTheCallerWithoutTheirEmail(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	server := mcpserver.NewMCPServer("marge", "test", toolPolicy())
	server.AddTool(mcp.NewTool("list"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	mcpClient, err := client.NewInProcessClient(server)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mcpClient.Close() })
	_, err = mcpClient.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)
	request := mcp.CallToolRequest{}
	request.Params.Name = "list"
	ctx := handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{ID: "jane", Issuer: "https://dex.example", Email: "jane@example.com", EmailVerified: true})
	_, err = mcpClient.CallTool(ctx, request)
	require.NoError(t, err)

	require.Contains(t, logs.String(), `"subject":"jane"`)
	require.Contains(t, logs.String(), `"issuer":"https://dex.example"`)
	require.NotContains(t, logs.String(), "jane@example.com")
}
