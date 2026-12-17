package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDisplayPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory available")
	}

	p1 := filepath.Join(home, ".config", "undined", "config.toml")
	disp1 := DisplayPath(p1)
	if disp1 != "~/.config/undined/config.toml" {
		t.Errorf("expected ~/.config/undined/config.toml, got %s", disp1)
	}

	if DisplayPath("") != "" {
		t.Errorf("expected empty string for empty path")
	}

	if DisplayPath("/var/log/syslog") != "/var/log/syslog" {
		t.Errorf("expected unchanged non-home path")
	}
}

func TestFormatTOMLValue(t *testing.T) {
	tests := []struct {
		key      string
		val      string
		expected string
	}{
		{"general.port", "8080", "8080"},
		{"patchwork.enabled", "true", "true"},
		{"patchwork.enabled", "FALSE", "false"},
		{"patchwork.timeout_seconds", "15.5", "15.5"},
		{"general.editor_cmd", "nvim +{line} {file}", `"nvim +{line} {file}"`},
		{"patchwork.delegate-users", `["dev", "reviewer"]`, `["dev", "reviewer"]`},
		{"patchwork.delegate-users", `[dev, reviewer]`, `["dev", "reviewer"]`},
		{"patchwork.delegate-users", `dev, reviewer`, `["dev", "reviewer"]`},
		{"patchwork.todo_states", `new, queued`, `["new", "queued"]`},
		{"patchwork.preferred_archives", `linux-trace`, `"linux-trace"`},
		{"gmail.sync_labels", `INBOX`, `["INBOX"]`},
		{"gmail.sync_labels", `Gmail-INBOX=INBOX, lkml/trace`, `["Gmail-INBOX=INBOX", "lkml/trace"]`},
		{"gmail.sync_labels", `[Gmail-INBOX=INBOX, lkml/trace]`, `["Gmail-INBOX=INBOX", "lkml/trace"]`},
	}

	for _, tc := range tests {
		got := FormatTOMLValue(tc.key, tc.val)
		if got != tc.expected {
			t.Errorf("FormatTOMLValue(%q, %q) = %q, expected %q", tc.key, tc.val, got, tc.expected)
		}
	}
}

func TestGetConfigValue(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.General.Port = 9090
	cfg.General.BrowserCmd = "chromium"
	cfg.Patchwork.Username = "dev"
	cfg.Patchwork.DelegateUsers = []string{"dev", "maintainer2"}
	cfg.Patchwork.TodoStates = []string{"new", "queued"}

	val, err := GetConfigValue(cfg, "general.port")
	if err != nil || val != "9090" {
		t.Fatalf("expected 9090, got %q (err: %v)", val, err)
	}

	val, err = GetConfigValue(cfg, "general.browser_cmd")
	if err != nil || val != "chromium" {
		t.Fatalf("expected chromium, got %q (err: %v)", val, err)
	}

	val, err = GetConfigValue(cfg, "patchwork.username")
	if err != nil || val != "dev" {
		t.Fatalf("expected dev, got %q (err: %v)", val, err)
	}

	val, err = GetConfigValue(cfg, "patchwork.delegate-users")
	if err != nil || val != `["dev", "maintainer2"]` {
		t.Fatalf(`expected ["dev", "maintainer2"], got %q (err: %v)`, val, err)
	}

	val, err = GetConfigValue(cfg, "patchwork.delegate_users")
	if err != nil || val != `["dev", "maintainer2"]` {
		t.Fatalf(`expected ["dev", "maintainer2"], got %q (err: %v)`, val, err)
	}

	val, err = GetConfigValue(cfg, "patchwork.todo_states")
	if err != nil || val != `["new", "queued"]` {
		t.Fatalf(`expected ["new", "queued"], got %q (err: %v)`, val, err)
	}

	val, err = GetConfigValue(cfg, "patchwork.todo-states")
	if err != nil || val != `["new", "queued"]` {
		t.Fatalf(`expected ["new", "queued"], got %q (err: %v)`, val, err)
	}

	cfg.Translate.StartCmd = "local-jp-translate serve"
	cfg.Translate.StopCmd = "systemctl --user stop local-jp-translate"
	cfg.Translate.StartupTimeoutSeconds = 45.0
	cfg.Translate.IdleTimeoutSeconds = 300

	val, err = GetConfigValue(cfg, "translate.start_cmd")
	if err != nil || val != "local-jp-translate serve" {
		t.Fatalf("GetConfigValue(translate.start_cmd) = %q (err=%v), want %q", val, err, "local-jp-translate serve")
	}
	val, err = GetConfigValue(cfg, "translate.stop_cmd")
	if err != nil || val != "systemctl --user stop local-jp-translate" {
		t.Fatalf("GetConfigValue(translate.stop_cmd) = %q (err=%v), want %q", val, err, "systemctl --user stop local-jp-translate")
	}
	val, err = GetConfigValue(cfg, "translate.startup_timeout_seconds")
	if err != nil || val != "45.0" {
		t.Fatalf("GetConfigValue(translate.startup_timeout_seconds) = %q (err=%v), want %q", val, err, "45.0")
	}
	val, err = GetConfigValue(cfg, "translate.idle_timeout_seconds")
	if err != nil || val != "300" {
		t.Fatalf("GetConfigValue(translate.idle_timeout_seconds) = %q (err=%v), want %q", val, err, "300")
	}

	_, err = GetConfigValue(cfg, "unknown.key")
	if err == nil {
		t.Fatalf("expected error for unknown key")
	}
}

func TestSetTOMLValue(t *testing.T) {
	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "config.toml")

	initialContent := `# Configuration File
[general]
# Web server port
port = 8080
host = "127.0.0.1"

[patchwork]
# Existing comment
enabled = true
# Another comment
delegate-users = ["dev"]

[tags."$cl_1"]
tag = "Critical"
`
	if err := os.WriteFile(confPath, []byte(initialContent), 0600); err != nil {
		t.Fatalf("failed to write initial file: %v", err)
	}

	// 1. Update existing key: patchwork.delegate-users
	err := SetTOMLValue(confPath, "patchwork.delegate-users", `["dev", "reviewer", "maintainer"]`)
	if err != nil {
		t.Fatalf("SetTOMLValue failed: %v", err)
	}

	contentBytes, _ := os.ReadFile(confPath)
	content := string(contentBytes)

	if !strings.Contains(content, `delegate-users = ["dev", "reviewer", "maintainer"]`) {
		t.Errorf("expected updated delegate-users in file, got:\n%s", content)
	}
	// Verify comments were preserved
	if !strings.Contains(content, "# Existing comment") || !strings.Contains(content, "# Another comment") {
		t.Errorf("expected comments to be preserved, got:\n%s", content)
	}

	// 2. Insert new key in existing section: patchwork.default_project
	err = SetTOMLValue(confPath, "patchwork.default_project", "linux-trace")
	if err != nil {
		t.Fatalf("SetTOMLValue insert failed: %v", err)
	}

	contentBytes, _ = os.ReadFile(confPath)
	content = string(contentBytes)
	if !strings.Contains(content, `default_project = "linux-trace"`) {
		t.Errorf("expected inserted default_project in file, got:\n%s", content)
	}

	// 2b. Insert todo_states array: patchwork.todo_states
	err = SetTOMLValue(confPath, "patchwork.todo_states", `["new", "queued"]`)
	if err != nil {
		t.Fatalf("SetTOMLValue todo_states failed: %v", err)
	}

	contentBytes, _ = os.ReadFile(confPath)
	content = string(contentBytes)
	if !strings.Contains(content, `todo_states = ["new", "queued"]`) {
		t.Errorf("expected inserted todo_states in file, got:\n%s", content)
	}

	// 3. Add key to brand new section: lkml.b4_cmd
	err = SetTOMLValue(confPath, "lkml.b4_cmd", "b4")
	if err != nil {
		t.Fatalf("SetTOMLValue new section failed: %v", err)
	}

	contentBytes, _ = os.ReadFile(confPath)
	content = string(contentBytes)
	if !strings.Contains(content, "[lkml]") || !strings.Contains(content, `b4_cmd = "b4"`) {
		t.Errorf("expected new section [lkml] with b4_cmd, got:\n%s", content)
	}

	// 4. Verify file can be cleanly loaded by config.Load
	cfg, err := Load(confPath)
	if err != nil {
		t.Fatalf("failed to reload modified config: %v", err)
	}
	users := cfg.Patchwork.GetDelegateUsers()
	if len(users) != 3 || users[1] != "reviewer" {
		t.Errorf("unexpected loaded delegate users: %#v", users)
	}
	if cfg.LKML.B4Cmd != "b4" {
		t.Errorf("expected b4_cmd 'b4', got %q", cfg.LKML.B4Cmd)
	}
	if cfg.Patchwork.DefaultProject != "linux-trace" {
		t.Errorf("expected default_project 'linux-trace', got %q", cfg.Patchwork.DefaultProject)
	}

	// 5. Verify error on invalid key format
	err = SetTOMLValue(confPath, "invalidkey", "val")
	if err == nil {
		t.Fatalf("expected error on invalid key format without dot")
	}

	// 6. Verify atomic write created file with 0600 mode
	info, err := os.Stat(confPath)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	// On unix, check owner read/write (0600)
	if info.Mode().Perm()&0077 != 0 {
		t.Errorf("expected strict permissions (0600), got %o", info.Mode().Perm())
	}
}

func TestGetAndSetIMAPAndGmailConfig(t *testing.T) {
	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "config.toml")

	if err := SetTOMLValue(confPath, "imap.enabled", "false"); err != nil {
		t.Fatalf("SetTOMLValue(imap.enabled) failed: %v", err)
	}
	if err := SetTOMLValue(confPath, "gmail.enabled", "true"); err != nil {
		t.Fatalf("SetTOMLValue(gmail.enabled) failed: %v", err)
	}
	if err := SetTOMLValue(confPath, "gmail.use_for_send", "true"); err != nil {
		t.Fatalf("SetTOMLValue(gmail.use_for_send) failed: %v", err)
	}
	if err := SetTOMLValue(confPath, "gmail.email", "dev@kernel.org"); err != nil {
		t.Fatalf("SetTOMLValue(gmail.email) failed: %v", err)
	}
	if err := SetTOMLValue(confPath, "gmail.client_secret", "super-secret-gmail-val"); err != nil {
		t.Fatalf("SetTOMLValue(gmail.client_secret) failed: %v", err)
	}
	if err := SetTOMLValue(confPath, "gmail.sync_labels", "Gmail-INBOX=INBOX, lkml/trace"); err != nil {
		t.Fatalf("SetTOMLValue(gmail.sync_labels) failed: %v", err)
	}
	if err := SetTOMLValue(confPath, "gmail.timeout_seconds", "45.5"); err != nil {
		t.Fatalf("SetTOMLValue(gmail.timeout_seconds) failed: %v", err)
	}

	cfg, err := Load(confPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	checks := []struct {
		key  string
		want string
	}{
		{"imap.enabled", "false"},
		{"gmail.enabled", "true"},
		{"gmail.use_for_send", "true"},
		{"gmail.email", "dev@kernel.org"},
		{"gmail.sync_labels", `["Gmail-INBOX=INBOX", "lkml/trace"]`},
		{"gmail.tag_label_prefix", "undine/"},
		{"gmail.poll_interval_seconds", "60"},
		{"gmail.timeout_seconds", "45.5"},
	}
	for _, tc := range checks {
		got, err := GetConfigValue(cfg, tc.key)
		if err != nil || got != tc.want {
			t.Errorf("GetConfigValue(%q) = (%q, %v), want (%q, nil)", tc.key, got, err, tc.want)
		}
	}

	secDump, err := GetConfigValue(cfg, "gmail")
	if err != nil {
		t.Fatalf("GetConfigValue(gmail) failed: %v", err)
	}
	if strings.Contains(secDump, "super-secret-gmail-val") {
		t.Errorf("GetConfigValue(gmail) leaked client_secret: %s", secDump)
	}
}
