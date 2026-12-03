# **DESIGN-LAUNCHER.md: Standalone Browser App Launcher (`--open-app`)**

## **1\. Overview & Objectives**

This document specifies the design and implementation of an integrated desktop app launcher for **UndineD** (`cmd/undined`). When invoked with `--open-app`, UndineD automatically opens its Web UI in a standalone, chromeless desktop window (no tabs or address bar) using Chromium's `--app` mode, delivering a native Sylpheed-like workstation experience without introducing any GUI toolkit or third-party Go dependencies.

### **Design Goals**

1. **One-Command Standalone UX**: Running `./bin/undined --open-app` starts the daemon and immediately opens the Web UI in an isolated application window (`--class=chrome-127.0.0.1__-Default`, `CHROME_DESKTOP=undined.desktop`, and `--user-data-dir=<data_dir>/browser-profile`) separated from regular browser windows in desktop docks and taskbars.
2. **Multi-User Security (`/proc/<pid>/cmdline` Hardening)**: Never pass the persistent `auth_token` on the browser's command line. Instead, mint a short-lived, single-use **One-Time Bootstrap Token** in memory so other local users inspecting `ps aux` or `/proc/<pid>/cmdline` cannot hijack persistent access.  
3. **100% Backward Compatibility**: Preserve all existing authentication entry points (`/?token=<auth_token>` and `Authorization: Bearer <auth_token>`) and session cookie semantics without altering REST API or SSE behavior.  
4. **Zero External Dependencies**: Implement entirely with the Go standard library (`crypto/rand`, `net`, `os/exec`, `sync`, `syscall`, `time`).

---

## **2\. Security Architecture & Authentication Compatibility**

### **2.1 Threat Model: Command-Line Token Exposure**

On multi-user Linux systems, `/proc/<pid>/cmdline` is world-readable by default (`hidepid` is rarely enabled on standard desktops). Launching:

```sh
google-chrome --app="[http://127.0.0.1:8080/?token=](http://127.0.0.1:8080/?token=)<persistent_auth_token>"
```

exposes the persistent 256-bit auth\_token (normally protected by POSIX 0600 on \~/.local/share/undined/auth\_token) to any local user via ps aux.

### **2.2 Mitigation: Ephemeral One-Time Bootstrap Token**

To eliminate this leak while keeping zero-click authentication:

> 1. When \--open-app is enabled, the daemon generates a cryptographically random 256-bit bootstrap\_token (64-char hex) stored **exclusively in memory** with a **30-second TTL**.  
> 2. The daemon launches the browser pointing to:  
>    http\://\<host\>:\<port\>/?bootstrap=\<bootstrap\_token\>  
> 3. Upon receiving GET /?bootstrap=\<bootstrap\_token\>, the server validates and **atomically deletes (consumes)** the token from memory.  
> 4. If valid, the server issues the **exact same HttpOnly; SameSite=Strict; Path=/ session cookie** as the legacy /?token=... flow and responds with 302 Found redirecting to /.  
> 5. If expired, already consumed, or invalid, the server responds with 401 Unauthorized.

Even if another local user reads /proc/\<pid\>/cmdline a fraction of a second after launch, the bootstrap token has already been consumed and cannot be replayed.

### **2.3 Authentication Entry Point Compatibility Matrix**

All three authentication paths coexist cleanly and converge on the existing session/middleware layer:

| Entry Point | Intended Client | Token Lifecycle | Post-Auth Behavior |
| :---- | :---- | :---- | :---- |
| GET /?token=\<auth\_token\> *(Existing)* | Manual browser access from startup banner / SSH port-forward | Persistent (0600 file, rotated via \--renew-token) | Sets HttpOnly; SameSite=Strict session cookie & 302 redirect to / |
| Authorization: Bearer \<auth\_token\> *(Existing)* | undine-vscode, CLI utilities, test scripts | Persistent (0600 file) | Per-request stateless auth (no cookie required) |
| GET /?bootstrap=\<nonce\> *(New)* | Auto-launched browser via undined \--open-app | In-memory only (**single-use, 30s TTL**) | Sets the **exact same** session cookie & 302 redirect to / |

### **2.4 Log Redaction**

Update any existing URL/query redaction helpers in the HTTP logging middleware so that bootstrap=\<value\> query parameters are redacted identically to token=\<value\> (e.g., /?bootstrap=\[REDACTED\]) in \~/.cache/undined/undined.log.

## **3\. CLI Flags & Configuration (config.toml)**

### **3.1 New CLI Flags (cmd/undined)**

| Flag | Type | Description | Default |
| :---- | :---- | :---- | :---- |
| \--open-app | bool | Automatically launch the Web UI in a standalone Chromium \--app window after the HTTP server begins listening. | false |
| \--browser \<cmd\> | string | Explicit browser executable name or path (overrides config.toml and auto-detection). | "" (auto) |

### **3.2 Configuration Extension (config.toml)**

Add an optional browser\_cmd field under \[general\]:

```
[general]
host = "127.0.0.1"
port = 8080
# Optional: explicit browser binary for --open-app (e.g., "google-chrome", "chromium", "brave-browser")
# If empty, UndineD auto-detects Chromium-based browsers and falls back to xdg-open.
browser_cmd = ""
```

**Precedence**: \--browser CLI flag \> \[general\] browser\_cmd in config.toml \> auto-detection list.

### **3.3 Flag Interaction & Guards**

* If \--no-server or \--mcp-stdio is active, \--open-app **must be ignored** (log a warning if explicitly combined with \--no-server and skip launching).  
* If the bind host is 0.0.0.0 or ::, construct the launcher URL using 127.0.0.1 (or \[::1\] for IPv6) rather than 0.0.0.0 so the browser connects reliably and passes existing Host header validation.

## **4\. Startup Sequence & Readiness Guarantee**

To avoid ERR\_CONNECTION\_REFUSED race conditions, the HTTP listener **must** be bound synchronously before spawning the browser process:

cmd/undined (main)

1. Load config, initialize DB, Maildir, auth\_token, and API router (with BootstrapStore).  
2. Call ln, err := net.Listen("tcp", bindAddr)  \<-- Port is now actively listening.  
3. Start HTTP server in a goroutine: go srv.Serve(ln)  
4. Print startup banner (still displaying the standard /?token=... URL for manual access).  
5. If \--open-app is true: a. Generate one-time token: nonce, err := bootstrapStore.Issue(30 \* time.Second) b. Build targetURL: fmt.Sprintf("http\://%s/?bootstrap=%s", launchHostPort, nonce) c. Call launcher.OpenAppWindow(targetURL, effectiveBrowserCmd) d. If launching fails, log a non-fatal warning (do NOT crash the daemon).  
6. Block until SIGINT/SIGTERM and perform graceful shutdown.

## **5\. Backend Implementation Specification (Go)**

### **5.1 Bootstrap Token Store (internal/api/bootstrap.go)**

Implement a thread-safe, single-use token store in internal/api:

```go
package api

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

const DefaultBootstrapTTL = 30 * time.Second

// BootstrapStore manages short-lived, single-use tokens for browser auto-launch.
type BootstrapStore struct {
	mu     sync.Mutex
	tokens map[string]time.Time
	now    func() time.Time // injectable clock for deterministic unit tests
}

func NewBootstrapStore() *BootstrapStore {
	return &BootstrapStore{
		tokens: make(map[string]time.Time),
		now:    time.Now,
	}
}

// Issue creates a cryptographically secure 256-bit single-use token valid for ttl.
func (s *BootstrapStore) Issue(ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = DefaultBootstrapTTL
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	s.tokens[token] = s.now().Add(ttl)
	return token, nil
}

// Consume atomically validates and invalidates the token.
// Returns true only if the token existed and has not expired.
func (s *BootstrapStore) Consume(token string) bool {
	if token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	expiry, ok := s.tokens[token]
	if !ok {
		return false
	}
	// Always delete on first lookup to enforce single-use semantics.
	delete(s.tokens, token)
	return !s.now().After(expiry)
}

func (s *BootstrapStore) pruneLocked() {
	now := s.now()
	for tok, exp := range s.tokens {
		if now.After(exp) {
			delete(s.tokens, tok)
		}
	}
}
```

#### **Middleware Integration (internal/api)**

In the existing authentication middleware / root handler where r.URL.Query().Get("token") is checked:

> 1. Keep the existing token query check unchanged.  
> 2. Add a parallel check for bootstrap := r.URL.Query().Get("bootstrap"):  
   * Only accept GET requests to / (or the same entry path used by /?token=...).  
   * Call s.bootstrapStore.Consume(bootstrap).  
   * On true: invoke the **exact same** helper that sets the session cookie (HttpOnly, SameSite=Strict, Path=/) and redirects (http.StatusFound) to /.  
   * On false: return 401 Unauthorized (do **not** fall through to unauthenticated access).  
> 3. Ensure existing Host header validation (DNS rebinding protection) still runs **before** bootstrap token consumption.

### **5.2 Browser App Launcher (internal/launcher/browser.go)**

Create a new package internal/launcher with zero external dependencies:

```go
package launcher

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Priority-ordered list of Chromium-family browsers supporting --app mode.
var chromiumCandidates = []string{
	"google-chrome",
	"google-chrome-stable",
	"chromium",
	"chromium-browser",
	"brave-browser",
	"microsoft-edge",
	"microsoft-edge-stable",
}

// OpenAppWindow launches targetURL in a standalone browser app window.
// If no Chromium-based browser is found, it falls back to xdg-open.
func OpenAppWindow(targetURL, preferredBrowser, userDataDir string) error {
	bin, isChromium, err := ResolveBrowser(preferredBrowser, exec.LookPath)
	if err != nil {
		return err
	}

	args := BuildArgs(targetURL, isChromium, userDataDir)
	cmd := exec.Command(bin, args...)
	if isChromium {
		cmd.Env = withEnvVar(os.Environ(), "CHROME_DESKTOP", "undined.desktop")
	}

	// Detach from daemon's process group so Ctrl+C / SIGINT on undined
	// does not unexpectedly kill the user's browser session.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	// Discard noisy browser GPU/DBus warnings so daemon logs remain clean.
	cmd.Stdout = nil
	cmd.Stderr = nil

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to launch browser %q: %w", bin, err)
	}

	// Reap child process asynchronously to prevent zombie processes.
	go func() {
		_ = cmd.Wait()
	}()

	return nil
}

// ResolveBrowser locates the browser binary and reports whether it supports Chromium --app flags.
func ResolveBrowser(preferred string, lookPath func(string) (string, error)) (string, bool, error) {
	if preferred != "" {
		path, err := lookPath(preferred)
		if err != nil {
			return "", false, fmt.Errorf("configured browser %q not found in PATH: %w", preferred, err)
		}
		return path, IsChromiumBinary(preferred), nil
	}

	for _, name := range chromiumCandidates {
		if path, err := lookPath(name); err == nil {
			return path, true, nil
		}
	}

	if path, err := lookPath("xdg-open"); err == nil {
		return path, false, nil
	}

	return "", false, fmt.Errorf("no supported browser or xdg-open found in PATH")
}

// BuildArgs constructs the command-line arguments for the target browser.
func BuildArgs(targetURL string, isChromium bool, userDataDir string) []string {
	if isChromium {
		args := []string{
			"--app=" + targetURL,
			"--class=chrome-127.0.0.1__-Default",
		}
		if userDataDir != "" {
			args = append(args,
				"--user-data-dir="+userDataDir,
				"--no-first-run",
				"--no-default-browser-check",
			)
		}
		return args
	}
	return []string{targetURL}
}

// IsChromiumBinary checks whether the executable basename belongs to the Chromium family.
func IsChromiumBinary(cmd string) bool {
	base := strings.ToLower(filepath.Base(cmd))
	for _, c := range chromiumCandidates {
		if base == c {
			return true
		}
	}
	return strings.Contains(base, "chrome") || strings.Contains(base, "chromium")
}
```

## **6\. Step-by-Step Implementation Tasks for Coding Agent**

Execute the following tasks sequentially, running make test after each step:

### **Step 1: Implement internal/launcher**

* \[ \] Create internal/launcher/browser.go with OpenAppWindow, ResolveBrowser, BuildArgs, and IsChromiumBinary.  
* \[ \] Create internal/launcher/browser\_test.go covering:  
  * Auto-detection priority order using a mocked lookPath.  
  * Explicit preferredBrowser override (both Chromium-based paths like /usr/bin/chromium and non-Chromium commands like firefox).  
  * Fallback to xdg-open when no Chromium browser is installed.  
  * Error handling when configured browser or fallback is missing.  
  * BuildArgs output verification (--app=..., \--class=chrome-127.0.0.1\_\_-Default, \--user-data-dir=..., \--no-first-run, and \--no-default-browser-check for Chromium; URL-only for non-Chromium).

### **Step 2: Implement BootstrapStore & Auth Middleware Support**

* \[ \] Create internal/api/bootstrap.go implementing BootstrapStore (Issue, Consume, pruneLocked).  
* \[ \] Create internal/api/bootstrap\_test.go covering:  
  * Issuing a token and consuming it once returns true.  
  * Second consumption of the same token returns false (replay prevention).  
  * Expired token (using injected mock clock past TTL) returns false.  
  * Unknown/empty token returns false.  
  * Concurrent Issue / Consume safety under \-race.  
* \[ \] Wire BootstrapStore into the existing HTTP router / auth middleware in internal/api:  
  * Handle GET /?bootstrap=\<nonce\> by issuing the identical session cookie as GET /?token=\<auth\_token\> and returning 302 Found to /.  
  * Return 401 Unauthorized for invalid/replayed/expired bootstrap tokens.  
  * Verify Host header checks still execute before token validation.  
  * Redact bootstrap= query parameters in access/audit logs alongside token=.  
* \[ \] Add HTTP handler integration tests in internal/api verifying:  
  * GET /?bootstrap=\<valid\> sets the HttpOnly; SameSite=Strict cookie and redirects to /.  
  * Subsequent GET /api/folders using that cookie succeeds (200 OK).  
  * Replaying GET /?bootstrap=\<valid\> returns 401 Unauthorized.  
  * Legacy GET /?token=\<auth\_token\> and Authorization: Bearer \<auth\_token\> remain completely unaffected.

### **Step 3: Wire CLI Flags, config.toml, and Server Startup (cmd/undined)**

* \[ \] Add BrowserCmd string (toml:"browser\_cmd") to the \[general\] config struct and document it in config.toml.example.  
* \[ \] Add \--open-app and \--browser flags to cmd/undined.  
* \[ \] Refactor server startup in cmd/undined to bind net.Listen("tcp", bindAddr) before launching go srv.Serve(ln).  
* \[ \] When \--open-app is set (and neither \--no-server nor \--mcp-stdio is active):  
  * Issue a 30s bootstrap token from BootstrapStore.  
  * Normalize 0.0.0.0 \-\> 127.0.0.1 and :: \-\> \[::1\] for the launch URL.  
  * Invoke launcher.OpenAppWindow(...) and log a warning (non-fatal) if it returns an error.  
* \[ \] Update README.md command-line flags table and usage section to document \--open-app and \--browser.

### **Step 4: Final Verification**

* \[ \] Run go test \-race ./... and make test — all existing and new tests must pass.  
* \[ \] Run make build and manually verify:  
  1. ./bin/undined \--open-app opens a standalone chromeless window and loads the Web UI without manual login.  
  2. Copying the URL from ps aux \| grep chrome and opening it in another browser returns 401 Unauthorized.  
  3. Opening the standard /?token=... URL from the startup banner in a separate browser still works as before.


