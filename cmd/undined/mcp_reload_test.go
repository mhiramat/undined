package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMCPReloadWatcherDebounceAndValidation(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "undined-mock")
	cfgPath := filepath.Join(tmpDir, "config.toml")

	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatalf("WriteFile(bin) error = %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte("[general]\nport = 8080\n"), 0600); err != nil {
		t.Fatalf("WriteFile(cfg) error = %v", err)
	}

	curTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	w := newMCPReloadWatcher(binPath, cfgPath)
	w.debounceWindow = 400 * time.Millisecond
	w.now = func() time.Time { return curTime }

	if reason, changed := w.changed(); changed {
		t.Fatalf("initial changed() = (%q, true), want false", reason)
	}

	// Non-executable binary update must be ignored.
	if err := os.WriteFile(binPath, []byte("not-executable-yet"), 0600); err != nil {
		t.Fatalf("WriteFile(non-exec) error = %v", err)
	}
	if reason, changed := w.changed(); changed {
		t.Fatalf("changed(non-exec) = (%q, true), want false", reason)
	}

	// Executable binary update requires stability across debounceWindow.
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho updated\n"), 0700); err != nil {
		t.Fatalf("WriteFile(exec updated) error = %v", err)
	}
	if reason, changed := w.changed(); changed {
		t.Fatalf("changed(first observation) = (%q, true), want false during debounce", reason)
	}
	curTime = curTime.Add(200 * time.Millisecond)
	if reason, changed := w.changed(); changed {
		t.Fatalf("changed(200ms) = (%q, true), want false before debounce expires", reason)
	}
	curTime = curTime.Add(250 * time.Millisecond)
	reason, changed := w.changed()
	if !changed || !strings.Contains(reason, "binary updated") {
		t.Fatalf("changed(450ms) = (%q, %v), want (binary updated, true)", reason, changed)
	}

	// Resetting baselines clears binary change; config change triggers after debounce.
	w.resetBaselines()
	if err := os.WriteFile(cfgPath, []byte("[general]\nport = 8081\n"), 0600); err != nil {
		t.Fatalf("WriteFile(cfg updated) error = %v", err)
	}
	if _, changed := w.changed(); changed {
		t.Fatalf("changed(cfg first observation) = true, want false during debounce")
	}
	curTime = curTime.Add(450 * time.Millisecond)
	reason, changed = w.changed()
	if !changed || !strings.Contains(reason, "config updated") {
		t.Fatalf("changed(cfg 450ms) = (%q, %v), want (config updated, true)", reason, changed)
	}
}

func TestMCPAutoReloadInPlaceExecPreservesSTDIOAndPID(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "undined-test-bin")
	buildCmd := exec.Command("go", "build", "-tags", "fts5", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	dataDir := filepath.Join(tmpDir, "data")
	confPath := filepath.Join(tmpDir, "config.toml")
	writeConfig := func(fromEmail string) {
		t.Helper()
		content := fmt.Sprintf(`[general]
data_dir = %q
maildir_path = %q
db_path = %q
log_file = %q

[imap]
enabled = false

[smtp]
from_name = "Kernel Developer"
from_email = %q
`, dataDir, filepath.Join(dataDir, "maildir"), filepath.Join(dataDir, "undined.db"), filepath.Join(tmpDir, "undined.log"), fromEmail)
		if err := os.WriteFile(confPath, []byte(content), 0600); err != nil {
			t.Fatalf("WriteFile(config.toml) error = %v", err)
		}
	}
	writeConfig("before@example.com")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, "--mcp-stdio", "--auto-reload", "-C", confPath)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe() error = %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	var stderrBuf lockedBuffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start() error = %v", err)
	}
	t.Cleanup(func() {
		// Best-effort cleanup of test subprocess on exit.
		_ = stdinPipe.Close()
		_ = cmd.Wait()
	})
	initialPID := cmd.Process.Pid
	stdoutScanner := bufio.NewScanner(stdoutPipe)
	stdoutScanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	callIdentity := func(reqID int) string {
		t.Helper()
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"get_user_identity","arguments":{}}}`+"\n", reqID)
		if _, err := stdinPipe.Write([]byte(req)); err != nil {
			t.Fatalf("stdin Write(id=%d) error = %v (stderr=%s)", reqID, err, stderrBuf.String())
		}
		if !stdoutScanner.Scan() {
			t.Fatalf("stdout Scan(id=%d) failed: err=%v (stderr=%s)", reqID, stdoutScanner.Err(), stderrBuf.String())
		}
		var resp struct {
			Result struct {
				StructuredContent struct {
					Result struct {
						PrimaryEmail string `json:"primary_email"`
					} `json:"result"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(stdoutScanner.Bytes(), &resp); err != nil {
			t.Fatalf("Unmarshal response(id=%d) error = %v; raw=%s", reqID, err, stdoutScanner.Text())
		}
		return resp.Result.StructuredContent.Result.PrimaryEmail
	}

	if got := callIdentity(1); got != "before@example.com" {
		t.Fatalf("before reload primary_email = %q, want %q", got, "before@example.com")
	}

	// Replace config AND replace binary atomically (new inode) to trigger in-place execve reload.
	writeConfig("after@example.com")
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("ReadFile(binPath) error = %v", err)
	}
	tmpBin := binPath + ".new"
	if err := os.WriteFile(tmpBin, binBytes, 0700); err != nil {
		t.Fatalf("WriteFile(tmpBin) error = %v", err)
	}
	if err := os.Rename(tmpBin, binPath); err != nil {
		t.Fatalf("Rename(tmpBin -> binPath) error = %v", err)
	}

	// Wait deterministically for the reload and re-exec startup to be logged.
	logPath := filepath.Join(tmpDir, "undined.log")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if rawLog, readErr := os.ReadFile(logPath); readErr == nil {
			text := string(rawLog)
			if strings.Contains(text, "MCP STDIO reloading in place via execve") &&
				strings.Count(text, "MCP STDIO auto-reload enabled") >= 2 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	if got := callIdentity(2); got != "after@example.com" {
		t.Fatalf("after reload primary_email = %q, want %q (stderr=%s)", got, "after@example.com", stderrBuf.String())
	}
	if cmd.Process.Pid != initialPID {
		t.Fatalf("PID changed across reload: got %d, want %d", cmd.Process.Pid, initialPID)
	}
}
