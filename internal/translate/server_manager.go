package translate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"undined-go/internal/constants"
)

const (
	defaultProbeInterval   = 200 * time.Millisecond
	defaultProbeTimeout    = 2 * time.Second
	defaultStopGracePeriod = 5 * time.Second
	defaultStopCmdTimeout  = 15 * time.Second
	maxOutputTailBytes     = 2048
	drainLineBufBytes      = 8192
)

var (
	errServerDown     = errors.New("connection failed")
	errServerNotReady = errors.New("server not ready")
	errClientClosed   = errors.New("translation client is closed")
)

type unreachableError struct {
	cause error
	msg   string
}

func (e *unreachableError) Error() string {
	return e.msg
}

func (e *unreachableError) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrServerUnreachable}
	}
	return []error{ErrServerUnreachable, e.cause}
}

type probeState int

const (
	probeDown probeState = iota
	probeNotReady
	probeReady
)

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newTailBuffer(maxBytes int) *tailBuffer {
	return &tailBuffer{max: maxBytes}
}

func (tb *tailBuffer) Append(p []byte) {
	if len(p) == 0 || tb.max <= 0 {
		return
	}
	tb.mu.Lock()
	defer tb.mu.Unlock()

	if len(p) >= tb.max {
		tb.buf = append(tb.buf[:0], p[len(p)-tb.max:]...)
		return
	}
	if len(tb.buf)+len(p) > tb.max {
		drop := len(tb.buf) + len(p) - tb.max
		tb.buf = append(tb.buf[:0], tb.buf[drop:]...)
	}
	tb.buf = append(tb.buf, p...)
}

func (tb *tailBuffer) String() string {
	if tb == nil {
		return ""
	}
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return strings.TrimSpace(string(tb.buf))
}

type managedProcess struct {
	cmd                *exec.Cmd
	pgid               int
	done               chan struct{}
	drainDone          chan struct{}
	exitErr            error // written before closing done
	hadPGIDDescendants bool  // written before closing done
	outputTail         *tailBuffer
}

func (mp *managedProcess) isExited() bool {
	if mp == nil {
		return true
	}
	select {
	case <-mp.done:
		return true
	default:
		return false
	}
}

// serverManager manages optional on-demand auto-start and idle auto-stop for
// the local translation backend configured via [translate].start_cmd.
//
// Lock ordering invariant: always acquire startMu before mu.
type serverManager struct {
	startMu     sync.Mutex
	mu          sync.Mutex
	closed      bool
	closeCh     chan struct{}
	activeJobs  int
	startedByUs bool
	proc        *managedProcess
	idleTimer   *time.Timer
	idleGen     uint64

	// Optional overrides used in unit tests; zero values fall back to defaults/config.
	probeInterval       time.Duration
	probeTimeout        time.Duration
	stopGracePeriod     time.Duration
	idleTimeoutOverride time.Duration
}

func (c *Client) closeChan() <-chan struct{} {
	c.mgr.mu.Lock()
	defer c.mgr.mu.Unlock()
	if c.mgr.closeCh == nil {
		c.mgr.closeCh = make(chan struct{})
		if c.mgr.closed {
			close(c.mgr.closeCh)
		}
	}
	return c.mgr.closeCh
}

func (c *Client) hasStartCmd() bool {
	return c != nil && c.Config != nil && strings.TrimSpace(c.Config.Translate.StartCmd) != ""
}

func (c *Client) effectiveStartupTimeout() time.Duration {
	secs := constants.DefaultTranslateStartupTimeoutSeconds
	if c != nil && c.Config != nil && c.Config.Translate.StartupTimeoutSeconds > 0 {
		secs = c.Config.Translate.StartupTimeoutSeconds
	}
	return time.Duration(secs * float64(time.Second))
}

func (c *Client) effectiveIdleTimeout() time.Duration {
	if c != nil && c.mgr.idleTimeoutOverride > 0 {
		return c.mgr.idleTimeoutOverride
	}
	if c != nil && c.Config != nil && c.Config.Translate.IdleTimeoutSeconds > 0 {
		return time.Duration(c.Config.Translate.IdleTimeoutSeconds) * time.Second
	}
	return 0
}

func (c *Client) effectiveProbeInterval() time.Duration {
	if c != nil && c.mgr.probeInterval > 0 {
		return c.mgr.probeInterval
	}
	return defaultProbeInterval
}

func (c *Client) effectiveProbeTimeout() time.Duration {
	if c != nil && c.mgr.probeTimeout > 0 {
		return c.mgr.probeTimeout
	}
	return defaultProbeTimeout
}

func (c *Client) effectiveStopGracePeriod() time.Duration {
	if c != nil && c.mgr.stopGracePeriod > 0 {
		return c.mgr.stopGracePeriod
	}
	return defaultStopGracePeriod
}

func (c *Client) beginActivity() {
	if c == nil {
		return
	}
	c.mgr.mu.Lock()
	c.mgr.activeJobs++
	c.mgr.idleGen++
	if c.mgr.idleTimer != nil {
		c.mgr.idleTimer.Stop()
		c.mgr.idleTimer = nil
	}
	c.mgr.mu.Unlock()
}

func (c *Client) endActivity() {
	if c == nil {
		return
	}
	idleTimeout := c.effectiveIdleTimeout()

	c.mgr.mu.Lock()
	if c.mgr.activeJobs > 0 {
		c.mgr.activeJobs--
	}
	if c.mgr.activeJobs == 0 && !c.mgr.closed && c.mgr.startedByUs && idleTimeout > 0 {
		c.mgr.idleGen++
		gen := c.mgr.idleGen
		if c.mgr.idleTimer != nil {
			c.mgr.idleTimer.Stop()
		}
		c.mgr.idleTimer = time.AfterFunc(idleTimeout, func() {
			c.onIdleTimeout(gen)
		})
	}
	c.mgr.mu.Unlock()
}

func (c *Client) onIdleTimeout(gen uint64) {
	c.mgr.startMu.Lock()
	defer c.mgr.startMu.Unlock()

	c.mgr.mu.Lock()
	if c.mgr.closed || c.mgr.idleGen != gen || c.mgr.activeJobs > 0 || !c.mgr.startedByUs {
		c.mgr.mu.Unlock()
		return
	}
	proc := c.mgr.proc
	c.mgr.startedByUs = false
	c.mgr.proc = nil
	c.mgr.idleTimer = nil
	c.mgr.mu.Unlock()

	log.Printf("[translate-server] stopping translation server at %s after idle timeout (%v)", c.effectiveBaseURL(), c.effectiveIdleTimeout())
	c.stopServer(proc, false)
}

// Close cancels any pending idle timer, aborts any in-flight startup wait, and
// stops a translation server that was started on demand by this client.
// Safe to call multiple times.
func (c *Client) Close() {
	if c == nil {
		return
	}

	// Signal closed under mu first (before acquiring startMu) so any in-flight
	// waitUntilReady / retry loop holding startMu wakes up and returns promptly.
	c.mgr.mu.Lock()
	alreadyClosed := c.mgr.closed
	c.mgr.closed = true
	c.mgr.idleGen++
	if c.mgr.idleTimer != nil {
		c.mgr.idleTimer.Stop()
		c.mgr.idleTimer = nil
	}
	if c.mgr.closeCh == nil {
		c.mgr.closeCh = make(chan struct{})
	}
	if !alreadyClosed {
		close(c.mgr.closeCh)
	}
	c.mgr.mu.Unlock()

	c.mgr.startMu.Lock()
	defer c.mgr.startMu.Unlock()

	c.mgr.mu.Lock()
	shouldStop := c.mgr.startedByUs
	proc := c.mgr.proc
	c.mgr.startedByUs = false
	c.mgr.proc = nil
	c.mgr.mu.Unlock()

	if shouldStop {
		log.Printf("[translate-server] shutting down auto-started translation server at %s", c.effectiveBaseURL())
		c.stopServer(proc, false)
	}
}

// ensureServerReady checks whether the translation server is reachable and ready.
// If it is down and [translate].start_cmd is configured, it launches the command
// (supporting both foreground server processes and daemonizing commands) and waits
// until the server URL responds as ready or startup_timeout_seconds elapses.
func (c *Client) ensureServerReady(ctx context.Context) error {
	if !c.hasStartCmd() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("translation request canceled before starting translation server: %w", err)
	}

	c.mgr.startMu.Lock()
	defer c.mgr.startMu.Unlock()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("translation request canceled before starting translation server: %w", err)
	}

	c.mgr.mu.Lock()
	if c.mgr.closed {
		c.mgr.mu.Unlock()
		return &unreachableError{
			cause: errClientClosed,
			msg:   fmt.Sprintf("%v: %v", ErrServerUnreachable, errClientClosed),
		}
	}
	existingProc := c.mgr.proc
	c.mgr.mu.Unlock()

	baseURL := c.effectiveBaseURL()
	startupTimeout := c.effectiveStartupTimeout()

	switch c.probeServer(ctx, baseURL) {
	case probeReady:
		return nil
	case probeNotReady:
		return c.waitAndCleanupOnFailure(ctx, baseURL, startupTimeout, existingProc)
	}

	// Do not misinterpret a canceled/expired context during probeServer as "server is down".
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("translation request canceled while probing translation server: %w", err)
	}

	// If we already have a live foreground process that is still binding its socket,
	// wait for it instead of spawning a duplicate server.
	if existingProc != nil && !existingProc.isExited() {
		return c.waitAndCleanupOnFailure(ctx, baseURL, startupTimeout, existingProc)
	}

	startCmd := strings.TrimSpace(c.Config.Translate.StartCmd)
	parts, err := parseCommandLine(startCmd)
	if err != nil {
		return &unreachableError{
			cause: errServerDown,
			msg:   fmt.Sprintf("%v: invalid [translate].start_cmd %q: %v", ErrServerUnreachable, startCmd, err),
		}
	}

	log.Printf("[translate-server] translation server at %s is not running; executing start_cmd: %s", baseURL, startCmd)

	mp, err := spawnManagedProcess(parts)
	if err != nil {
		return &unreachableError{
			cause: errServerDown,
			msg:   fmt.Sprintf("%v: failed to start [translate].start_cmd %q: %v", ErrServerUnreachable, startCmd, err),
		}
	}

	c.mgr.mu.Lock()
	c.mgr.proc = mp
	c.mgr.startedByUs = true
	c.mgr.mu.Unlock()

	if err := c.waitAndCleanupOnFailure(ctx, baseURL, startupTimeout, mp); err != nil {
		return err
	}

	log.Printf("[translate-server] translation server at %s is ready", baseURL)
	return nil
}

// waitAndCleanupOnFailure waits for the translation server to become ready and,
// if startup fails or times out (as opposed to caller context cancellation or
// client Close), cleans up the managed process so a wedged server is not leaked.
// Caller must hold c.mgr.startMu.
func (c *Client) waitAndCleanupOnFailure(ctx context.Context, baseURL string, timeout time.Duration, mp *managedProcess) error {
	err := c.waitUntilReady(ctx, baseURL, timeout, mp)
	if err == nil {
		return nil
	}
	if mp != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errClientClosed) {
		c.mgr.mu.Lock()
		if c.mgr.proc == mp {
			c.mgr.proc = nil
			c.mgr.startedByUs = false
		}
		c.mgr.mu.Unlock()
		c.stopServer(mp, true)
	}
	return err
}

func (c *Client) waitUntilReady(ctx context.Context, baseURL string, timeout time.Duration, mp *managedProcess) error {
	deadlineTimer := time.NewTimer(timeout)
	defer deadlineTimer.Stop()

	probeInterval := c.effectiveProbeInterval()
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()

	closeCh := c.closeChan()
	var procDone <-chan struct{}
	if mp != nil {
		procDone = mp.done
	}

	for {
		select {
		case <-closeCh:
			return &unreachableError{
				cause: errClientClosed,
				msg:   fmt.Sprintf("%v: %v", ErrServerUnreachable, errClientClosed),
			}
		case <-ctx.Done():
			return fmt.Errorf("translation request canceled while waiting for translation server startup: %w", ctx.Err())
		default:
		}

		if c.probeServer(ctx, baseURL) == probeReady {
			return nil
		}

		select {
		case <-closeCh:
			return &unreachableError{
				cause: errClientClosed,
				msg:   fmt.Sprintf("%v: %v", ErrServerUnreachable, errClientClosed),
			}

		case <-ctx.Done():
			return fmt.Errorf("translation request canceled while waiting for translation server startup: %w", ctx.Err())

		case <-procDone:
			// Direct child exited. If it exited non-zero, check one last time whether the
			// server is already up; otherwise fail fast instead of waiting for timeout.
			// If it exited 0 (daemonizing command such as systemctl or a background wrapper),
			// keep polling baseURL until ready or timeout.
			procDone = nil
			if mp.exitErr != nil {
				if c.probeServer(ctx, baseURL) == probeReady {
					return nil
				}
				return &unreachableError{
					cause: errServerDown,
					msg: fmt.Sprintf("%v: start_cmd exited with error (%v)%s",
						ErrServerUnreachable, mp.exitErr, formatProcessTailSuffix(mp)),
				}
			}

		case <-deadlineTimer.C:
			if c.probeServer(ctx, baseURL) == probeReady {
				return nil
			}
			return &unreachableError{
				cause: errServerDown,
				msg: fmt.Sprintf("%v: translation server at %s did not become ready within %v%s",
					ErrServerUnreachable, baseURL, timeout, formatProcessTailSuffix(mp)),
			}

		case <-ticker.C:
		}
	}
}

func (c *Client) probeServer(ctx context.Context, baseURL string) probeState {
	probeCtx, cancel := context.WithTimeout(ctx, c.effectiveProbeTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/health", nil)
	if err != nil {
		return probeDown
	}

	var transport http.RoundTripper
	if c != nil && c.HTTPClient != nil {
		transport = c.HTTPClient.Transport
	}
	probeClient := &http.Client{
		Transport: transport,
		Timeout:   c.effectiveProbeTimeout(),
	}

	resp, err := probeClient.Do(req)
	if err != nil {
		return probeDown
	}
	// Best-effort bounded read of optional health JSON; body read errors fall back to HTTP status classification.
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// Best-effort close of short-lived probe response body.
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode >= 500 {
		return probeNotReady
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var health struct {
			Ready  *bool  `json:"ready"`
			Status string `json:"status"`
		}
		if json.Unmarshal(bodyBytes, &health) == nil {
			if health.Ready != nil && !*health.Ready {
				return probeNotReady
			}
			switch strings.ToLower(strings.TrimSpace(health.Status)) {
			case "loading", "starting", "not_ready", "initializing":
				return probeNotReady
			}
		}
		return probeReady
	}

	// Non-5xx HTTP responses (e.g., 404/405 for servers without /health) mean an HTTP
	// server is listening at baseURL; POST /translate will verify readiness.
	return probeReady
}

func (c *Client) stopServer(proc *managedProcess, forcePGID bool) {
	stopCmdStr := ""
	if c != nil && c.Config != nil {
		stopCmdStr = strings.TrimSpace(c.Config.Translate.StopCmd)
	}

	if stopCmdStr != "" {
		if err := runStopCommand(stopCmdStr); err != nil {
			log.Printf("[translate-server] stop_cmd %q failed: %v", stopCmdStr, err)
		}
	}

	if proc == nil {
		return
	}

	grace := c.effectiveStopGracePeriod()
	if !proc.isExited() {
		terminateProcessGroup(proc.pgid, proc.done, grace)
		return
	}

	// Foreground command already exited (e.g., daemonizing wrapper script).
	// If no stop_cmd was configured and backgrounded descendants stayed in the
	// child process group, terminate that group if startup failed (forcePGID) or
	// the server at baseURL is still responding.
	if stopCmdStr == "" {
		hasAlivePGID := proc.hadPGIDDescendants && proc.pgid > 0 && processGroupAlive(proc.pgid)
		if forcePGID && hasAlivePGID {
			terminateProcessGroup(proc.pgid, nil, grace)
			return
		}
		serverStillUp := c.probeServer(context.Background(), c.effectiveBaseURL()) != probeDown
		if hasAlivePGID && serverStillUp {
			terminateProcessGroup(proc.pgid, nil, grace)
			return
		}
		if serverStillUp {
			log.Printf("[translate-server] server at %s was started by a daemonizing start_cmd; configure [translate].stop_cmd to stop it automatically", c.effectiveBaseURL())
		}
	}
}

func runStopCommand(stopCmdStr string) error {
	parts, err := parseCommandLine(stopCmdStr)
	if err != nil {
		return fmt.Errorf("invalid stop_cmd: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultStopCmdTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, parts[0], parts[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		trimmed := strings.TrimSpace(string(out))
		if trimmed != "" {
			return fmt.Errorf("%w: %s", err, trimmed)
		}
		return err
	}
	return nil
}

func spawnManagedProcess(parts []string) (*managedProcess, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create output pipe: %w", err)
	}

	cmd := exec.Command(parts[0], parts[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = w
	cmd.Stderr = w

	if err := cmd.Start(); err != nil {
		// Best-effort cleanup of newly created pipe descriptors after failed exec.
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	// Close parent's write end so EOF is observed when child (and any inheriting descendants) exit.
	_ = w.Close()

	tail := newTailBuffer(maxOutputTailBytes)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		drainProcessOutput(r, tail)
	}()

	pgid := 0
	if cmd.Process != nil {
		pgid = cmd.Process.Pid
	}

	mp := &managedProcess{
		cmd:        cmd,
		pgid:       pgid,
		done:       make(chan struct{}),
		drainDone:  drainDone,
		outputTail: tail,
	}

	go func() {
		waitErr := cmd.Wait()
		hasDesc := false
		if waitErr == nil && pgid > 0 && processGroupAlive(pgid) {
			hasDesc = true
		}
		mp.exitErr = waitErr
		mp.hadPGIDDescendants = hasDesc
		close(mp.done)
	}()

	return mp, nil
}

func drainProcessOutput(r io.ReadCloser, tail *tailBuffer) {
	defer func() {
		// Best-effort close of pipe read end after EOF or read error.
		_ = r.Close()
	}()
	br := bufio.NewReaderSize(r, drainLineBufBytes)
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(chunk) > 0 {
			if isPrefix {
				tail.Append(chunk)
			} else {
				tail.Append(append(append([]byte(nil), chunk...), '\n'))
			}
			if trimmed := strings.TrimRight(string(chunk), "\r\n"); trimmed != "" {
				log.Printf("[translate-server] %s", trimmed)
			}
		}
		if err != nil {
			return
		}
	}
}

func processGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func terminateProcessGroup(pgid int, done <-chan struct{}, grace time.Duration) {
	if pgid <= 0 {
		return
	}
	// ESRCH is expected if the process group already exited; polling below verifies termination.
	_ = syscall.Kill(-pgid, syscall.SIGTERM)

	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		leaderExited := true
		if done != nil {
			select {
			case <-done:
			default:
				leaderExited = false
			}
		}
		if leaderExited && !processGroupAlive(pgid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Escalate to SIGKILL; ESRCH is expected if the group exited right at the deadline.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if done != nil {
		select {
		case <-done:
		case <-time.After(1 * time.Second):
		}
	}
}

func formatProcessTailSuffix(mp *managedProcess) string {
	if mp == nil || mp.outputTail == nil {
		return ""
	}
	if mp.drainDone != nil && mp.isExited() {
		select {
		case <-mp.drainDone:
		case <-time.After(100 * time.Millisecond):
		}
	}
	out := mp.outputTail.String()
	if out == "" {
		return ""
	}
	return fmt.Sprintf("; output: %s", out)
}

// parseCommandLine splits a command string into argv tokens respecting single quotes,
// double quotes, and backslash escapes, and expands leading "~" / "~/" paths.
func parseCommandLine(cmdStr string) ([]string, error) {
	cmdStr = strings.TrimSpace(cmdStr)
	if cmdStr == "" {
		return nil, errors.New("empty command")
	}

	var parts []string
	var current strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	tokenStarted := false

	for _, r := range cmdStr {
		if escaped {
			current.WriteRune(r)
			escaped = false
			tokenStarted = true
			continue
		}
		if r == '\\' && !inSingle {
			escaped = true
			tokenStarted = true
			continue
		}
		if r == '\'' && !inDouble {
			inSingle = !inSingle
			tokenStarted = true
			continue
		}
		if r == '"' && !inSingle {
			inDouble = !inDouble
			tokenStarted = true
			continue
		}
		if (r == ' ' || r == '\t') && !inSingle && !inDouble {
			if tokenStarted {
				parts = append(parts, current.String())
				current.Reset()
				tokenStarted = false
			}
			continue
		}
		current.WriteRune(r)
		tokenStarted = true
	}

	if escaped {
		return nil, fmt.Errorf("unterminated escape sequence in command %q", cmdStr)
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unclosed quote in command %q", cmdStr)
	}
	if tokenStarted {
		parts = append(parts, current.String())
	}
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return nil, errors.New("empty command")
	}

	for i, tok := range parts {
		parts[i] = expandLeadingTildeArg(tok)
	}
	return parts, nil
}

func expandLeadingTildeArg(arg string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return arg
	}
	if arg == "~" {
		return home
	}
	if strings.HasPrefix(arg, "~/") {
		return filepath.Join(home, arg[2:])
	}
	if eqIdx := strings.Index(arg, "=~/"); eqIdx > 0 {
		prefix := arg[:eqIdx+1]
		rest := arg[eqIdx+3:]
		return prefix + filepath.Join(home, rest)
	}
	return arg
}
