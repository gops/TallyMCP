package mcp_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"tally-mcp/internal/config"
	"tally-mcp/internal/mcp"
	"tally-mcp/internal/tally"
)

func TestBindAvailableListener_Normal(t *testing.T) {
	// Let OS assign a free port first to find a safe test port
	dummy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to find free port: %v", err)
	}
	port := dummy.Addr().(*net.TCPAddr).Port
	dummy.Close()

	l, addr, activePort, changed, err := mcp.BindAvailableListener(fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer l.Close()

	if changed {
		t.Errorf("expected changed=false for free port %d", port)
	}
	if activePort != port {
		t.Errorf("expected activePort=%d, got %d", port, activePort)
	}
	if addr != fmt.Sprintf("127.0.0.1:%d", port) {
		t.Errorf("expected addr=127.0.0.1:%d, got %s", port, addr)
	}
}

func TestBindAvailableListener_PortBusy(t *testing.T) {
	// Occupy a port
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to create blocker listener: %v", err)
	}
	defer blocker.Close()

	busyPort := blocker.Addr().(*net.TCPAddr).Port

	// Attempt to bind to the busy port -> should automatically pick busyPort + 1 (or next available)
	l, _, activePort, changed, err := mcp.BindAvailableListener(fmt.Sprintf("127.0.0.1:%d", busyPort))
	if err != nil {
		t.Fatalf("unexpected error when resolving port conflict: %v", err)
	}
	defer l.Close()

	if !changed {
		t.Errorf("expected changed=true when requested port %d was busy", busyPort)
	}
	if activePort == busyPort {
		t.Errorf("expected activePort to be different from busy port %d, but got %d", busyPort, activePort)
	}
	if activePort <= busyPort {
		t.Errorf("expected activePort > busyPort (%d), got %d", busyPort, activePort)
	}
}

func TestParseHostAndPort(t *testing.T) {
	tests := []struct {
		input        string
		expectedHost string
		expectedPort int
	}{
		{"", "0.0.0.0", 8080},
		{"0.0.0.0:8080", "0.0.0.0", 8080},
		{"127.0.0.1:9000", "127.0.0.1", 9000},
		{"8080", "0.0.0.0", 8080},
		{"8085", "0.0.0.0", 8085},
		{":8080", "0.0.0.0", 8080},
		{"localhost", "localhost", 8080},
		{"127.0.0.1", "127.0.0.1", 8080},
		{"0.0.0.0:invalid", "0.0.0.0", 8080},
	}

	for _, tc := range tests {
		h, p := mcp.ParseHostAndPort(tc.input)
		if h != tc.expectedHost || p != tc.expectedPort {
			t.Errorf("ParseHostAndPort(%q) = (%q, %d), expected (%q, %d)", tc.input, h, p, tc.expectedHost, tc.expectedPort)
		}
	}
}

func TestBindAvailableListener_SequentialIncrement(t *testing.T) {
	// Let OS assign a base port
	dummy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to find free port: %v", err)
	}
	basePort := dummy.Addr().(*net.TCPAddr).Port
	dummy.Close()

	// Occupy basePort
	l1, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", basePort))
	if err != nil {
		t.Skip("could not bind basePort, skipping")
	}
	defer l1.Close()

	// Occupy basePort + 1
	nextPort := basePort + 1
	l2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", nextPort))
	if err != nil {
		t.Skip("could not bind nextPort, skipping")
	}
	defer l2.Close()

	// Attempting to bind starting at basePort should skip basePort and nextPort, finding nextPort+1 or higher
	l3, _, activePort, changed, err := mcp.BindAvailableListener(fmt.Sprintf("127.0.0.1:%d", basePort))
	if err != nil {
		t.Fatalf("BindAvailableListener failed: %v", err)
	}
	defer l3.Close()

	if !changed {
		t.Errorf("expected changed=true because %d and %d are occupied", basePort, nextPort)
	}
	if activePort <= nextPort {
		t.Errorf("expected activePort > %d, got %d", nextPort, activePort)
	}
}

func TestBindAvailableListenerWithRetry_ReclaimsPrimaryPort(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to bind blocker port: %v", err)
	}
	port := blocker.Addr().(*net.TCPAddr).Port

	// Release the port after 200ms (simulating previous process finishing shutdown during restart)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = blocker.Close()
	}()

	l, _, activePort, changed, err := mcp.BindAvailableListenerWithRetry(fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("BindAvailableListenerWithRetry failed: %v", err)
	}
	defer l.Close()

	if changed || activePort != port {
		t.Fatalf("expected to reclaim primary port %d (changed=false), got port=%d changed=%v", port, activePort, changed)
	}
}

func TestRunSSEWithListener_GracefulShutdownClosesActiveSSEConnection(t *testing.T) {
	listener, addr, _, _, err := mcp.BindAvailableListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("BindAvailableListener failed: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Server.ListenAddress = addr
	tallyClient := tally.NewClient(cfg.Tally)
	defer tallyClient.Close()
	srv := mcp.NewServer(cfg, tallyClient, "v1.0.31")

	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.RunSSEWithListener(ctx, listener)
	}()

	// Open a live long-lived SSE client connection to /sse
	sseURL := "http://" + addr + "/sse"
	req, err := http.NewRequest(http.MethodGet, sseURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to connect to /sse: %v", err)
	}
	defer resp.Body.Close()

	// Read first SSE event line (endpoint event) to confirm the stream is live
	reader := bufio.NewReader(resp.Body)
	lineCh := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		lineCh <- line
	}()
	select {
	case line := <-lineCh:
		if line == "" {
			t.Fatalf("expected initial SSE stream data")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for initial SSE event")
	}

	// Trigger graceful shutdown while SSE client is actively connected
	start := time.Now()
	cancel()

	// Active SSE client stream must terminate promptly (not hang until 5s timeout)
	eofCh := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, reader)
		eofCh <- readErr
	}()

	select {
	case <-eofCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("active SSE connection was not closed promptly on shutdown")
	}

	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("RunSSEWithListener returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("RunSSEWithListener did not finish promptly on shutdown")
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("graceful shutdown took too long (%s); SSE sessions should close immediately", elapsed)
	}

	// TCP port must be completely released immediately after RunSSEWithListener returns
	rebound, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("expected TCP port %s to be released immediately after shutdown, got: %v", addr, err)
	}
	_ = rebound.Close()
}
