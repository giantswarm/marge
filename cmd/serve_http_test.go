package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"

	gh "github.com/giantswarm/marge/internal/github"
)

// TestHTTPHandler_probesAndInitialize drives the streamable HTTP transport
// the Helm chart runs: the probe paths answer 200, an MCP initialize on the
// endpoint answers with this server's name, and anything else is a 404.
func TestHTTPHandler_probesAndInitialize(t *testing.T) {
	served, err := newHTTPServer(mcpEndpoint, gh.NewCallerClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	served.probes.SetReady(true)
	t.Cleanup(func() { served.streamable.CloseSessions(context.Background()) })
	srv := httptest.NewServer(served.handler)
	t.Cleanup(srv.Close)

	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}

	resp, err := http.Get(srv.URL + "/somewhere-else")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404", resp.StatusCode)
	}

	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	newInitialize := func() *http.Request {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpEndpoint, bytes.NewBufferString(init))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		return req
	}

	// muster's connect-time probe carries no token; the 401 is what holds the
	// server at "Auth Required" until a person signs in.
	resp, err = http.DefaultClient.Do(newInitialize())
	if err != nil {
		t.Fatalf("POST initialize without a token: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("initialize without a token = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer") {
		t.Fatalf("WWW-Authenticate = %q, want a Bearer challenge", got)
	}

	req := newInitialize()
	req.Header.Set("Authorization", "Bearer gho_test")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST initialize: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize = %d: %s", resp.StatusCode, body)
	}
	var reply struct {
		Result struct {
			ServerInfo struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("initialize reply is not JSON (%v): %s", err, body)
	}
	if reply.Result.ServerInfo.Name != "marge" {
		t.Fatalf("serverInfo.name = %q, want marge: %s", reply.Result.ServerInfo.Name, body)
	}
}

// TestServeHTTP_stopsOnContext starts the real listener on a free port and
// checks that cancelling the context shuts it down within the grace period.
func TestServeHTTP_stopsOnContext(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var log bytes.Buffer
	go func() {
		done <- serveHTTP(ctx, nil, serveOptions{listen: addr, mcpPath: mcpEndpoint}, slog.New(slog.NewTextHandler(&log, nil)))
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not come up on %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP returned %v, want nil after a clean shutdown", err)
		}
	case <-time.After(shutdownGrace + 5*time.Second):
		t.Fatal("serveHTTP did not return after the context was cancelled")
	}
	if !strings.Contains(log.String(), "serving MCP over streamable HTTP") {
		t.Fatalf("startup line missing from log: %q", log.String())
	}
}

// TestServeRejectsUnknownTransport keeps the flag validation honest.
func TestServeRejectsUnknownTransport(t *testing.T) {
	prev := serveOpts.transport
	t.Cleanup(func() { serveOpts.transport = prev })
	serveOpts.transport = "carrier-pigeon"
	err := serveCmd.RunE(serveCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown transport") {
		t.Fatalf("RunE with an unknown transport = %v, want an unknown transport error", err)
	}
}

// TestHTTPHandler_bodyIsBounded: a body beyond the bound is refused, and the
// endpoint keeps answering.
func TestHTTPHandler_bodyIsBounded(t *testing.T) {
	served, err := newHTTPServer(mcpEndpoint, gh.NewCallerClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	served.probes.SetReady(true)
	t.Cleanup(func() { served.streamable.CloseSessions(context.Background()) })
	srv := httptest.NewServer(served.handler)
	t.Cleanup(srv.Close)
	post := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpEndpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer gho_test")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", server.DefaultMaxRequestBodyBytes) + `"}}`
	if got := post(big); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", got)
	}
	if got := post(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`); got != http.StatusOK {
		t.Fatalf("initialize = %d, want 200", got)
	}
}
