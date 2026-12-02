// Package launcher starts UndineD's Web UI in a standalone desktop browser window.
package launcher

import (
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// chromiumCandidates is the priority-ordered list of Chromium-family browsers
// supporting --app mode.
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
func OpenAppWindow(targetURL, preferredBrowser string) error {
	targetURL = strings.TrimSpace(targetURL)
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("target URL must be a valid http or https URL")
	}

	bin, isChromium, err := ResolveBrowser(preferredBrowser, exec.LookPath)
	if err != nil {
		return err
	}

	args := BuildArgs(targetURL, isChromium)
	cmd := exec.Command(bin, args...)

	// Detach from daemon's process group so Ctrl+C / SIGINT on undined
	// does not unexpectedly terminate the user's browser session.
	// Nil Stdout/Stderr default to os.DevNull, keeping daemon logs clean.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to launch browser %q: %w", bin, err)
	}

	// Reap child process asynchronously to prevent zombie processes.
	go func() {
		_ = cmd.Wait() // Browser process outlives launch; exit status is asynchronous and non-fatal.
	}()

	return nil
}

// ResolveBrowser locates the browser binary and reports whether it supports
// Chromium --app flags.
func ResolveBrowser(preferred string, lookPath func(string) (string, error)) (string, bool, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	preferred = strings.TrimSpace(preferred)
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

	return "", false, errors.New("no supported browser or xdg-open found in PATH")
}

// BuildArgs constructs the command-line arguments for the target browser.
func BuildArgs(targetURL string, isChromium bool) []string {
	if isChromium {
		return []string{
			"--app=" + targetURL,
			"--class=UndineMail",
		}
	}
	return []string{targetURL}
}

// IsChromiumBinary reports whether the executable basename belongs to the Chromium family.
func IsChromiumBinary(cmd string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(cmd)))
	for _, c := range chromiumCandidates {
		if base == c {
			return true
		}
	}
	return strings.Contains(base, "chrome") || strings.Contains(base, "chromium")
}
