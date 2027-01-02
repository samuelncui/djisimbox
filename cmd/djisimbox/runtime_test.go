package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/djisimbox/internal/link"
	"github.com/samuelncui/djisimbox/internal/queue"
)

func TestRuntimeRejectsDiskBeforeCreatingDirectory(t *testing.T) {
	// Inspect the fixture filesystem without creating the requested runtime directory.
	parent := t.TempDir()
	var stat syscall.Statfs_t
	if err := syscall.Statfs(parent, &stat); err != nil {
		t.Fatal(err)
	}
	if stat.Type == tmpfsMagic {
		// A tmpfs /tmp is common on development hosts; use a cleaned repository fixture for this rejection case.
		fallback, err := os.MkdirTemp(".", ".djisimbox-runtime-test-")
		if err != nil {
			t.Skip("non-tmpfs fixture unavailable")
		}
		parent = fallback
		t.Cleanup(func() { _ = os.RemoveAll(parent) })
		if err := syscall.Statfs(parent, &stat); err != nil {
			t.Fatal(err)
		}
		if stat.Type == tmpfsMagic {
			t.Skip("both temporary and repository filesystems are tmpfs")
		}
	}
	path := filepath.Join(parent, "runtime")
	if err := prepareRuntime(path); err == nil {
		t.Fatal("disk-backed runtime accepted")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected configuration wrote a runtime directory")
	}
}

func TestPrivateStatusSocketExposesCountsOnly(t *testing.T) {
	// A short temporary path fits Unix socket limits on all supported Linux hosts.
	dir, err := os.MkdirTemp("", "djistat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	pending, err := queue.New(10, 65536)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pending.Accept(queue.Message{SourceKey: "private-source", SIMID: "private-sim",
		Text: "private-body"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	server, listener, err := statusListener(dir, func() serviceStatus {
		return serviceStatus{Role: "server", Storage: "memory", Queue: new(pending.Stats()), Link: describeLink(link.Status{})}
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("status server: %v", err)
		}
	})
	info, err := os.Stat(filepath.Join(dir, "status.sock"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("status socket is not private")
	}

	// Exercise the actual local HTTP transport without opening a TCP listener.
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "status.sock"))
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/status", 200},
		{http.MethodPost, "/status", 405},
		{http.MethodGet, "/missing", 404},
	} {
		request, err := http.NewRequest(tc.method, "http://localhost"+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != tc.status {
			t.Fatalf("local status %s %s: %d %v", tc.method, tc.path, response.StatusCode, err)
		}
		if strings.Contains(string(body), "private-") {
			t.Fatal("status response exposed private message fields")
		}
		if tc.status == 200 && (!strings.Contains(string(body), `"storage":"memory"`) || !strings.Contains(string(body), `"link":{"connections":0}`)) {
			t.Fatalf("status %s", body)
		}
	}
}

func TestRefusedPhoneAccountLeavesTheServiceRunning(t *testing.T) {
	// A job that returned would stop every other job, SMS forwarding among them.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs strings.Builder
	stopped := make(chan struct{}, 2)
	job := phoneJob(func(context.Context) error { return errors.New("refused") },
		func(context.Context) { stopped <- struct{}{} }, slog.New(slog.NewTextHandler(&logs, nil)))
	done := make(chan error, 1)
	go func() { done <- job(ctx) }()

	// The gateway hears once, and the job stays until the service stops.
	select {
	case <-stopped:
	case err := <-done:
		t.Fatalf("job ended with %v without telling the gateway", err)
	case <-time.After(time.Second):
		t.Fatal("the gateway was not told")
	}
	select {
	case err := <-done:
		t.Fatalf("job ended with %v while the service runs", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("job = %v", err)
	}
	if len(stopped) != 0 || strings.Count(logs.String(), "level=ERROR") != 1 {
		t.Fatalf("told %d more times; logs:\n%s", len(stopped), logs.String())
	}
}

func TestAgentsAreServedOnceTheAddressIsThere(t *testing.T) {
	// Another program has the port at first, which must not stop SMS and calls.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := taken.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	var logs strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveAgents(ctx, address, http.NotFoundHandler(), 10*time.Millisecond, slog.New(slog.NewTextHandler(&logs, nil)))
	}()
	time.Sleep(50 * time.Millisecond)
	taken.Close()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		response, err := http.Get("http://" + address)
		if err == nil {
			response.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	cancel()
	<-done
	if strings.Count(logs.String(), "level=ERROR") != 1 {
		t.Errorf("logs:\n%s", logs.String())
	}
}
