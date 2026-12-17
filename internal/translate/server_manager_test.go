package translate

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"undined-go/internal/config"
)

const testHelperEnvKey = "UNDINE_TEST_TRANSLATE_HELPER"

// TestHelperTranslateServer acts as a mock local-jp-translate server process
// invoked via os.Executable() by server_manager tests. It is a no-op during
// normal `go test` runs unless UNDINE_TEST_TRANSLATE_HELPER=1 is set.
func TestHelperTranslateServer(t *testing.T) {
	if os.Getenv(testHelperEnvKey) != "1" {
		return
	}

	// Parse flags after "--"
	var helperArgs []string
	for i, arg := range os.Args {
		if arg == "--" {
			helperArgs = os.Args[i+1:]
			break
		}
	}

	fs := flag.NewFlagSet("translate-helper", flag.ExitOnError)
	mode := fs.String("mode", "foreground", "foreground|daemon|daemon-pgid|stop|fail|hang")
	addr := fs.String("addr", "", "listen address (127.0.0.1:port)")
	pidFile := fs.String("pid-file", "", "file to write server PID to")
	stopPIDFile := fs.String("stop-pid-file", "", "PID file to terminate in stop mode")
	delayReadyMs := fs.Int("delay-ready-ms", 0, "milliseconds to return 503 not_ready before becoming ready")
	noHealth := fs.Bool("no-health", false, "return 404 on GET /health")
	failMsg := fs.String("fail-msg", "boom from helper", "error output in fail mode")
	if err := fs.Parse(helperArgs); err != nil {
		fmt.Fprintf(os.Stderr, "parse helper flags failed: %v\n", err)
		os.Exit(1)
	}

	writePID := func(path string) {
		if path == "" {
			return
		}
		if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			fmt.Fprintf(os.Stderr, "write pid file %s failed: %v\n", path, err)
			os.Exit(1)
		}
	}

	switch *mode {
	case "fail":
		fmt.Fprintln(os.Stderr, *failMsg)
		os.Exit(2)

	case "hang":
		writePID(*pidFile)
		// Keep running without listening on any port until signaled.
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
		<-sigCh
		os.Exit(0)

	case "stop":
		data, err := os.ReadFile(*stopPIDFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read pid file failed: %v\n", err)
			os.Exit(1)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 {
			fmt.Fprintf(os.Stderr, "invalid pid %q\n", string(data))
			os.Exit(1)
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			fmt.Fprintf(os.Stderr, "kill %d failed: %v\n", pid, err)
			os.Exit(1)
		}
		os.Exit(0)

	case "daemon", "daemon-pgid":
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "os.Executable failed: %v\n", err)
			os.Exit(1)
		}
		childArgs := []string{
			"-test.run=^TestHelperTranslateServer$",
			"--",
			"-mode=foreground",
			"-addr=" + *addr,
			"-delay-ready-ms=" + strconv.Itoa(*delayReadyMs),
		}
		if *pidFile != "" {
			childArgs = append(childArgs, "-pid-file="+*pidFile)
		}
		if *noHealth {
			childArgs = append(childArgs, "-no-health")
		}
		cmd := exec.Command(exe, childArgs...)
		if *mode == "daemon" {
			// Detach into its own session/process group (simulating systemd/daemonize).
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "spawn daemon child failed: %v\n", err)
			os.Exit(1)
		}
		// Exit 0 immediately like a daemonizing launcher.
		os.Exit(0)

	case "foreground":
		writePID(*pidFile)
		readyAt := time.Now().Add(time.Duration(*delayReadyMs) * time.Millisecond)

		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			if *noHealth {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if time.Now().Before(readyAt) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "loading",
					"ready":  false,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"ready":  true,
			})
		})
		mux.HandleFunc("/translate", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if time.Now().Before(readyAt) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "not_ready",
						"message": "model is still loading",
					},
				})
				return
			}
			var req translateAPIRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			parts := strings.Split(req.Text, "\n\n")
			for i, p := range parts {
				parts[i] = "[AUTO:" + p + "]"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"translated_text": strings.Join(parts, "\n\n"),
				"model":           "mock-helper-model",
				"duration_ms":     5,
			})
		})

		ln, err := net.Listen("tcp", *addr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen %s failed: %v\n", *addr, err)
			os.Exit(1)
		}
		srv := &http.Server{Handler: mux}

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
		go func() {
			<-sigCh
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()

		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "serve failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("failed to release reserved port: %v", err)
	}
	return addr
}

func buildHelperCmd(t *testing.T, args ...string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}
	parts := make([]string, 0, len(args)+3)
	parts = append(parts, strconv.Quote(exe), "-test.run=^TestHelperTranslateServer$", "--")
	for _, a := range args {
		parts = append(parts, strconv.Quote(a))
	}
	return strings.Join(parts, " ")
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read PID file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("invalid PID in %s: %q", path, string(data))
	}
	return pid
}

func TestParseCommandLine(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory available")
	}

	got, err := parseCommandLine(`~/bin/local-jp-translate --model ~/models/plamo.gguf --alt=~/other.gguf "arg with spaces" 'single \'`)
	if err != nil {
		t.Fatalf("parseCommandLine failed: %v", err)
	}
	want := []string{
		filepath.Join(home, "bin/local-jp-translate"),
		"--model",
		filepath.Join(home, "models/plamo.gguf"),
		"--alt=" + filepath.Join(home, "other.gguf"),
		"arg with spaces",
		`single \`,
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d (%#v), want %d (%#v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	for _, bad := range []string{"", "   ", `cmd "unclosed`, `cmd 'unclosed`, `cmd trailing\`} {
		if got, err := parseCommandLine(bad); err == nil {
			t.Errorf("parseCommandLine(%q) = %#v, nil; want error", bad, got)
		}
	}
}

func TestAutoStart_ForegroundAndIdleAutoStop(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)
	pidFile := filepath.Join(t.TempDir(), "server.pid")

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=foreground", "-addr="+addr, "-pid-file="+pidFile, "-delay-ready-ms=120")
	cfg.Translate.StartupTimeoutSeconds = 10.0

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	client.mgr.stopGracePeriod = 2 * time.Second
	client.mgr.idleTimeoutOverride = 200 * time.Millisecond
	defer client.Close()

	// 1. First translation triggers on-demand startup, waits for readiness, and succeeds.
	res, err := client.TranslateEmail(context.Background(), "Hello", "First email body.", Options{})
	if err != nil {
		t.Fatalf("first TranslateEmail with auto-start failed: %v", err)
	}
	if res.TranslatedSubject != "[AUTO:Hello]" || res.TranslatedBody != "[AUTO:First email body.]" {
		t.Fatalf("TranslateEmail() = %+v, want subject %q and body %q", res, "[AUTO:Hello]", "[AUTO:First email body.]")
	}

	firstPID := readPIDFile(t, pidFile)
	if !isPIDAlive(firstPID) {
		t.Fatalf("isPIDAlive(%d) = false, want true", firstPID)
	}

	// 2. Idle timeout automatically stops the server after 200ms without requests.
	waitForCondition(t, 4*time.Second, "foreground server to stop after idle timeout", func() bool {
		return client.probeServer(context.Background(), cfg.Translate.URL) == probeDown && !isPIDAlive(firstPID)
	})

	// 3. Subsequent translation automatically restarts the server and succeeds again.
	res2, err := client.TranslateEmail(context.Background(), "", "Second email after idle stop.", Options{})
	if err != nil {
		t.Fatalf("second TranslateEmail after idle stop failed: %v", err)
	}
	if res2.TranslatedBody != "[AUTO:Second email after idle stop.]" {
		t.Fatalf("res2.TranslatedBody = %q, want %q", res2.TranslatedBody, "[AUTO:Second email after idle stop.]")
	}

	secondPID := readPIDFile(t, pidFile)
	if secondPID == firstPID {
		t.Errorf("secondPID = %d, want distinct PID from firstPID %d", secondPID, firstPID)
	}

	// 4. Close() stops the running server immediately.
	client.Close()
	waitForCondition(t, 4*time.Second, "foreground server to stop on Close()", func() bool {
		return client.probeServer(context.Background(), cfg.Translate.URL) == probeDown && !isPIDAlive(secondPID)
	})
}

func TestAutoStart_DaemonizingCommandWithStopCmd(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)
	pidFile := filepath.Join(t.TempDir(), "daemon.pid")

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=daemon", "-addr="+addr, "-pid-file="+pidFile, "-delay-ready-ms=100")
	cfg.Translate.StopCmd = buildHelperCmd(t, "-mode=stop", "-stop-pid-file="+pidFile)
	cfg.Translate.StartupTimeoutSeconds = 10.0

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	client.mgr.idleTimeoutOverride = 200 * time.Millisecond
	defer client.Close()

	// start_cmd exits 0 immediately while launching a detached daemon; UndineD must keep polling URL until ready.
	res, err := client.TranslateEmail(context.Background(), "", "Daemonized backend works.", Options{})
	if err != nil {
		t.Fatalf("TranslateEmail with daemonizing start_cmd failed: %v", err)
	}
	if res.TranslatedBody != "[AUTO:Daemonized backend works.]" {
		t.Fatalf("res.TranslatedBody = %q, want %q", res.TranslatedBody, "[AUTO:Daemonized backend works.]")
	}

	daemonPID := readPIDFile(t, pidFile)
	if !isPIDAlive(daemonPID) {
		t.Fatalf("isPIDAlive(%d) = false, want true", daemonPID)
	}

	// Idle timeout invokes stop_cmd to cleanly stop the detached daemon.
	waitForCondition(t, 4*time.Second, "daemonized server to stop via stop_cmd on idle timeout", func() bool {
		return client.probeServer(context.Background(), cfg.Translate.URL) == probeDown && !isPIDAlive(daemonPID)
	})
}

func TestAutoStart_DaemonizingWrapperSamePGIDWithoutStopCmd(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)
	pidFile := filepath.Join(t.TempDir(), "daemon-pgid.pid")

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=daemon-pgid", "-addr="+addr, "-pid-file="+pidFile)
	cfg.Translate.StartupTimeoutSeconds = 10.0

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	client.mgr.stopGracePeriod = 2 * time.Second
	defer client.Close()

	res, err := client.TranslateEmail(context.Background(), "", "Background wrapper in same PGID.", Options{})
	if err != nil {
		t.Fatalf("TranslateEmail with daemon-pgid start_cmd failed: %v", err)
	}
	if res.TranslatedBody != "[AUTO:Background wrapper in same PGID.]" {
		t.Fatalf("res.TranslatedBody = %q, want %q", res.TranslatedBody, "[AUTO:Background wrapper in same PGID.]")
	}

	bgPID := readPIDFile(t, pidFile)
	client.Close()

	waitForCondition(t, 4*time.Second, "background child in same PGID to stop on Close()", func() bool {
		return client.probeServer(context.Background(), cfg.Translate.URL) == probeDown && !isPIDAlive(bgPID)
	})
}

func TestAutoStart_NoHealthEndpointRetriesNotReady(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=foreground", "-addr="+addr, "-no-health", "-delay-ready-ms=150")
	cfg.Translate.StartupTimeoutSeconds = 10.0

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	client.mgr.stopGracePeriod = 2 * time.Second
	defer client.Close()

	// /health returns 404, and /translate returns 503 not_ready for 150ms before succeeding.
	res, err := client.TranslateEmail(context.Background(), "", "Server without health endpoint.", Options{})
	if err != nil {
		t.Fatalf("TranslateEmail against server without /health failed: %v", err)
	}
	if res.TranslatedBody != "[AUTO:Server without health endpoint.]" {
		t.Fatalf("res.TranslatedBody = %q, want %q", res.TranslatedBody, "[AUTO:Server without health endpoint.]")
	}
}

func TestAutoStart_CommandExitFailureFailsFast(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=fail", "-fail-msg=model file missing")
	cfg.Translate.StartupTimeoutSeconds = 30.0

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	defer client.Close()

	start := time.Now()
	_, err := client.TranslateEmail(context.Background(), "", "Hello.", Options{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("TranslateEmail() err = nil, want non-zero exit error")
	}
	if !errors.Is(err, ErrServerUnreachable) {
		t.Fatalf("TranslateEmail() err = %v, want ErrServerUnreachable", err)
	}
	if !strings.Contains(err.Error(), "model file missing") {
		t.Errorf("TranslateEmail() err = %q, want substring %q", err.Error(), "model file missing")
	}
	if elapsed > 5*time.Second {
		t.Errorf("TranslateEmail() took %v, want fast failure (<5s)", elapsed)
	}
}

func TestAutoStart_StartupTimeoutCleansUpChild(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)
	pidFile := filepath.Join(t.TempDir(), "hang.pid")

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=hang", "-pid-file="+pidFile)
	cfg.Translate.StartupTimeoutSeconds = 0.3

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	client.mgr.stopGracePeriod = 1 * time.Second
	defer client.Close()

	_, err := client.TranslateEmail(context.Background(), "", "Hello.", Options{})
	if err == nil {
		t.Fatal("TranslateEmail() err = nil, want startup timeout error")
	}
	if !errors.Is(err, ErrServerUnreachable) {
		t.Fatalf("TranslateEmail() err = %v, want ErrServerUnreachable", err)
	}

	client.mgr.mu.Lock()
	started := client.mgr.startedByUs
	proc := client.mgr.proc
	client.mgr.mu.Unlock()
	if started || proc != nil {
		t.Errorf("managed state after startup timeout = (startedByUs=%v, proc=%v), want (false, nil)", started, proc)
	}

	hangPID := readPIDFile(t, pidFile)
	waitForCondition(t, 3*time.Second, "wedged hang child PID to exit after startup timeout cleanup", func() bool {
		return !isPIDAlive(hangPID)
	})
}

func TestAutoStart_CanceledContextDoesNotSpawnServer(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)
	pidFile := filepath.Join(t.TempDir(), "should-not-spawn.pid")

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=hang", "-pid-file="+pidFile)
	cfg.Translate.StartupTimeoutSeconds = 10.0

	client := NewClient(cfg)
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := client.ensureServerReady(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ensureServerReady(canceledCtx) = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(pidFile); statErr == nil {
		t.Errorf("start_cmd spawned process (created %s) despite canceled context", pidFile)
	}
	client.mgr.mu.Lock()
	started := client.mgr.startedByUs
	proc := client.mgr.proc
	client.mgr.mu.Unlock()
	if started || proc != nil {
		t.Errorf("managed state = (startedByUs=%v, proc=%v), want (false, nil)", started, proc)
	}
}

func TestAutoStart_CloseAbortsInFlightStartup(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	addr := reserveLoopbackAddr(t)
	pidFile := filepath.Join(t.TempDir(), "close-abort.pid")

	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = "http://" + addr
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=hang", "-pid-file="+pidFile)
	cfg.Translate.StartupTimeoutSeconds = 30.0

	client := NewClient(cfg)
	client.mgr.probeInterval = 30 * time.Millisecond
	client.mgr.stopGracePeriod = 1 * time.Second

	errCh := make(chan error, 1)
	go func() {
		_, err := client.TranslateEmail(context.Background(), "", "Wait for startup.", Options{})
		errCh <- err
	}()

	// Wait until the hanging child process has actually started and written its PID.
	waitForCondition(t, 4*time.Second, "hang child to write PID file", func() bool {
		_, err := os.Stat(pidFile)
		return err == nil
	})
	hangPID := readPIDFile(t, pidFile)

	// Close() must abort the 30s startup wait immediately and terminate the child process.
	closeStart := time.Now()
	client.Close()
	closeElapsed := time.Since(closeStart)
	if closeElapsed > 5*time.Second {
		t.Errorf("Close() took %v, want prompt shutdown (<5s)", closeElapsed)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrServerUnreachable) {
			t.Errorf("in-flight TranslateEmail() err = %v, want ErrServerUnreachable", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight TranslateEmail() did not return promptly after Close()")
	}

	waitForCondition(t, 3*time.Second, "hang child PID to exit after Close()", func() bool {
		return !isPIDAlive(hangPID)
	})
}

func TestAutoStart_AlreadyRunningExternalServerNotStopped(t *testing.T) {
	t.Setenv(testHelperEnvKey, "1")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"translated_text": "[EXT:" + r.URL.Path + "]",
			"model":           "external-model",
		})
	}))
	defer srv.Close()

	stopMarker := filepath.Join(t.TempDir(), "should-not-exist")
	cfg := config.NewDefaultConfig()
	cfg.Translate.Enabled = true
	cfg.Translate.URL = srv.URL
	// Intentionally failing start_cmd; must never be called because server is already reachable.
	cfg.Translate.StartCmd = buildHelperCmd(t, "-mode=fail", "-fail-msg=must not be invoked")
	cfg.Translate.StopCmd = "touch " + strconv.Quote(stopMarker)

	client := NewClient(cfg)
	client.mgr.idleTimeoutOverride = 100 * time.Millisecond
	defer client.Close()

	res, err := client.TranslateEmail(context.Background(), "", "Already running.", Options{})
	if err != nil {
		t.Fatalf("TranslateEmail against already-running server failed: %v", err)
	}
	if res.TranslatedBody != "[EXT:/translate]" {
		t.Fatalf("res.TranslatedBody = %q, want %q", res.TranslatedBody, "[EXT:/translate]")
	}
	if gotHits := hits.Load(); gotHits == 0 {
		t.Fatalf("external server hits = %d, want > 0", gotHits)
	}

	// Wait past idle timeout and also call Close(): external server must never be stopped.
	time.Sleep(200 * time.Millisecond)
	client.Close()

	if _, err := os.Stat(stopMarker); err == nil {
		t.Errorf("stop_cmd was unexpectedly invoked for an externally started server (marker %s exists)", stopMarker)
	}
}
