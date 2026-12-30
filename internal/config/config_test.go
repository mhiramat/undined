package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"undined-go/internal/constants"
)

func TestDefaultConfig(t *testing.T) {
	cfg := NewDefaultConfig()
	if cfg.General.Port != 8080 {
		t.Fatalf("expected port 8080, got %d", cfg.General.Port)
	}
	if cfg.General.Host != "127.0.0.1" {
		t.Fatalf("expected host 127.0.0.1, got %s", cfg.General.Host)
	}
	if cfg.SMTP.TransferEncoding != "8bit" {
		t.Fatalf("expected transfer encoding 8bit, got %s", cfg.SMTP.TransferEncoding)
	}
	if len(cfg.Tags) == 0 {
		t.Fatalf("expected default tags to be populated")
	}
	if cfg.Tags["$cl_1"].Color != "#CC0000" {
		t.Fatalf("expected $cl_1 color #CC0000, got %s", cfg.Tags["$cl_1"].Color)
	}
	if cfg.General.PIDFile == "" {
		t.Fatalf("expected default PIDFile to be populated")
	}
	if !cfg.IMAP.Enabled {
		t.Fatalf("expected IMAP.Enabled to default to true")
	}
	if cfg.Gmail.Enabled {
		t.Fatalf("expected Gmail.Enabled to default to false")
	}
	if cfg.Gmail.UseForSend {
		t.Fatalf("expected Gmail.UseForSend to default to false")
	}
	if cfg.Gmail.CredentialsFile != ExpandPath(constants.DefaultGmailCredentialsPath) {
		t.Fatalf("Gmail.CredentialsFile = %q, want %q", cfg.Gmail.CredentialsFile, ExpandPath(constants.DefaultGmailCredentialsPath))
	}
	if cfg.Gmail.SyncLabels == nil || len(cfg.Gmail.SyncLabels) != 0 {
		t.Fatalf("Gmail.SyncLabels = %#v, want empty non-nil slice", cfg.Gmail.SyncLabels)
	}
	if cfg.Gmail.TagLabelPrefix != constants.DefaultGmailTagLabelPrefix {
		t.Fatalf("Gmail.TagLabelPrefix = %q, want %q", cfg.Gmail.TagLabelPrefix, constants.DefaultGmailTagLabelPrefix)
	}
	if cfg.Gmail.PollIntervalSeconds != constants.DefaultGmailPollIntervalSeconds {
		t.Fatalf("Gmail.PollIntervalSeconds = %d, want %d", cfg.Gmail.PollIntervalSeconds, constants.DefaultGmailPollIntervalSeconds)
	}
	if cfg.Gmail.TimeoutSeconds != constants.DefaultGmailTimeoutSeconds {
		t.Fatalf("Gmail.TimeoutSeconds = %v, want %v", cfg.Gmail.TimeoutSeconds, constants.DefaultGmailTimeoutSeconds)
	}
}

func TestLoadConfigFromTOML(t *testing.T) {
	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "config.toml")
	customPID := filepath.Join(tmpDir, "custom.pid")

	content := `
[general]
port = 9090
host = "0.0.0.0"
editor_cmd = "nvim +{line} {file}"
pid_file = "` + customPID + `"

[mcp]
enabled = false
transport = "sse"
sse_port = 8085

[tags."$cl_1"]
tag = "Critical"
color = "#FF0000"
`
	if err := os.WriteFile(confPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := Load(confPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.General.Port != 9090 {
		t.Fatalf("expected port 9090, got %d", cfg.General.Port)
	}
	if cfg.General.PIDFile != customPID {
		t.Fatalf("expected pid_file %s, got %s", customPID, cfg.General.PIDFile)
	}
	if cfg.General.Host != "0.0.0.0" {
		t.Fatalf("expected host 0.0.0.0, got %s", cfg.General.Host)
	}
	if cfg.MCP.Enabled {
		t.Fatalf("expected MCP to be disabled")
	}
	if cfg.MCP.Transport != "sse" || cfg.MCP.SSEPort != 8085 {
		t.Fatalf("expected MCP sse:8085, got %s:%d", cfg.MCP.Transport, cfg.MCP.SSEPort)
	}
	if cfg.Tags["$cl_1"].Tag != "Critical" {
		t.Fatalf("expected $cl_1 tag 'Critical', got %s", cfg.Tags["$cl_1"].Tag)
	}
	// Verify defaults merged for other tags
	if cfg.Tags["$cl_2"].Color != "#3333FF" {
		t.Fatalf("expected $cl_2 color #3333FF, got %s", cfg.Tags["$cl_2"].Color)
	}
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}

	expanded := ExpandPath("~/test/path")
	expected := filepath.Join(home, "test/path")
	if expanded != expected {
		t.Fatalf("expected %s, got %s", expected, expanded)
	}
}

func TestResolveTag(t *testing.T) {
	cfg := NewDefaultConfig()

	// 1. Empty or whitespace
	if res := cfg.ResolveTag(""); res != nil {
		t.Fatalf("expected nil for empty string, got %+v", res)
	}
	if res := cfg.ResolveTag("   "); res != nil {
		t.Fatalf("expected nil for spaces, got %+v", res)
	}

	// 2. Exact match
	res := cfg.ResolveTag("$cl_1")
	if res == nil || res.Key != "$cl_1" || res.Tag != "Red" || res.Color != "#CC0000" {
		t.Fatalf("unexpected result for $cl_1: %+v", res)
	}

	// 3. Case-insensitive
	res = cfg.ResolveTag("$CL_2")
	if res == nil || res.Key != "$cl_2" || res.Tag != "Blue" || res.Color != "#3333FF" {
		t.Fatalf("unexpected result for $CL_2: %+v", res)
	}

	// 4. Multiple flags separated by spaces and commas
	res = cfg.ResolveTag(`\Seen, $label4, something`)
	if res == nil || res.Key != "$label4" || res.Tag != "To Do" || res.Color != "#3333FF" {
		t.Fatalf("unexpected result for multiple flags: %+v", res)
	}

	// 5. No match
	if res := cfg.ResolveTag(`\Seen \Answered`); res != nil {
		t.Fatalf("expected nil for unmapped flags, got %+v", res)
	}
}

func TestPatchworkIsMe(t *testing.T) {
	pw := PatchworkConfig{
		Username:      "dev",
		Email:         "dev@example.com",
		DelegateUsers: []string{"dev", "maintainer2", "reviewer"},
	}

	if !pw.IsMe(map[string]any{"username": "dev"}, "") {
		t.Errorf("expected IsMe=true for username 'dev'")
	}
	if !pw.IsMe(map[string]any{"email": "dev@example.com"}, "") {
		t.Errorf("expected IsMe=true for email 'dev@example.com'")
	}
	// Co-maintainers/reviewers in DelegateUsers must NOT be treated as "me"
	if pw.IsMe(map[string]any{"username": "maintainer2"}, "") {
		t.Errorf("expected IsMe=false for 'maintainer2' even when DelegateUsers contains 'maintainer2'")
	}
	if pw.IsMe(map[string]any{"username": "reviewer"}, "") {
		t.Errorf("expected IsMe=false for 'reviewer' even when DelegateUsers contains 'reviewer'")
	}
	if pw.IsMe(map[string]any{"username": "other-maintainer", "email": "other@example.com"}, "") {
		t.Errorf("expected IsMe=false for 'other-maintainer'")
	}
	if pw.IsMe(nil, "") {
		t.Errorf("expected IsMe=false for nil delegate")
	}
}

func TestDelegateUsersConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Array format with delegate-users (kebab-case)
	confPath1 := filepath.Join(tmpDir, "config1.toml")
	content1 := `
[patchwork]
delegate-users = ["dev", "maintainer2", "reviewer"]
`
	if err := os.WriteFile(confPath1, []byte(content1), 0644); err != nil {
		t.Fatalf("failed to write test config 1: %v", err)
	}
	cfg1, err := Load(confPath1)
	if err != nil {
		t.Fatalf("failed to load config 1: %v", err)
	}
	users1 := cfg1.Patchwork.GetDelegateUsers()
	if len(users1) != 3 || users1[0] != "dev" || users1[1] != "maintainer2" || users1[2] != "reviewer" {
		t.Fatalf("unexpected delegate users for kebab array: %#v", users1)
	}
	if len(cfg1.Patchwork.DelegateUsers) != 3 {
		t.Fatalf("expected DelegateUsers slice to be populated, got %#v", cfg1.Patchwork.DelegateUsers)
	}

	// 2. Comma-separated string with delegate-users
	confPath2 := filepath.Join(tmpDir, "config2.toml")
	content2 := `
[patchwork]
delegate-users = "dev, maintainer2, reviewer"
`
	if err := os.WriteFile(confPath2, []byte(content2), 0644); err != nil {
		t.Fatalf("failed to write test config 2: %v", err)
	}
	cfg2, err := Load(confPath2)
	if err != nil {
		t.Fatalf("failed to load config 2: %v", err)
	}
	users2 := cfg2.Patchwork.GetDelegateUsers()
	if len(users2) != 3 || users2[0] != "dev" || users2[1] != "maintainer2" || users2[2] != "reviewer" {
		t.Fatalf("unexpected delegate users for comma string: %#v", users2)
	}

	// 3. Snake_case delegate_users backward compatibility
	confPath3 := filepath.Join(tmpDir, "config3.toml")
	content3 := `
[patchwork]
delegate_users = ["alice", "bob"]
`
	if err := os.WriteFile(confPath3, []byte(content3), 0644); err != nil {
		t.Fatalf("failed to write test config 3: %v", err)
	}
	cfg3, err := Load(confPath3)
	if err != nil {
		t.Fatalf("failed to load config 3: %v", err)
	}
	users3 := cfg3.Patchwork.GetDelegateUsers()
	if len(users3) != 2 || users3[0] != "alice" || users3[1] != "bob" {
		t.Fatalf("unexpected delegate users for snake_case array: %#v", users3)
	}
}

func TestPatchworkTodoStatesParsing(t *testing.T) {
	// 1. Default config
	cfgDef := NewDefaultConfig()
	defStates := cfgDef.Patchwork.GetTodoStates()
	if len(defStates) != 2 || defStates[0] != "new" || defStates[1] != "under-review" {
		t.Fatalf("GetTodoStates() = %#v, want ['new', 'under-review']", defStates)
	}

	tmpDir := t.TempDir()

	// 2. Array with todo_states
	confPath1 := filepath.Join(tmpDir, "config1.toml")
	content1 := `
[patchwork]
todo_states = ["new", "queued"]
`
	if err := os.WriteFile(confPath1, []byte(content1), 0644); err != nil {
		t.Fatalf("failed to write test config 1: %v", err)
	}
	cfg1, err := Load(confPath1)
	if err != nil {
		t.Fatalf("failed to load config 1: %v", err)
	}
	states1 := cfg1.Patchwork.GetTodoStates()
	if len(states1) != 2 || states1[0] != "new" || states1[1] != "queued" {
		t.Fatalf("GetTodoStates() = %#v, want ['new', 'queued']", states1)
	}

	// 3. Kebab-case todo-states with mixed case and spaces to normalize
	confPath2 := filepath.Join(tmpDir, "config2.toml")
	content2 := `
[patchwork]
todo-states = ["New", "Queued", "Under Review", "new"]
`
	if err := os.WriteFile(confPath2, []byte(content2), 0644); err != nil {
		t.Fatalf("failed to write test config 2: %v", err)
	}
	cfg2, err := Load(confPath2)
	if err != nil {
		t.Fatalf("failed to load config 2: %v", err)
	}
	states2 := cfg2.Patchwork.GetTodoStates()
	if len(states2) != 3 || states2[0] != "new" || states2[1] != "queued" || states2[2] != "under-review" {
		t.Fatalf("GetTodoStates() = %#v, want ['new', 'queued', 'under-review']", states2)
	}

	// 4. Comma-separated string with todo-states
	confPath3 := filepath.Join(tmpDir, "config3.toml")
	content3 := `
[patchwork]
todo-states = "New, queued, under_review"
`
	if err := os.WriteFile(confPath3, []byte(content3), 0644); err != nil {
		t.Fatalf("failed to write test config 3: %v", err)
	}
	cfg3, err := Load(confPath3)
	if err != nil {
		t.Fatalf("failed to load config 3: %v", err)
	}
	states3 := cfg3.Patchwork.GetTodoStates()
	if len(states3) != 3 || states3[0] != "new" || states3[1] != "queued" || states3[2] != "under-review" {
		t.Fatalf("GetTodoStates() = %#v, want ['new', 'queued', 'under-review']", states3)
	}
}

func TestTranslateConfig(t *testing.T) {
	cfgDef := NewDefaultConfig()
	if cfgDef.Translate.Enabled {
		t.Errorf("cfgDef.Translate.Enabled = true, want false by default")
	}
	if cfgDef.Translate.URL != "http://127.0.0.1:8787" {
		t.Errorf("Translate.URL = %q, want http://127.0.0.1:8787", cfgDef.Translate.URL)
	}
	if cfgDef.Translate.TargetLang != "ja" {
		t.Errorf("Translate.TargetLang = %q, want ja", cfgDef.Translate.TargetLang)
	}

	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "config.toml")
	if err := SetTOMLValue(confPath, "translate.target_lang", "de"); err != nil {
		t.Fatalf("SetTOMLValue failed: %v", err)
	}
	cfg, err := Load(confPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Translate.Enabled {
		t.Errorf("cfg.Translate.Enabled = true when only target_lang set, want false")
	}
	if cfg.Translate.TargetLang != "de" {
		t.Errorf("Translate.TargetLang = %q, want de", cfg.Translate.TargetLang)
	}
	val, err := GetConfigValue(cfg, "translate.target_lang")
	if err != nil || val != "de" {
		t.Errorf("GetConfigValue(translate.target_lang) = %q, %v; want de", val, err)
	}

	if err := SetTOMLValue(confPath, "translate.enabled", "true"); err != nil {
		t.Fatalf("SetTOMLValue(translate.enabled) failed: %v", err)
	}
	cfgEnabled, err := Load(confPath)
	if err != nil {
		t.Fatalf("Load after enabling failed: %v", err)
	}
	if !cfgEnabled.Translate.Enabled {
		t.Errorf("cfgEnabled.Translate.Enabled = false, want true")
	}
}

func TestLoadGmailConfigAndExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}

	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "config.toml")
	content := `
[imap]
enabled = false

[gmail]
enabled = true
use_for_send = true
email = "dev@kernel.org"
credentials_file = "~/secrets/gmail_creds.json"
sync_labels = ["Gmail-INBOX=INBOX", "lkml/trace"]
tag_label_prefix = "custom/"
poll_interval_seconds = 120
timeout_seconds = 45.5
`
	if err := os.WriteFile(confPath, []byte(content), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	cfg, err := Load(confPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if cfg.IMAP.Enabled {
		t.Errorf("IMAP.Enabled = true, want false")
	}
	if !cfg.Gmail.Enabled || !cfg.Gmail.UseForSend {
		t.Errorf("Gmail.Enabled=%v UseForSend=%v, want both true", cfg.Gmail.Enabled, cfg.Gmail.UseForSend)
	}
	if cfg.Gmail.Email != "dev@kernel.org" {
		t.Errorf("Gmail.Email = %q, want dev@kernel.org", cfg.Gmail.Email)
	}
	wantCreds := filepath.Join(home, "secrets", "gmail_creds.json")
	if cfg.Gmail.CredentialsFile != wantCreds {
		t.Errorf("Gmail.CredentialsFile = %q, want %q", cfg.Gmail.CredentialsFile, wantCreds)
	}
	if cfg.Gmail.TagLabelPrefix != "custom/" || cfg.Gmail.PollIntervalSeconds != 120 || cfg.Gmail.TimeoutSeconds != 45.5 {
		t.Errorf("unexpected Gmail settings: %+v", cfg.Gmail)
	}
}

func TestParseGmailSyncLabels(t *testing.T) {
	mappings, err := ParseGmailSyncLabels([]string{
		"lkml/trace",
		" Gmail-INBOX = INBOX ",
		"MyLabel=Parent=Sub",
	})
	if err != nil {
		t.Fatalf("ParseGmailSyncLabels failed: %v", err)
	}
	if len(mappings) != 3 {
		t.Fatalf("len(mappings) = %d, want 3", len(mappings))
	}
	want := []GmailLabelMapping{
		{LocalFolder: "lkml/trace", GmailLabel: "lkml/trace"},
		{LocalFolder: "Gmail-INBOX", GmailLabel: "INBOX"},
		{LocalFolder: "MyLabel", GmailLabel: "Parent=Sub"},
	}
	for i := range want {
		if mappings[i] != want[i] {
			t.Errorf("mappings[%d] = %+v, want %+v", i, mappings[i], want[i])
		}
	}

	invalidEntries := [][]string{
		{""},
		{"   "},
		{"=INBOX"},
		{"Gmail-INBOX="},
		{"../escape"},
		{"a/../b"},
		{"Gmail-INBOX=../INBOX"},
		{"./local"},
		{"/leading"},
		{"trailing/"},
		{"empty//segment"},
		{`back\slash`},
		{"ctrl\x00char"},
		{"newline\nchar"},
	}
	for _, entries := range invalidEntries {
		if _, err := ParseGmailSyncLabels(entries); err == nil {
			t.Errorf("ParseGmailSyncLabels(%q) succeeded, want error", entries)
		}
	}
}

func TestGmailResolveClientCredentials(t *testing.T) {
	var nilCfg *GmailConfig
	if _, _, err := nilCfg.ResolveClientCredentials(); err == nil {
		t.Fatal("expected error for nil GmailConfig")
	}

	// 1. Inline ClientID + ClientSecret
	gInline := &GmailConfig{
		ClientID:     "  inline-client-id  ",
		ClientSecret: "  inline-client-secret  ",
	}
	id, sec, err := gInline.ResolveClientCredentials()
	if err != nil || id != "inline-client-id" || sec != "inline-client-secret" {
		t.Fatalf("inline credentials = (%q, %q, %v), want (inline-client-id, inline-client-secret, nil)", id, sec, err)
	}

	// 2. Inline ClientID + ClientSecretCmd
	gCmd := &GmailConfig{
		ClientID:        "cmd-client-id",
		ClientSecretCmd: "printf 'cmd-secret\\n'",
	}
	id, sec, err = gCmd.ResolveClientCredentials()
	if err != nil || id != "cmd-client-id" || sec != "cmd-secret" {
		t.Fatalf("cmd credentials = (%q, %q, %v), want (cmd-client-id, cmd-secret, nil)", id, sec, err)
	}

	gCmdFail := &GmailConfig{
		ClientID:        "cmd-client-id",
		ClientSecretCmd: "exit 1",
	}
	if _, _, err := gCmdFail.ResolveClientCredentials(); err == nil {
		t.Fatal("expected error when ClientSecretCmd fails")
	}

	tmpDir := t.TempDir()

	// 3. CredentialsFile with "installed"
	installedPath := filepath.Join(tmpDir, "installed.json")
	if err := os.WriteFile(installedPath, []byte(`{"installed":{"client_id":"inst-id","client_secret":"inst-sec"}}`), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	gInstalled := &GmailConfig{CredentialsFile: installedPath}
	id, sec, err = gInstalled.ResolveClientCredentials()
	if err != nil || id != "inst-id" || sec != "inst-sec" {
		t.Fatalf("installed credentials = (%q, %q, %v), want (inst-id, inst-sec, nil)", id, sec, err)
	}

	// 4. CredentialsFile with "web" fallback
	webPath := filepath.Join(tmpDir, "web.json")
	if err := os.WriteFile(webPath, []byte(`{"web":{"client_id":"web-id","client_secret":"web-sec"}}`), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	gWeb := &GmailConfig{CredentialsFile: webPath}
	id, sec, err = gWeb.ResolveClientCredentials()
	if err != nil || id != "web-id" || sec != "web-sec" {
		t.Fatalf("web credentials = (%q, %q, %v), want (web-id, web-sec, nil)", id, sec, err)
	}

	// 5. Reject symlink
	symlinkPath := filepath.Join(tmpDir, "link.json")
	if err := os.Symlink(installedPath, symlinkPath); err != nil {
		t.Fatalf("Symlink failed: %v", err)
	}
	if _, _, err := (&GmailConfig{CredentialsFile: symlinkPath}).ResolveClientCredentials(); err == nil {
		t.Fatal("expected error for symlink credentials file")
	}

	// 6. Reject directory (non-regular file)
	if _, _, err := (&GmailConfig{CredentialsFile: tmpDir}).ResolveClientCredentials(); err == nil {
		t.Fatal("expected error for directory credentials file")
	}

	// 7. Reject oversized (> 1 MiB) file
	bigPath := filepath.Join(tmpDir, "big.json")
	bigData := make([]byte, maxGmailCredentialsFileBytes+10)
	for i := range bigData {
		bigData[i] = ' '
	}
	if err := os.WriteFile(bigPath, bigData, 0600); err != nil {
		t.Fatalf("WriteFile big failed: %v", err)
	}
	if _, _, err := (&GmailConfig{CredentialsFile: bigPath}).ResolveClientCredentials(); err == nil {
		t.Fatal("expected error for oversized credentials file")
	}

	// 8. Missing client_id and malformed JSON
	badJSONPath := filepath.Join(tmpDir, "bad.json")
	if err := os.WriteFile(badJSONPath, []byte(`{"installed":{}}`), 0600); err != nil {
		t.Fatalf("WriteFile bad failed: %v", err)
	}
	if _, _, err := (&GmailConfig{CredentialsFile: badJSONPath}).ResolveClientCredentials(); err == nil {
		t.Fatal("expected error for missing client_id in credentials file")
	}

	if _, _, err := (&GmailConfig{}).ResolveClientCredentials(); err == nil {
		t.Fatal("expected error when both client_id and credentials_file are empty")
	}
}

func TestValidateMailSyncConfig(t *testing.T) {
	// Default config is valid
	if err := NewDefaultConfig().ValidateMailSyncConfig(); err != nil {
		t.Fatalf("default config failed ValidateMailSyncConfig: %v", err)
	}

	// Valid non-overlapping IMAP + aliased Gmail
	cfgValid := NewDefaultConfig()
	cfgValid.IMAP.Enabled = true
	cfgValid.IMAP.SyncFolders = []string{"INBOX", "linux/lkml"}
	cfgValid.Gmail.Enabled = true
	cfgValid.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX", "Gmail-Sent=SENT", "lkml/trace"}
	if err := cfgValid.ValidateMailSyncConfig(); err != nil {
		t.Fatalf("valid multi-provider config failed: %v", err)
	}

	// Reserved system and virtual folders rejected for both IMAP and Gmail
	reserved := []string{
		constants.FolderB4Imports,
		"B4-IMPORTS",
		constants.FolderDrafts,
		constants.FolderTODO,
		constants.FolderOutbox,
		constants.FolderSent,
		constants.FolderAIReviews,
		constants.FolderTrash,
		constants.FolderRepliesToMe,
		"replies-to-me",
		"replies_to_me",
	}
	for _, r := range reserved {
		cIMAP := NewDefaultConfig()
		cIMAP.IMAP.SyncFolders = []string{r}
		if err := cIMAP.ValidateMailSyncConfig(); err == nil {
			t.Errorf("IMAP sync folder %q should be rejected as reserved", r)
		}

		cGmail := NewDefaultConfig()
		cGmail.IMAP.Enabled = false
		cGmail.Gmail.Enabled = true
		cGmail.Gmail.SyncLabels = []string{r}
		if err := cGmail.ValidateMailSyncConfig(); err == nil {
			t.Errorf("Gmail local folder %q should be rejected as reserved", r)
		}
	}

	// IMAP path traversal and control chars
	for _, badIMAP := range []string{"../INBOX", "a/../b", "bad\x00name", `bad\name`, "/leading", "trailing/"} {
		c := NewDefaultConfig()
		c.IMAP.SyncFolders = []string{badIMAP}
		if err := c.ValidateMailSyncConfig(); err == nil {
			t.Errorf("IMAP sync folder %q should be rejected", badIMAP)
		}
	}

	// Duplicate IMAP folder (case-insensitive)
	cDupIMAP := NewDefaultConfig()
	cDupIMAP.IMAP.SyncFolders = []string{"INBOX", "inbox"}
	if err := cDupIMAP.ValidateMailSyncConfig(); err == nil {
		t.Error("duplicate case-insensitive IMAP sync folders should be rejected")
	}

	// Duplicate Gmail local folder and duplicate Gmail remote label (case-insensitive)
	cDupLocal := NewDefaultConfig()
	cDupLocal.IMAP.Enabled = false
	cDupLocal.Gmail.Enabled = true
	cDupLocal.Gmail.SyncLabels = []string{"Work=Label1", "work=Label2"}
	if err := cDupLocal.ValidateMailSyncConfig(); err == nil {
		t.Error("duplicate Gmail local folder should be rejected")
	}

	cDupRemote := NewDefaultConfig()
	cDupRemote.IMAP.Enabled = false
	cDupRemote.Gmail.Enabled = true
	cDupRemote.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX", "Other-INBOX=inbox"}
	if err := cDupRemote.ValidateMailSyncConfig(); err == nil {
		t.Error("duplicate Gmail target label should be rejected")
	}

	// Tag label prefix collision (case-insensitive)
	cTagPrefix := NewDefaultConfig()
	cTagPrefix.IMAP.Enabled = false
	cTagPrefix.Gmail.Enabled = true
	cTagPrefix.Gmail.TagLabelPrefix = "undine/"
	cTagPrefix.Gmail.SyncLabels = []string{"MyTag=UNDINE/Red"}
	if err := cTagPrefix.ValidateMailSyncConfig(); err == nil {
		t.Error("Gmail label colliding with tag_label_prefix should be rejected")
	}

	// Cross-provider overlap rejected with actionable alias message
	cOverlap := NewDefaultConfig()
	cOverlap.IMAP.Enabled = true
	cOverlap.IMAP.SyncFolders = []string{"INBOX"}
	cOverlap.Gmail.Enabled = true
	cOverlap.Gmail.SyncLabels = []string{"inbox"}
	err := cOverlap.ValidateMailSyncConfig()
	if err == nil {
		t.Fatal("expected error on IMAP/Gmail overlap")
	}
	if !strings.Contains(err.Error(), "Gmail-") {
		t.Errorf("expected actionable alias suggestion in overlap error, got: %v", err)
	}

	// Overlap allowed when one provider is disabled
	cOverlap.IMAP.Enabled = false
	if err := cOverlap.ValidateMailSyncConfig(); err != nil {
		t.Errorf("expected overlap to be allowed when IMAP is disabled, got: %v", err)
	}
}

func TestUserIdentityWithGmail(t *testing.T) {
	// 1. Gmail enabled adds alias alongside primary email (ignoring default dev@example.com)
	cfg := NewDefaultConfig()
	cfg.SMTP.FromEmail = "dev@kernel.org"
	cfg.IMAP.Username = "dev@example.com"
	cfg.Patchwork.Email = "dev@example.com"
	cfg.Gmail.Enabled = true
	cfg.Gmail.Email = "maintainer@kernel.org"

	id := cfg.UserIdentity()
	if id.PrimaryEmail != "dev@kernel.org" {
		t.Fatalf("PrimaryEmail = %q, want dev@kernel.org", id.PrimaryEmail)
	}
	if len(id.Aliases) != 2 || id.Aliases[0] != "dev@kernel.org" || id.Aliases[1] != "maintainer@kernel.org" {
		t.Fatalf("Aliases = %#v, want [dev@kernel.org maintainer@kernel.org]", id.Aliases)
	}

	// 2. Disabled Gmail does not expose Gmail.Email
	cfg.Gmail.Enabled = false
	idDisabled := cfg.UserIdentity()
	if len(idDisabled.Aliases) != 1 || idDisabled.Aliases[0] != "dev@kernel.org" {
		t.Fatalf("Aliases with disabled Gmail = %#v, want [dev@kernel.org]", idDisabled.Aliases)
	}

	// 3. Fallback PrimaryEmail when SMTP/Patchwork/IMAP have no email
	cfgFallback := NewDefaultConfig()
	cfgFallback.SMTP.FromEmail = ""
	cfgFallback.Patchwork.Email = ""
	cfgFallback.IMAP.Username = ""
	cfgFallback.Gmail.Enabled = true
	cfgFallback.Gmail.Email = "gmail-user@example.com"
	idFallback := cfgFallback.UserIdentity()
	if idFallback.PrimaryEmail != "gmail-user@example.com" {
		t.Fatalf("fallback PrimaryEmail = %q, want gmail-user@example.com", idFallback.PrimaryEmail)
	}
}

func TestEffectiveSenderEmail(t *testing.T) {
	var nilCfg *Config
	if got := nilCfg.EffectiveSenderEmail(); got != "" {
		t.Fatalf("(*Config)(nil).EffectiveSenderEmail() = %q, want empty", got)
	}

	cfg := NewDefaultConfig()
	cfg.SMTP.FromEmail = " smtp@kernel.org "
	cfg.Gmail.Enabled = true
	cfg.Gmail.UseForSend = true
	cfg.Gmail.Email = "gmail@kernel.org"
	if got := cfg.EffectiveSenderEmail(); got != "smtp@kernel.org" {
		t.Errorf("EffectiveSenderEmail(SMTP set) = %q, want smtp@kernel.org", got)
	}

	// Dual mode with use_for_send=false must not leak Gmail.Email when SMTP.FromEmail is blank.
	cfg.SMTP.FromEmail = ""
	cfg.Gmail.UseForSend = false
	if got := cfg.EffectiveSenderEmail(); got != "" {
		t.Errorf("EffectiveSenderEmail(use_for_send=false) = %q, want empty", got)
	}

	// Disabled Gmail with use_for_send=true must not leak Gmail.Email.
	cfg.Gmail.Enabled = false
	cfg.Gmail.UseForSend = true
	if got := cfg.EffectiveSenderEmail(); got != "" {
		t.Errorf("EffectiveSenderEmail(enabled=false) = %q, want empty", got)
	}

	// Gmail enabled + use_for_send=true falls back to Gmail.Email when SMTP.FromEmail is empty.
	cfg.Gmail.Enabled = true
	cfg.Gmail.Email = " gmail@kernel.org "
	if got := cfg.EffectiveSenderEmail(); got != "gmail@kernel.org" {
		t.Errorf("EffectiveSenderEmail(gmail send, empty smtp) = %q, want gmail@kernel.org", got)
	}

	// NewDefaultConfig() placeholder SMTP.FromEmail ("dev@example.com") must also yield to Gmail.Email.
	defCfg := NewDefaultConfig()
	defCfg.Gmail.Enabled = true
	defCfg.Gmail.UseForSend = true
	defCfg.Gmail.Email = "gmail-default@kernel.org"
	if got := defCfg.EffectiveSenderEmail(); got != "gmail-default@kernel.org" {
		t.Errorf("EffectiveSenderEmail(default smtp placeholder) = %q, want gmail-default@kernel.org", got)
	}
	defCfg.SMTP.FromEmail = "DEV@EXAMPLE.COM"
	if got := defCfg.EffectiveSenderEmail(); got != "gmail-default@kernel.org" {
		t.Errorf("EffectiveSenderEmail(case-insensitive default placeholder) = %q, want gmail-default@kernel.org", got)
	}
	defCfg.Gmail.UseForSend = false
	if got := defCfg.EffectiveSenderEmail(); got != "DEV@EXAMPLE.COM" {
		t.Errorf("EffectiveSenderEmail(use_for_send=false) = %q, want DEV@EXAMPLE.COM", got)
	}
}

func TestHasClientCredentialsConfiguredNoSubprocess(t *testing.T) {
	var nilCfg *GmailConfig
	if nilCfg.HasClientCredentialsConfigured() {
		t.Fatal("nil GmailConfig.HasClientCredentialsConfigured() = true, want false")
	}

	tmpDir := t.TempDir()
	marker := filepath.Join(tmpDir, "executed.marker")

	// ClientSecretCmd must NOT be executed by HasClientCredentialsConfigured.
	gCmd := &GmailConfig{
		ClientID:        "cid-test",
		ClientSecretCmd: "touch " + marker,
	}
	if !gCmd.HasClientCredentialsConfigured() {
		t.Fatal("HasClientCredentialsConfigured(ClientID + ClientSecretCmd) = false, want true")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("HasClientCredentialsConfigured executed ClientSecretCmd! marker exists: %v", err)
	}

	// ClientID alone without ClientSecret or ClientSecretCmd -> false.
	if (&GmailConfig{ClientID: "cid-only"}).HasClientCredentialsConfigured() {
		t.Fatal("HasClientCredentialsConfigured(ClientID only) = true, want false")
	}

	// Inline ClientID + ClientSecret -> true.
	if !(&GmailConfig{ClientID: "cid", ClientSecret: "csec"}).HasClientCredentialsConfigured() {
		t.Fatal("HasClientCredentialsConfigured(ClientID + ClientSecret) = false, want true")
	}

	// Regular credentials file -> true; symlink or directory -> false.
	credFile := filepath.Join(tmpDir, "creds.json")
	if err := os.WriteFile(credFile, []byte(`{"installed":{"client_id":"id"}}`), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if !(&GmailConfig{CredentialsFile: credFile}).HasClientCredentialsConfigured() {
		t.Fatal("HasClientCredentialsConfigured(regular file) = false, want true")
	}
	linkFile := filepath.Join(tmpDir, "creds_link.json")
	if err := os.Symlink(credFile, linkFile); err != nil {
		t.Fatalf("Symlink failed: %v", err)
	}
	if (&GmailConfig{CredentialsFile: linkFile}).HasClientCredentialsConfigured() {
		t.Fatal("HasClientCredentialsConfigured(symlink) = true, want false")
	}
	if (&GmailConfig{CredentialsFile: tmpDir}).HasClientCredentialsConfigured() {
		t.Fatal("HasClientCredentialsConfigured(dir) = true, want false")
	}
}

func TestGmailMCPTokenSeparationAndCredentials(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	customToken := filepath.Join(tmpDir, "tokens", "agent_gmail_token.json")
	mcpCreds := filepath.Join(tmpDir, "mcp_creds.json")
	if err := os.WriteFile(mcpCreds, []byte(`{"installed":{"client_id":"mcp-cid","client_secret":"mcp-csec"}}`), 0600); err != nil {
		t.Fatalf("WriteFile(mcpCreds) failed: %v", err)
	}

	// Default MCP token path must be distinct from human gmail_oauth_token.json.
	gDefault := &GmailConfig{ClientID: "human-cid", ClientSecret: "human-csec"}
	gotDefaultToken := gDefault.ResolveMCPTokenPath(dataDir)
	wantDefaultToken := filepath.Join(dataDir, constants.GmailMCPOAuthTokenFileName)
	if gotDefaultToken != wantDefaultToken {
		t.Errorf("ResolveMCPTokenPath(default) = %q, want %q", gotDefaultToken, wantDefaultToken)
	}

	// ResolveMCPClientCredentials must NOT fall back to human ClientID/ClientSecret.
	if _, _, err := gDefault.ResolveMCPClientCredentials(); err == nil {
		t.Fatalf("ResolveMCPClientCredentials() unexpectedly succeeded using human credentials")
	}

	// Custom MCP token path and credentials file resolve cleanly.
	gMCP := &GmailConfig{
		MCPTokenFile:       customToken,
		MCPCredentialsFile: mcpCreds,
	}
	if got := gMCP.ResolveMCPTokenPath(dataDir); got != customToken {
		t.Errorf("ResolveMCPTokenPath(custom) = %q, want %q", got, customToken)
	}
	if !gMCP.HasMCPClientCredentialsConfigured() {
		t.Errorf("HasMCPClientCredentialsConfigured() = false, want true")
	}
	cid, csec, err := gMCP.ResolveMCPClientCredentials()
	if err != nil {
		t.Fatalf("ResolveMCPClientCredentials() error = %v", err)
	}
	if cid != "mcp-cid" || csec != "mcp-csec" {
		t.Errorf("ResolveMCPClientCredentials() = (%q, %q), want (%q, %q)", cid, csec, "mcp-cid", "mcp-csec")
	}

	// ValidateMailSyncConfig must reject mcp_token_file colliding with human gmail_oauth_token.json.
	cfgCollide := NewDefaultConfig()
	cfgCollide.General.DataDir = dataDir
	cfgCollide.Gmail.Enabled = true
	cfgCollide.Gmail.MCPTokenFile = filepath.Join(dataDir, constants.GmailOAuthTokenFileName)
	if err := cfgCollide.ValidateMailSyncConfig(); err == nil {
		t.Fatalf("ValidateMailSyncConfig() accepted mcp_token_file identical to primary gmail_oauth_token.json")
	}

	// Distinct mcp_token_file passes validation.
	cfgCollide.Gmail.MCPTokenFile = customToken
	if err := cfgCollide.ValidateMailSyncConfig(); err != nil {
		t.Fatalf("ValidateMailSyncConfig(distinct mcp_token_file) error = %v", err)
	}

	// FormatActiveConfig must redact mcp_client_secret.
	redactedConfPath := filepath.Join(tmpDir, "redacted.toml")
	if err := os.WriteFile(redactedConfPath, []byte("[gmail]\nmcp_client_secret = \"super-secret-agent-value\"\n"), 0600); err != nil {
		t.Fatalf("WriteFile(redacted.toml) failed: %v", err)
	}
	formatted, err := FormatActiveConfig(redactedConfPath)
	if err != nil {
		t.Fatalf("FormatActiveConfig() error = %v", err)
	}
	if strings.Contains(formatted, "super-secret-agent-value") {
		t.Errorf("FormatActiveConfig leaked gmail.mcp_client_secret")
	}
	if !strings.Contains(formatted, `mcp_client_secret = "[REDACTED]"`) {
		t.Errorf("FormatActiveConfig missing redacted mcp_client_secret entry:\n%s", formatted)
	}
}
