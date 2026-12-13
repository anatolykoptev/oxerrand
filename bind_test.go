package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestCheckBind(t *testing.T) {
	cases := []struct {
		name    string
		require bool
		hosts   map[string]string
		wantErr bool
	}{
		{"off allows any", false, map[string]string{"MCP_HOST": ""}, false},
		{"empty host binds all interfaces", true, map[string]string{"MCP_HOST": ""}, true},
		{"wildcard v4", true, map[string]string{"MCP_HOST": "0.0.0.0"}, true},
		{"wildcard v6", true, map[string]string{"MCP_HOST": "::"}, true},
		{"lan address", true, map[string]string{"MCP_HOST": "192.168.1.5"}, true},
		{"loopback v4", true, map[string]string{"MCP_HOST": "127.0.0.1", "PROM_HOST": "127.0.0.1"}, false},
		{"loopback v6", true, map[string]string{"MCP_HOST": "::1", "PROM_HOST": "127.0.0.1"}, false},
		{"localhost name refused", true, map[string]string{"MCP_HOST": "localhost", "PROM_HOST": "127.0.0.1"}, true},
		{"one bad listener fails", true, map[string]string{"MCP_HOST": "127.0.0.1", "PROM_HOST": ""}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkBind(tc.require, tc.hosts)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkBind(%v, %v) err=%v, wantErr=%v", tc.require, tc.hosts, err, tc.wantErr)
			}
		})
	}
}

// TestMainRefusesNonLoopbackBind runs main() in a child process with
// REQUIRE_LOOPBACK=true and no MCP_HOST: it must exit non-zero with the
// loopback error before any listener starts. Without the check in main the
// child goes on to start the server and the test times out or sees exit 0.
func TestMainRefusesNonLoopbackBind(t *testing.T) {
	if os.Getenv("GO_SEARCH_TEST_RUN_MAIN") == "1" {
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainRefusesNonLoopbackBind$")
	cmd.Env = append(os.Environ(),
		"GO_SEARCH_TEST_RUN_MAIN=1", "REQUIRE_LOOPBACK=true",
		"MCP_HOST=", "PROM_HOST=127.0.0.1", "MCP_PORT=0", "PROM_PORT=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("main did not refuse the all-interface bind (still running after 20 s):\n%s", out.String())
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() == 0 {
		t.Fatalf("main must exit non-zero, err=%v:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "REQUIRE_LOOPBACK=true") {
		t.Fatalf("exit must carry the loopback error, got:\n%s", out.String())
	}
}
