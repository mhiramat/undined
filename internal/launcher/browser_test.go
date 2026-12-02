package launcher

import (
	"errors"
	"reflect"
	"testing"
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

	gotChromium := BuildArgs(url, true)
	wantChromium := []string{
		"--app=" + url,
		"--class=UndineMail",
	}
	if !reflect.DeepEqual(gotChromium, wantChromium) {
		t.Errorf("BuildArgs(chromium) = %v, want %v", gotChromium, wantChromium)
	}

	gotFallback := BuildArgs(url, false)
	wantFallback := []string{url}
	if !reflect.DeepEqual(gotFallback, wantFallback) {
		t.Errorf("BuildArgs(fallback) = %v, want %v", gotFallback, wantFallback)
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
		if err := OpenAppWindow(raw, ""); err == nil {
			t.Errorf("OpenAppWindow(%q) = nil error, want validation error", raw)
		}
	}
}
