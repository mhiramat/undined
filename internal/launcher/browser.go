// Package launcher starts UndineD's Web UI in a standalone desktop browser window.
package launcher

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"undined-go/internal/constants"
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
// When userDataDir is non-empty and the resolved browser is Chromium-based,
// it initializes an isolated 0700 profile directory and sets CHROME_DESKTOP
// so desktop docks bind the window to the application's .desktop launcher.
// If no Chromium-based browser is found, it falls back to xdg-open.
func OpenAppWindow(targetURL, preferredBrowser, userDataDir string) error {
	targetURL = strings.TrimSpace(targetURL)
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("target URL must be a valid http or https URL")
	}

	bin, isChromium, err := ResolveBrowser(preferredBrowser, exec.LookPath)
	if err != nil {
		return err
	}

	rawProfile := strings.TrimSpace(userDataDir)
	profileDir := ""
	if isChromium && rawProfile != "" {
		cleaned, err := ensureProfileDir(rawProfile)
		if err != nil {
			return err
		}
		profileDir = cleaned
	}

	args := BuildArgs(targetURL, isChromium, profileDir)
	cmd := exec.Command(bin, args...)
	if isChromium {
		cmd.Env = withEnvVar(os.Environ(), "CHROME_DESKTOP", constants.DesktopEntryName)
	}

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

func ensureProfileDir(profileDir string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(profileDir))
	if cleaned == "" || cleaned == "." || cleaned == ".." || cleaned == filepath.Dir(cleaned) {
		return "", fmt.Errorf("invalid browser profile directory %q", profileDir)
	}
	parent := filepath.Dir(cleaned)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", fmt.Errorf("create browser profile parent directory %q: %w", parent, err)
	}
	if err := os.Mkdir(cleaned, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create browser profile directory %q: %w", cleaned, err)
	}
	info, err := os.Lstat(cleaned)
	if err != nil {
		return "", fmt.Errorf("inspect browser profile directory %q: %w", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("browser profile path %q must not be a symlink", cleaned)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("browser profile path %q exists and is not a directory", cleaned)
	}
	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(cleaned, 0700); err != nil {
			return "", fmt.Errorf("tighten permissions on browser profile directory %q: %w", cleaned, err)
		}
	}
	return cleaned, nil
}

func withEnvVar(env []string, key, value string) []string {
	if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, '\x00') {
		out := make([]string, len(env))
		copy(out, env)
		return out
	}
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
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
func BuildArgs(targetURL string, isChromium bool, userDataDir string) []string {
	if !isChromium {
		return []string{targetURL}
	}
	args := []string{
		"--app=" + targetURL,
		"--class=" + constants.AppWMClass,
	}
	if profileDir := strings.TrimSpace(userDataDir); profileDir != "" {
		args = append(args,
			"--user-data-dir="+profileDir,
			"--no-first-run",
			"--no-default-browser-check",
		)
	}
	return args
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
