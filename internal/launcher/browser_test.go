package launcher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mockLookPath(available map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if p, ok := available[name]; ok {
			return p, nil
		}
		return "", errors.New("executable file not found in $PATH")
	}
}

func TestResolveBrowser_AutoDetectionPriority(t *testing.T) {
	t.Run("prefers_google_chrome_over_chromium", func(t *testing.T) {
		look := mockLookPath(map[string]string{
			"google-chrome": "/usr/bin/google-chrome",
			"chromium":      "/usr/bin/chromium",
			"xdg-open":      "/usr/bin/xdg-open",
		})
		bin, isChromium, err := ResolveBrowser("", look)
		if err != nil {
			t.Fatalf("ResolveBrowser returned unexpected error: %v", err)
		}
		if bin != "/usr/bin/google-chrome" || !isChromium {
			t.Errorf("got (%q, %v), want (%q, true)", bin, isChromium, "/usr/bin/google-chrome")
		}
	})

	t.Run("picks_next_chromium_candidate", func(t *testing.T) {
		look := mockLookPath(map[string]string{
			"brave-browser": "/usr/bin/brave-browser",
			"xdg-open":      "/usr/bin/xdg-open",
		})
		bin, isChromium, err := ResolveBrowser("", look)
		if err != nil {
			t.Fatalf("ResolveBrowser returned unexpected error: %v", err)
		}
		if bin != "/usr/bin/brave-browser" || !isChromium {
			t.Errorf("got (%q, %v), want (%q, true)", bin, isChromium, "/usr/bin/brave-browser")
		}
	})

	t.Run("falls_back_to_xdg_open", func(t *testing.T) {
		look := mockLookPath(map[string]string{
			"xdg-open": "/usr/bin/xdg-open",
		})
		bin, isChromium, err := ResolveBrowser("", look)
		if err != nil {
			t.Fatalf("ResolveBrowser returned unexpected error: %v", err)
		}
		if bin != "/usr/bin/xdg-open" || isChromium {
			t.Errorf("got (%q, %v), want (%q, false)", bin, isChromium, "/usr/bin/xdg-open")
		}
	})

	t.Run("error_when_nothing_available", func(t *testing.T) {
		look := mockLookPath(map[string]string{})
		if _, _, err := ResolveBrowser("", look); err == nil {
			t.Fatal("expected error when no browser or xdg-open is found, got nil")
		}
	})
}

func TestResolveBrowser_PreferredOverride(t *testing.T) {
	cases := []struct {
		name           string
		preferred      string
		resolved       string
		wantIsChromium bool
	}{
		{
			name:           "chromium_full_path",
			preferred:      "/usr/bin/chromium",
			resolved:       "/usr/bin/chromium",
			wantIsChromium: true,
		},
		{
			name:           "brave_browser_name",
			preferred:      "brave-browser",
			resolved:       "/usr/bin/brave-browser",
			wantIsChromium: true,
		},
		{
			name:           "microsoft_edge_stable",
			preferred:      "microsoft-edge-stable",
			resolved:       "/usr/bin/microsoft-edge-stable",
			wantIsChromium: true,
		},
		{
			name:           "firefox_command",
			preferred:      "firefox",
			resolved:       "/usr/bin/firefox",
			wantIsChromium: false,
		},
		{
			name:           "firefox_full_path",
			preferred:      "/usr/local/bin/firefox",
			resolved:       "/usr/local/bin/firefox",
			wantIsChromium: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			look := mockLookPath(map[string]string{
				tc.preferred:    tc.resolved,
				"google-chrome": "/usr/bin/google-chrome",
			})
			bin, isChromium, err := ResolveBrowser("  "+tc.preferred+"  ", look)
			if err != nil {
				t.Fatalf("ResolveBrowser(%q) error = %v", tc.preferred, err)
			}
			if bin != tc.resolved || isChromium != tc.wantIsChromium {
				t.Errorf("got (%q, %v), want (%q, %v)", bin, isChromium, tc.resolved, tc.wantIsChromium)
			}
		})
	}

	t.Run("missing_preferred_browser_errors", func(t *testing.T) {
		look := mockLookPath(map[string]string{
			"google-chrome": "/usr/bin/google-chrome",
		})
		if _, _, err := ResolveBrowser("nonexistent-browser", look); err == nil {
			t.Fatal("expected error when preferred browser is missing, got nil")
		}
	})
}

func TestBuildArgs(t *testing.T) {
	url := "http://127.0.0.1:8080/?bootstrap=deadbeef"
	profileDir := filepath.Join(t.TempDir(), "browser-profile")

	gotWithProfile := BuildArgs(url, true, profileDir)
	wantWithProfile := []string{
		"--app=" + url,
		"--class=chrome-127.0.0.1__-Default",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
	}
	if !reflect.DeepEqual(gotWithProfile, wantWithProfile) {
		t.Errorf("BuildArgs(chromium with profile) = %v, want %v", gotWithProfile, wantWithProfile)
	}

	gotNoProfile := BuildArgs(url, true, "  ")
	wantNoProfile := []string{
		"--app=" + url,
		"--class=chrome-127.0.0.1__-Default",
	}
	if !reflect.DeepEqual(gotNoProfile, wantNoProfile) {
		t.Errorf("BuildArgs(chromium without profile) = %v, want %v", gotNoProfile, wantNoProfile)
	}

	gotFallback := BuildArgs(url, false, profileDir)
	wantFallback := []string{url}
	if !reflect.DeepEqual(gotFallback, wantFallback) {
		t.Errorf("BuildArgs(fallback) = %v, want %v", gotFallback, wantFallback)
	}
}

func TestWithEnvVar(t *testing.T) {
	base := []string{"DISPLAY=:0", "CHROME_DESKTOP=google-chrome.desktop", "LANG=C.UTF-8"}
	got := withEnvVar(base, "CHROME_DESKTOP", "undined.desktop")
	want := []string{"DISPLAY=:0", "LANG=C.UTF-8", "CHROME_DESKTOP=undined.desktop"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("withEnvVar replace = %v, want %v", got, want)
	}

	added := withEnvVar([]string{"DISPLAY=:0"}, "CHROME_DESKTOP", "undined.desktop")
	wantAdded := []string{"DISPLAY=:0", "CHROME_DESKTOP=undined.desktop"}
	if !reflect.DeepEqual(added, wantAdded) {
		t.Errorf("withEnvVar append = %v, want %v", added, wantAdded)
	}

	if invalid := withEnvVar([]string{"DISPLAY=:0"}, "BAD=KEY", "val"); !reflect.DeepEqual(invalid, []string{"DISPLAY=:0"}) {
		t.Errorf("withEnvVar invalid key = %v, want unchanged", invalid)
	}
}

func TestEnsureProfileDir(t *testing.T) {
	tmpDir := t.TempDir()
	profileDir := filepath.Join(tmpDir, "browser-profile")

	got, err := ensureProfileDir(profileDir)
	if err != nil {
		t.Fatalf("ensureProfileDir new dir failed: %v", err)
	}
	if got != profileDir {
		t.Errorf("ensureProfileDir returned %q, want %q", got, profileDir)
	}
	info, err := os.Lstat(profileDir)
	if err != nil {
		t.Fatalf("Lstat profileDir failed: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Errorf("profileDir mode = %#o IsDir=%v, want 0700 dir", info.Mode().Perm(), info.IsDir())
	}

	// Over-permissive existing directory must be tightened to 0700.
	if err := os.Chmod(profileDir, 0755); err != nil {
		t.Fatalf("Chmod 0755 failed: %v", err)
	}
	if _, err := ensureProfileDir(profileDir); err != nil {
		t.Fatalf("ensureProfileDir existing permissive dir failed: %v", err)
	}
	if infoAfter, err := os.Lstat(profileDir); err != nil || infoAfter.Mode().Perm() != 0700 {
		t.Errorf("profileDir after harden = (%v, %v), want 0700", infoAfter, err)
	}

	// Regular file must be rejected.
	filePath := filepath.Join(tmpDir, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if _, err := ensureProfileDir(filePath); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("ensureProfileDir on regular file = %v, want not-a-directory error", err)
	}

	// Symlink (including with trailing slash) must be rejected.
	linkPath := filepath.Join(tmpDir, "symlink-profile")
	if err := os.Symlink(profileDir, linkPath); err != nil {
		t.Fatalf("Symlink failed: %v", err)
	}
	if _, err := ensureProfileDir(linkPath); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("ensureProfileDir on symlink = %v, want symlink error", err)
	}
	if _, err := ensureProfileDir(linkPath + string(os.PathSeparator)); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("ensureProfileDir on symlink with trailing slash = %v, want symlink error", err)
	}

	// Degenerate paths must be rejected.
	for _, bad := range []string{"", ".", "..", string(os.PathSeparator)} {
		if _, err := ensureProfileDir(bad); err == nil {
			t.Errorf("ensureProfileDir(%q) = nil error, want error", bad)
		}
	}
}

func TestOpenAppWindow_ProfileAndEnv(t *testing.T) {
	tmpDir := t.TempDir()
	argsOut := filepath.Join(tmpDir, "args.txt")
	envOut := filepath.Join(tmpDir, "env.txt")
	chromeBin := filepath.Join(tmpDir, "chromium")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nprintf '%%s' \"$CHROME_DESKTOP\" > %q\nmv %q %q\nmv %q %q\n",
		argsOut+".tmp", envOut+".tmp", argsOut+".tmp", argsOut, envOut+".tmp", envOut)
	if err := os.WriteFile(chromeBin, []byte(script), 0755); err != nil {
		t.Fatalf("WriteFile mock chromium failed: %v", err)
	}

	t.Setenv("CHROME_DESKTOP", "other.desktop")
	profileDir := filepath.Join(tmpDir, "browser-profile")
	if err := OpenAppWindow("http://127.0.0.1:8080/?bootstrap=nonce", chromeBin, profileDir); err != nil {
		t.Fatalf("OpenAppWindow chromium failed: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var gotArgs, gotEnv string
	for time.Now().Before(deadline) {
		ab, errA := os.ReadFile(argsOut)
		eb, errE := os.ReadFile(envOut)
		if errA == nil && errE == nil {
			gotArgs = string(ab)
			gotEnv = string(eb)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gotEnv != "undined.desktop" {
		t.Fatalf("CHROME_DESKTOP = %q, want %q", gotEnv, "undined.desktop")
	}
	if !strings.Contains(gotArgs, "--class=chrome-127.0.0.1__-Default") || !strings.Contains(gotArgs, "--user-data-dir="+profileDir) {
		t.Fatalf("unexpected args:\n%s", gotArgs)
	}

	// Non-Chromium browser must skip ensureProfileDir cleanly.
	firefoxBin := filepath.Join(tmpDir, "firefox")
	ffOut := filepath.Join(tmpDir, "ff.txt")
	ffScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\n", ffOut)
	if err := os.WriteFile(firefoxBin, []byte(ffScript), 0755); err != nil {
		t.Fatalf("WriteFile mock firefox failed: %v", err)
	}
	nonExistentFileAsProfile := filepath.Join(tmpDir, "not-a-dir-file")
	if err := os.WriteFile(nonExistentFileAsProfile, []byte("x"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := OpenAppWindow("http://127.0.0.1:8080/?bootstrap=nonce", firefoxBin, nonExistentFileAsProfile); err != nil {
		t.Fatalf("OpenAppWindow non-chromium unexpectedly failed: %v", err)
	}
}

func TestIsChromiumBinary(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"google-chrome", true},
		{"/usr/bin/google-chrome-stable", true},
		{"/snap/bin/chromium", true},
		{"chromium-browser", true},
		{"/opt/chromium-dev/chrome-wrapper", true},
		{"brave-browser", true},
		{"microsoft-edge", true},
		{"microsoft-edge-stable", true},
		{"firefox", false},
		{"xdg-open", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := IsChromiumBinary(tc.cmd); got != tc.want {
			t.Errorf("IsChromiumBinary(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestOpenAppWindow_InvalidURLs(t *testing.T) {
	invalidURLs := []string{
		"   ",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"--app=http://evil.example",
		"http://",
	}
	for _, raw := range invalidURLs {
		if err := OpenAppWindow(raw, "", ""); err == nil {
			t.Errorf("OpenAppWindow(%q) = nil error, want validation error", raw)
		}
	}
}
