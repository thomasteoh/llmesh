package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The process must outlive the shutdown work, or buffered usage is lost: main
// used to return the moment the listener closed. Runs the real main in a child
// process, which is this test binary started again.
func TestShutdownFinishesBeforeExit(t *testing.T) {
	if cfg := os.Getenv("ROUTER_SHUTDOWN_TEST_CONFIG"); cfg != "" {
		os.Args = []string{"router", "-config", cfg, "-state", filepath.Join(filepath.Dir(cfg), "state.db")}
		main()
		return
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, fmt.Appendf(nil, "server:\n  port: %d\n", port), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestShutdownFinishesBeforeExit$")
	cmd.Env = append(os.Environ(), "ROUTER_SHUTDOWN_TEST_CONFIG="+cfg)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("router never came up:\n%s", out.String())
		}
	}
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("exit: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "shutdown complete") {
		t.Errorf("exited before the shutdown work was done:\n%s", out.String())
	}
	// Someone who stops the router and copies state.db alone must get everything.
	if fi, err := os.Stat(filepath.Join(filepath.Dir(cfg), "state.db-wal")); err == nil && fi.Size() > 0 {
		t.Errorf("%d bytes left outside the state file", fi.Size())
	}
}
