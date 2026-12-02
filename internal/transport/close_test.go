package transport

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// stubbornCLI writes a script that never reads stdin and never exits on its own.
func stubbornCLI(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	path := filepath.Join(t.TempDir(), "stubborn-cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func shortGrace(t *testing.T) {
	t.Helper()
	old := closeGracePeriod
	closeGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { closeGracePeriod = old })
}

// The ctx given to Connect bounds startup only.
func TestConnectContextDoesNotBoundProcess(t *testing.T) {
	cli, err := FindMockCLI(t)
	if err != nil {
		t.Skip("no mock CLI available")
	}
	tr := NewSubprocessCLITransport(cli, "", nil, log.NewLogger(false), "", nil)
	connectCtx, cancel := context.WithCancel(context.Background())
	if err := tr.Connect(connectCtx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = tr.Close(context.Background()) }()
	cancel()
	time.Sleep(100 * time.Millisecond)

	if err := tr.Write(context.Background(), `{"type":"ping"}`); err != nil {
		t.Fatalf("Write after the Connect ctx was cancelled: %v", err)
	}
}

// A CLI that ignores stdin EOF is killed after the grace period, and that kill
// is not reported as a failure.
func TestCloseKillsAfterGracePeriod(t *testing.T) {
	shortGrace(t)
	tr := NewSubprocessCLITransport(stubbornCLI(t), "", nil, log.NewLogger(false), "", nil)
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	start := time.Now()
	if err := tr.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close took %v", d)
	}
	// A second Close is a no-op.
	if err := tr.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// A Write stuck on a full pipe must not block Close, and must fail once the
// pipe is closed.
func TestBlockedWriteDoesNotBlockClose(t *testing.T) {
	shortGrace(t)
	tr := NewSubprocessCLITransport(stubbornCLI(t), "", nil, log.NewLogger(false), "", nil)
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	big := `"` + strings.Repeat("x", 4<<20) + `"` // far larger than a pipe buffer
	writeErr := make(chan error, 1)
	go func() { writeErr <- tr.Write(context.Background(), big) }()
	time.Sleep(100 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		_ = tr.Close(context.Background())
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked behind a stuck Write")
	}
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("stuck Write reported success after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stuck Write never returned after Close")
	}
}

// Write honors its ctx while blocked, and leaves the transport broken.
func TestWriteHonorsContext(t *testing.T) {
	shortGrace(t)
	tr := NewSubprocessCLITransport(stubbornCLI(t), "", nil, log.NewLogger(false), "", nil)
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = tr.Close(context.Background()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	big := `"` + strings.Repeat("x", 4<<20) + `"`
	if err := tr.Write(ctx, big); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Write = %v, want DeadlineExceeded", err)
	}
	if err := tr.Write(context.Background(), `{}`); !errors.Is(err, types.ErrTransportClosed) {
		t.Fatalf("Write after a broken write = %v, want ErrTransportClosed", err)
	}
}
