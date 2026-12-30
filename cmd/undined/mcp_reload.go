package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"undined-go/internal/mcp"
)

const (
	defaultMCPReloadPollInterval = 500 * time.Millisecond
	defaultMCPReloadDebounce     = 400 * time.Millisecond
)

type fileFingerprint struct {
	exists    bool
	isRegular bool
	isExec    bool
	size      int64
	modTime   time.Time
	dev       uint64
	ino       uint64
}

func statFileFingerprint(path string) fileFingerprint {
	if strings.TrimSpace(path) == "" {
		return fileFingerprint{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileFingerprint{}
	}
	fp := fileFingerprint{
		exists:    true,
		isRegular: info.Mode().IsRegular(),
		isExec:    info.Mode().Perm()&0111 != 0,
		size:      info.Size(),
		modTime:   info.ModTime(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		fp.dev = uint64(st.Dev)
		fp.ino = uint64(st.Ino)
	}
	return fp
}

func (fp fileFingerprint) equal(other fileFingerprint) bool {
	return fp.exists == other.exists &&
		fp.isRegular == other.isRegular &&
		fp.isExec == other.isExec &&
		fp.size == other.size &&
		fp.modTime.Equal(other.modTime) &&
		fp.dev == other.dev &&
		fp.ino == other.ino
}

func (fp fileFingerprint) isValidExecutable() bool {
	return fp.exists && fp.isRegular && fp.isExec && fp.size > 0
}

// resolveReloadExecutablePath returns the on-disk executable path suitable for syscall.Exec.
// On Linux, /proc/self/exe gains a " (deleted)" suffix when the binary is replaced on disk;
// stripping that suffix yields the path of the newly installed binary.
func resolveReloadExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe = strings.TrimSpace(exe)
	if exe == "" {
		return "", errors.New("empty executable path")
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	return filepath.Clean(exe), nil
}

type mcpReloadWatcher struct {
	exePath        string
	configPath     string
	initialExe     fileFingerprint
	initialCfg     fileFingerprint
	pendingExe     *fileFingerprint
	pendingExeAt   time.Time
	pendingCfg     *fileFingerprint
	pendingCfgAt   time.Time
	lastReason     string
	pollInterval   time.Duration
	debounceWindow time.Duration
	now            func() time.Time
}

func newMCPReloadWatcher(exePath, configPath string) *mcpReloadWatcher {
	w := &mcpReloadWatcher{
		exePath:        strings.TrimSpace(exePath),
		configPath:     strings.TrimSpace(configPath),
		pollInterval:   defaultMCPReloadPollInterval,
		debounceWindow: defaultMCPReloadDebounce,
		now:            time.Now,
	}
	w.resetBaselines()
	return w
}

func (w *mcpReloadWatcher) resetBaselines() {
	if w == nil {
		return
	}
	w.initialExe = statFileFingerprint(w.exePath)
	w.initialCfg = statFileFingerprint(w.configPath)
	w.pendingExe = nil
	w.pendingCfg = nil
	w.lastReason = ""
}

// changed reports whether the watched executable or configuration file has changed
// and remained stable for at least debounceWindow.
func (w *mcpReloadWatcher) changed() (string, bool) {
	if w == nil {
		return "", false
	}
	now := w.now()

	if w.exePath != "" {
		cur := statFileFingerprint(w.exePath)
		if cur.isValidExecutable() && !cur.equal(w.initialExe) {
			if w.pendingExe == nil || !cur.equal(*w.pendingExe) {
				cp := cur
				w.pendingExe = &cp
				w.pendingExeAt = now
			} else if now.Sub(w.pendingExeAt) >= w.debounceWindow {
				w.lastReason = fmt.Sprintf("binary updated (%s)", w.exePath)
				return w.lastReason, true
			}
		} else {
			w.pendingExe = nil
		}
	}

	if w.configPath != "" {
		cur := statFileFingerprint(w.configPath)
		if !cur.equal(w.initialCfg) {
			if w.pendingCfg == nil || !cur.equal(*w.pendingCfg) {
				cp := cur
				w.pendingCfg = &cp
				w.pendingCfgAt = now
			} else if now.Sub(w.pendingCfgAt) >= w.debounceWindow {
				w.lastReason = fmt.Sprintf("config updated (%s)", w.configPath)
				return w.lastReason, true
			}
		} else {
			w.pendingCfg = nil
		}
	}

	return "", false
}

// waitFDReadable polls fd for readability up to timeout using select(2).
func waitFDReadable(fd int, timeout time.Duration) (bool, error) {
	const maxSelectFD = 1024
	if fd < 0 || fd >= maxSelectFD {
		return true, nil
	}
	var rfds syscall.FdSet
	bitsPerWord := int(unsafe.Sizeof(rfds.Bits[0]) * 8)
	rfds.Bits[fd/bitsPerWord] |= 1 << (uint(fd) % uint(bitsPerWord))

	tv := syscall.NsecToTimeval(timeout.Nanoseconds())
	n, err := syscall.Select(fd+1, &rfds, nil, nil, &tv)
	if err != nil {
		if errors.Is(err, syscall.EINTR) {
			return false, nil
		}
		return false, err
	}
	return n > 0, nil
}

// waitForInputOrReload blocks until fd is readable, ctx is cancelled, or a watched file changes.
func (w *mcpReloadWatcher) waitForInputOrReload(ctx context.Context, fd int) error {
	poll := w.pollInterval
	if poll <= 0 {
		poll = defaultMCPReloadPollInterval
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, ok := w.changed(); ok {
			return mcp.ErrReloadRequested
		}
		ready, err := waitFDReadable(fd, poll)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
	}
}

func runMCPSTDIO(ctx context.Context, base *BaseRuntime, confFile string, autoReload bool) error {
	mcpServer := BuildMCPServer(base)
	if !autoReload {
		return mcpServer.HandleSTDIO(ctx, os.Stdin, os.Stdout)
	}

	exePath, exeErr := resolveReloadExecutablePath()
	if exeErr != nil {
		log.Printf("Warning: MCP STDIO auto-reload disabled: could not resolve executable path: %v", exeErr)
		return mcpServer.HandleSTDIO(ctx, os.Stdin, os.Stdout)
	}
	watcher := newMCPReloadWatcher(exePath, confFile)
	stdinFD := int(os.Stdin.Fd())
	log.Printf("MCP STDIO auto-reload enabled (watching binary=%q, config=%q)", exePath, confFile)

	for {
		err := mcpServer.HandleSTDIOWithOptions(ctx, os.Stdin, os.Stdout, mcp.STDIOOptions{
			UnbufferedRead: true,
			WaitForReadable: func(waitCtx context.Context) error {
				return watcher.waitForInputOrReload(waitCtx, stdinFD)
			},
			ShouldReload: func() bool {
				_, ok := watcher.changed()
				return ok
			},
		})
		if !errors.Is(err, mcp.ErrReloadRequested) {
			return err
		}

		reason := watcher.lastReason
		if reason == "" {
			reason = "update detected"
		}
		if !statFileFingerprint(exePath).isValidExecutable() {
			log.Printf("Warning: MCP STDIO auto-reload skipped: executable %q is not ready", exePath)
			watcher.resetBaselines()
			continue
		}

		log.Printf("MCP STDIO reloading in place via execve (%s)", reason)
		if closeErr := base.Close(); closeErr != nil {
			log.Printf("Warning: database close error before MCP reload: %v", closeErr)
		}

		if execErr := syscall.Exec(exePath, os.Args, os.Environ()); execErr != nil {
			// Re-open storage is not attempted after Close; surface the exec error cleanly.
			return fmt.Errorf("failed to re-exec %s during MCP auto-reload: %w", exePath, execErr)
		}
		return io.EOF
	}
}
