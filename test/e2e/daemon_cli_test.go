package e2e

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func getFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to obtain free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("failed to find git repository root: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// Scenario S9: Daemon Process Lifecycle & Config CLI
func TestE2E_DaemonLifecycleAndCLIConfig(t *testing.T) {
	repoRoot := findRepoRoot(t)
	workspaceDir := t.TempDir()

	binPath := filepath.Join(workspaceDir, "undined")
	buildCmd := exec.Command("go", "build", "-tags", "fts5", "-o", binPath, "./cmd/undined")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build undined: %s (%v)", string(out), err)
	}

	port := getFreePort(t)
	configPath := filepath.Join(workspaceDir, "config.toml")
	pidPath := filepath.Join(workspaceDir, "undined.pid")
	logPath := filepath.Join(workspaceDir, "undined.log")
	dbPath := filepath.Join(workspaceDir, "undined.db")
	maildirPath := filepath.Join(workspaceDir, "maildir")

	confContent := fmt.Sprintf(`[general]
data_dir = %q
maildir_path = %q
db_path = %q
pid_file = %q
log_file = %q
host = "127.0.0.1"
port = %d

[patchwork]
enabled = true
delegate-users = ["dev", "maintainer"]

[imap]
poll_interval_seconds = 3600
`, workspaceDir, maildirPath, dbPath, pidPath, logPath, port)

	if err := os.WriteFile(configPath, []byte(confContent), 0600); err != nil {
		t.Fatalf("failed to write config.toml: %v", err)
	}

	// 1. Test CLI 'config get'
	getCmd := exec.Command(binPath, "config", "get", "patchwork.delegate-users", "-C", configPath)
	out, err := getCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("config get failed: %s: %v", string(out), err)
	}
	if !strings.Contains(string(out), "dev") || !strings.Contains(string(out), "maintainer") {
		t.Errorf("expected delegate users in config get output, got: %s", string(out))
	}

	// 2. Test CLI 'config set'
	setCmd := exec.Command(binPath, "config", "set", "patchwork.delegate-users", "dev,maintainer2,reviewer", "-C", configPath)
	out, err = setCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("config set failed: %s: %v", string(out), err)
	}

	// Verify 'config get' reflects updated delegate-users
	getCmd2 := exec.Command(binPath, "config", "get", "patchwork.delegate-users", "-C", configPath)
	out, err = getCmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("config get after set failed: %s: %v", string(out), err)
	}
	if !strings.Contains(string(out), "maintainer2") || !strings.Contains(string(out), "reviewer") {
		t.Errorf("expected updated delegate users, got: %s", string(out))
	}

	// 3. Start daemon with --daemon
	startCmd := exec.Command(binPath, "--daemon", "-C", configPath)
	out, err = startCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("undined --daemon failed: %s: %v", string(out), err)
	}

	// Register cleanup to ensure daemon is terminated
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "--quit", "-C", configPath)
		_ = stopCmd.Run() // Best-effort test daemon cleanup on early exit.
		if pidBytes, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL) // Fallback hard kill if daemon did not exit on --quit.
			}
		}
	})

	// 4. Verify PID file exists and contains a valid running process PID
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("failed to read PID file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid PID in PID file: %q", string(pidBytes))
	}

	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("daemon process %d is not running: %v", pid, err)
	}

	// 5. Verify HTTP service is accessible
	client := &http.Client{Timeout: 3 * time.Second}
	loginURL := fmt.Sprintf("http://127.0.0.1:%d/login", port)

	var resp *http.Response
	for i := 0; i < 10; i++ {
		resp, err = client.Get(loginURL)
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("failed to connect to daemon HTTP endpoint %s: %v", loginURL, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 OK from %s, got %d", loginURL, resp.StatusCode)
	}

	// 6. Stop daemon with --quit
	stopCmd := exec.Command(binPath, "--quit", "-C", configPath)
	out, err = stopCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("undined --quit failed: %s: %v", string(out), err)
	}

	// Verify daemon terminates
	stopped := false
	for i := 0; i < 30; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			stopped = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !stopped {
		t.Errorf("daemon process %d did not terminate after --quit", pid)
	}

	// Verify PID file is cleaned up
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Errorf("PID file %s was not cleaned up after --quit", pidPath)
	}
}

func TestE2E_OpenAppBootstrapLauncher(t *testing.T) {
	repoRoot := findRepoRoot(t)
	workspaceDir := t.TempDir()

	binPath := filepath.Join(workspaceDir, "undined")
	buildCmd := exec.Command("go", "build", "-tags", "fts5", "-o", binPath, "./cmd/undined")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build undined: %s (%v)", string(out), err)
	}

	// Copy frontend/index.html and frontend/icon.png next to binary so findFrontendDir() resolves them.
	frontendDir := filepath.Join(workspaceDir, "frontend")
	if err := os.MkdirAll(frontendDir, 0755); err != nil {
		t.Fatalf("mkdir frontend failed: %v", err)
	}
	for _, name := range []string{"index.html", "icon.png", "favicon.svg", "favicon.ico", "manifest.webmanifest"} {
		data, readErr := os.ReadFile(filepath.Join(repoRoot, "frontend", name))
		if readErr != nil {
			t.Fatalf("read frontend/%s failed: %v", name, readErr)
		}
		if writeErr := os.WriteFile(filepath.Join(frontendDir, name), data, 0644); writeErr != nil {
			t.Fatalf("write frontend/%s failed: %v", name, writeErr)
		}
	}

	// Create mock Chromium executable recording CLI args and CHROME_DESKTOP env atomically.
	mockBrowserPath := filepath.Join(workspaceDir, "chromium")
	argsOutPath := filepath.Join(workspaceDir, "browser_args.txt")
	envOutPath := filepath.Join(workspaceDir, "browser_desktop_env.txt")
	mockScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nprintf '%%s' \"$CHROME_DESKTOP\" > %q\nmv %q %q\nmv %q %q\n",
		argsOutPath+".tmp", envOutPath+".tmp", envOutPath+".tmp", envOutPath, argsOutPath+".tmp", argsOutPath)
	if err := os.WriteFile(mockBrowserPath, []byte(mockScript), 0755); err != nil {
		t.Fatalf("write mock chromium script failed: %v", err)
	}

	port := getFreePort(t)
	configPath := filepath.Join(workspaceDir, "config.toml")
	pidPath := filepath.Join(workspaceDir, "undined.pid")
	logPath := filepath.Join(workspaceDir, "undined.log")
	dbPath := filepath.Join(workspaceDir, "undined.db")
	maildirPath := filepath.Join(workspaceDir, "maildir")

	confContent := fmt.Sprintf(`[general]
data_dir = %q
maildir_path = %q
db_path = %q
pid_file = %q
log_file = %q
host = "127.0.0.1"
port = %d

[imap]
poll_interval_seconds = 3600
`, workspaceDir, maildirPath, dbPath, pidPath, logPath, port)

	if err := os.WriteFile(configPath, []byte(confContent), 0600); err != nil {
		t.Fatalf("failed to write config.toml: %v", err)
	}

	startCmd := exec.Command(binPath, "--daemon", "--open-app", "--browser", mockBrowserPath, "-C", configPath)
	if out, err := startCmd.CombinedOutput(); err != nil {
		t.Fatalf("undined --daemon --open-app failed: %s: %v", string(out), err)
	}

	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "--quit", "-C", configPath)
		_ = stopCmd.Run() // Best-effort test daemon cleanup on early exit.
		if pidBytes, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL) // Fallback hard kill if daemon did not exit on --quit.
			}
		}
	})

	// Wait for mock browser script to record launched arguments.
	var argsRaw []byte
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		argsRaw, err = os.ReadFile(argsOutPath)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("mock browser was not invoked within timeout: %v", err)
	}

	expectedProfileDir := filepath.Join(workspaceDir, "browser-profile")
	lines := strings.Split(strings.TrimSpace(string(argsRaw)), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 browser arguments, got %d: %q", len(lines), lines)
	}
	if !strings.HasPrefix(lines[0], fmt.Sprintf("--app=http://127.0.0.1:%d/?bootstrap=", port)) {
		t.Fatalf("unexpected --app argument: %q", lines[0])
	}
	if lines[1] != "--class=chrome-127.0.0.1__-Default" {
		t.Fatalf("unexpected second argument: %q, want --class=chrome-127.0.0.1__-Default", lines[1])
	}
	if lines[2] != "--user-data-dir="+expectedProfileDir {
		t.Fatalf("unexpected third argument: %q, want --user-data-dir=%s", lines[2], expectedProfileDir)
	}
	if lines[3] != "--no-first-run" || lines[4] != "--no-default-browser-check" {
		t.Fatalf("unexpected Chromium startup flags: %q", lines[3:])
	}
	profileInfo, profileErr := os.Lstat(expectedProfileDir)
	if profileErr != nil || !profileInfo.IsDir() || profileInfo.Mode().Perm() != 0700 {
		t.Fatalf("browser-profile dir state = (%v, %v), want 0700 dir", profileInfo, profileErr)
	}
	if envBytes, envErr := os.ReadFile(envOutPath); envErr != nil || string(envBytes) != "undined.desktop" {
		t.Fatalf("CHROME_DESKTOP env = (%q, %v), want %q", string(envBytes), envErr, "undined.desktop")
	}

	bootstrapURL := strings.TrimPrefix(lines[0], "--app=")
	nonce := strings.TrimPrefix(bootstrapURL, fmt.Sprintf("http://127.0.0.1:%d/?bootstrap=", port))
	if len(nonce) != 64 {
		t.Fatalf("expected 64-char bootstrap token, got len=%d (%q)", len(nonce), nonce)
	}

	authTokenBytes, err := os.ReadFile(filepath.Join(workspaceDir, "auth_token"))
	if err != nil {
		t.Fatalf("failed to read persistent auth_token: %v", err)
	}
	persistentToken := strings.TrimSpace(string(authTokenBytes))
	if nonce == persistentToken {
		t.Fatalf("bootstrap token must never equal persistent auth_token")
	}

	noRedirectClient := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Exchange bootstrap URL for HttpOnly SameSite=Strict session cookie.
	bootResp, err := noRedirectClient.Get(bootstrapURL)
	if err != nil {
		t.Fatalf("GET %s failed: %v", bootstrapURL, err)
	}
	bootResp.Body.Close()
	if bootResp.StatusCode != http.StatusFound {
		t.Fatalf("bootstrap GET status = %d, want %d", bootResp.StatusCode, http.StatusFound)
	}
	var sessionCookie *http.Cookie
	for _, c := range bootResp.Cookies() {
		if c.Name == "undine_session" {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly SameSite=Strict undine_session cookie, got %+v", sessionCookie)
	}

	// 2. Verify authenticated API call succeeds with issued cookie.
	apiReq, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/folders", port), nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	apiReq.AddCookie(sessionCookie)
	apiResp, err := noRedirectClient.Do(apiReq)
	if err != nil {
		t.Fatalf("GET /api/folders failed: %v", err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/folders status = %d, want %d", apiResp.StatusCode, http.StatusOK)
	}

	// 3. Replaying bootstrap URL must fail with 401 Unauthorized.
	replayResp, err := noRedirectClient.Get(bootstrapURL)
	if err != nil {
		t.Fatalf("replay GET failed: %v", err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replay bootstrap GET status = %d, want %d", replayResp.StatusCode, http.StatusUnauthorized)
	}

	// 4. Verify /icon.png is served unauthenticated with image/png.
	iconResp, err := noRedirectClient.Get(fmt.Sprintf("http://127.0.0.1:%d/icon.png", port))
	if err != nil {
		t.Fatalf("GET /icon.png failed: %v", err)
	}
	iconResp.Body.Close()
	if iconResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /icon.png status = %d, want %d", iconResp.StatusCode, http.StatusOK)
	}
	if ct := iconResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/png") {
		t.Fatalf("/icon.png Content-Type = %q, want image/png", ct)
	}

	// 4b. Verify /manifest.webmanifest is served unauthenticated with application/manifest+json.
	manifestResp, err := noRedirectClient.Get(fmt.Sprintf("http://127.0.0.1:%d/manifest.webmanifest", port))
	if err != nil {
		t.Fatalf("GET /manifest.webmanifest failed: %v", err)
	}
	manifestResp.Body.Close()
	if manifestResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /manifest.webmanifest status = %d, want %d", manifestResp.StatusCode, http.StatusOK)
	}
	if ct := manifestResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Fatalf("/manifest.webmanifest Content-Type = %q, want application/manifest+json", ct)
	}

	// 4c. Running --daemon --open-app a second time while daemon is running re-opens a new window with a fresh nonce.
	origPIDBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("failed to read initial PID file: %v", err)
	}
	if err := os.Remove(argsOutPath); err != nil {
		t.Fatalf("failed to remove first browser args file: %v", err)
	}
	if err := os.Remove(envOutPath); err != nil {
		t.Fatalf("failed to remove first browser env file: %v", err)
	}
	reopenCmd := exec.Command(binPath, "--daemon", "--open-app", "--browser", mockBrowserPath, "-C", configPath)
	reopenOut, reopenErr := reopenCmd.CombinedOutput()
	if reopenErr != nil {
		t.Fatalf("second undined --daemon --open-app failed: %s: %v", string(reopenOut), reopenErr)
	}
	if !strings.Contains(string(reopenOut), "already running") {
		t.Errorf("reopen output = %q, want substring %q", string(reopenOut), "already running")
	}
	afterPIDBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("failed to read PID file after reopen: %v", err)
	}
	if strings.TrimSpace(string(afterPIDBytes)) != strings.TrimSpace(string(origPIDBytes)) {
		t.Errorf("PID file changed after reopen: got %q, want %q", strings.TrimSpace(string(afterPIDBytes)), strings.TrimSpace(string(origPIDBytes)))
	}

	var argsRaw2 []byte
	var err2 error
	deadline2 := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline2) {
		argsRaw2, err2 = os.ReadFile(argsOutPath)
		if err2 == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err2 != nil {
		t.Fatalf("mock browser was not re-invoked on second --open-app within timeout: %v", err2)
	}

	lines2 := strings.Split(strings.TrimSpace(string(argsRaw2)), "\n")
	if len(lines2) != 5 {
		t.Fatalf("browser argument count on reopen = %d, want 5: %q", len(lines2), lines2)
	}
	if lines2[1] != "--class=chrome-127.0.0.1__-Default" {
		t.Fatalf("second argument on reopen = %q, want --class=chrome-127.0.0.1__-Default", lines2[1])
	}
	if lines2[2] != "--user-data-dir="+expectedProfileDir {
		t.Fatalf("third argument on reopen = %q, want --user-data-dir=%s", lines2[2], expectedProfileDir)
	}
	if lines2[3] != "--no-first-run" || lines2[4] != "--no-default-browser-check" {
		t.Fatalf("unexpected Chromium startup flags on reopen: %q", lines2[3:])
	}
	if envBytes2, envErr2 := os.ReadFile(envOutPath); envErr2 != nil || string(envBytes2) != "undined.desktop" {
		t.Fatalf("CHROME_DESKTOP env on reopen = (%q, %v), want %q", string(envBytes2), envErr2, "undined.desktop")
	}
	bootstrapURL2 := strings.TrimPrefix(lines2[0], "--app=")
	nonce2 := strings.TrimPrefix(bootstrapURL2, fmt.Sprintf("http://127.0.0.1:%d/?bootstrap=", port))
	if len(nonce2) != 64 || nonce2 == nonce || nonce2 == persistentToken {
		t.Fatalf("reopen bootstrap token = %q (len=%d), want distinct 64-char nonce", nonce2, len(nonce2))
	}

	bootResp2, err := noRedirectClient.Get(bootstrapURL2)
	if err != nil {
		t.Fatalf("reopen bootstrap GET %s failed: %v", bootstrapURL2, err)
	}
	bootResp2.Body.Close()
	if bootResp2.StatusCode != http.StatusFound {
		t.Fatalf("reopen bootstrap GET status = %d, want %d", bootResp2.StatusCode, http.StatusFound)
	}
	replayResp2, err := noRedirectClient.Get(bootstrapURL2)
	if err != nil {
		t.Fatalf("reopen replay GET failed: %v", err)
	}
	replayResp2.Body.Close()
	if replayResp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reopen replay GET status = %d, want %d", replayResp2.StatusCode, http.StatusUnauthorized)
	}

	// 5. Trigger /api/folders?bootstrap=<nonce> and verify log redaction cleanly without plaintext secrets.
	redactReq, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/folders?bootstrap=%s", port, nonce), nil)
	if err != nil {
		t.Fatalf("http.NewRequest(/api/folders?bootstrap=) failed: %v", err)
	}
	redactResp, err := noRedirectClient.Do(redactReq)
	if err != nil {
		t.Fatalf("GET /api/folders?bootstrap= failed: %v", err)
	}
	redactResp.Body.Close()
	if redactResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/folders?bootstrap= status = %d, want %d", redactResp.StatusCode, http.StatusUnauthorized)
	}

	logData, readLogErr := os.ReadFile(logPath)
	if readLogErr != nil {
		t.Fatalf("failed to read daemon log %s: %v", logPath, readLogErr)
	}
	logText := string(logData)
	if !strings.Contains(logText, "bootstrap=REDACTED") {
		t.Errorf("expected bootstrap=REDACTED in daemon log, got:\n%s", logText)
	}
	if strings.Contains(logText, nonce) || strings.Contains(logText, nonce2) {
		t.Errorf("daemon log must never contain plaintext bootstrap nonce")
	}
	if strings.Contains(logText, persistentToken) {
		t.Errorf("daemon log must never contain persistent auth token")
	}

	// 6. Stop daemon cleanly.
	stopCmd := exec.Command(binPath, "--quit", "-C", configPath)
	if out, err := stopCmd.CombinedOutput(); err != nil {
		t.Fatalf("undined --quit failed: %s: %v", string(out), err)
	}
}
