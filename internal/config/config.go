// Package config handles loading, parsing, and validating TOML configuration for UndineD.
package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"undined-go/internal/constants"
)

// TagDefinition specifies display label and color for an email tag.
type TagDefinition struct {
	Tag   string `toml:"tag" json:"tag"`
	Color string `toml:"color" json:"color"`
}

// ResolvedTag contains key, tag name, and color for a matched email flag.
type ResolvedTag struct {
	Key   string `json:"key"`
	Tag   string `json:"tag"`
	Color string `json:"color"`
}

// UserIdentity holds sanitized sender identity information for self-authorship checks.
type UserIdentity struct {
	DisplayName  string   `json:"display_name"`
	PrimaryEmail string   `json:"primary_email"`
	Aliases      []string `json:"aliases"`
}

// UserIdentity returns the configured display name, primary email, and deduplicated
// email aliases without exposing any secrets, tokens, or passwords.
func (c *Config) UserIdentity() UserIdentity {
	id := UserIdentity{
		Aliases: make([]string, 0),
	}
	if c == nil {
		return id
	}

	id.DisplayName = strings.TrimSpace(c.SMTP.FromName)
	id.PrimaryEmail = strings.TrimSpace(c.SMTP.FromEmail)
	if id.PrimaryEmail == "" {
		id.PrimaryEmail = strings.TrimSpace(c.Patchwork.Email)
	}
	if id.PrimaryEmail == "" && strings.Contains(c.IMAP.Username, "@") {
		id.PrimaryEmail = strings.TrimSpace(c.IMAP.Username)
	}

	seen := make(map[string]struct{})
	addAlias := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" || !strings.Contains(addr, "@") {
			return
		}
		lower := strings.ToLower(addr)
		if _, exists := seen[lower]; exists {
			return
		}
		seen[lower] = struct{}{}
		id.Aliases = append(id.Aliases, addr)
	}

	addAlias(id.PrimaryEmail)
	for _, alias := range c.SMTP.Aliases {
		addAlias(alias)
	}

	isDefaultPrimary := strings.EqualFold(id.PrimaryEmail, constants.DefaultFromEmail)
	if pwEmail := strings.TrimSpace(c.Patchwork.Email); pwEmail != "" {
		if isDefaultPrimary || !strings.EqualFold(pwEmail, constants.DefaultFromEmail) {
			addAlias(pwEmail)
		}
	}
	if imapUser := strings.TrimSpace(c.IMAP.Username); strings.Contains(imapUser, "@") {
		if isDefaultPrimary || !strings.EqualFold(imapUser, constants.DefaultFromEmail) {
			addAlias(imapUser)
		}
	}

	return id
}

// GeneralConfig holds server, storage, and editor settings.
type GeneralConfig struct {
	Host                   string `toml:"host" json:"host"`
	Port                   int    `toml:"port" json:"port"`
	Debug                  bool   `toml:"debug" json:"debug"`
	DataDir                string `toml:"data_dir" json:"data_dir"`
	MaildirPath            string `toml:"maildir_path" json:"maildir_path"`
	DBPath                 string `toml:"db_path" json:"db_path"`
	EditorCmd              string `toml:"editor_cmd" json:"editor_cmd"`
	TerminalCmd            string `toml:"terminal_cmd" json:"terminal_cmd"`
	ReplyUseExternalEditor bool   `toml:"reply_use_external_editor" json:"reply_use_external_editor"`
	KernelGitDir           string `toml:"kernel_git_dir" json:"kernel_git_dir"`
	ComposerWindowMode     string `toml:"composer_window_mode" json:"composer_window_mode"`
	AllowExternalFonts     bool     `toml:"allow_external_fonts" json:"allow_external_fonts"`
	AllowedHosts           []string `toml:"allowed_hosts" json:"allowed_hosts"`
	AllowedOrigins         []string `toml:"allowed_origins" json:"allowed_origins"`
	BrowserCmd             string   `toml:"browser_cmd" json:"browser_cmd"`
	LogFile                string `toml:"log_file" json:"log_file"`
	LogLevel               string `toml:"log_level" json:"log_level"`
	PIDFile                string `toml:"pid_file" json:"pid_file"`
}

// EffectiveEditorCmd returns EditorCmd, falling back to TerminalCmd or DefaultTerminalCmd.
func (g *GeneralConfig) EffectiveEditorCmd() string {
	if strings.TrimSpace(g.EditorCmd) != "" {
		return g.EditorCmd
	}
	if strings.TrimSpace(g.TerminalCmd) != "" {
		return g.TerminalCmd
	}
	return constants.DefaultTerminalCmd
}

// GetExternalEditorCmd returns the external editor command, preferring editor_cmd if set, otherwise terminal_cmd.
func (g *GeneralConfig) GetExternalEditorCmd() string {
	if strings.TrimSpace(g.EditorCmd) != "" {
		return strings.TrimSpace(g.EditorCmd)
	}
	return strings.TrimSpace(g.TerminalCmd)
}

// IMAPConfig holds settings for selective IMAP sync.
type IMAPConfig struct {
	Host                string   `toml:"host" json:"host"`
	Port                int      `toml:"port" json:"port"`
	UseSSL              bool     `toml:"use_ssl" json:"use_ssl"`
	VerifyCert          bool     `toml:"verify_cert" json:"verify_cert"`
	CACertPath          string   `toml:"ca_cert_path" json:"ca_cert_path"`
	Username            string   `toml:"username" json:"username"`
	PasswordCmd         string   `toml:"password_cmd" json:"password_cmd"`
	Password            string   `toml:"password" json:"password"`
	SyncFolders         []string `toml:"sync_folders" json:"sync_folders"`
	PollIntervalSeconds int      `toml:"poll_interval_seconds" json:"poll_interval_seconds"`
}

// GetPassword returns Password, or executes PasswordCmd if Password is empty.
func (i *IMAPConfig) GetPassword() string {
	if i.Password != "" {
		return i.Password
	}
	if i.PasswordCmd != "" {
		out, err := ExecuteSecretCommand(i.PasswordCmd)
		if err == nil {
			return out
		}
	}
	return ""
}

// SMTPConfig holds settings for strict plain-text SMTP transport.
type SMTPConfig struct {
	Host             string   `toml:"host" json:"host"`
	Port             int      `toml:"port" json:"port"`
	UseSSL           bool     `toml:"use_ssl" json:"use_ssl"`
	UseSTARTTLS      bool     `toml:"use_starttls" json:"use_starttls"`
	UseSMTPUTF8      bool     `toml:"use_smtputf8" json:"use_smtputf8"`
	VerifyCert       bool     `toml:"verify_cert" json:"verify_cert"`
	CACertPath       string   `toml:"ca_cert_path" json:"ca_cert_path"`
	Username         string   `toml:"username" json:"username"`
	PasswordCmd      string   `toml:"password_cmd" json:"password_cmd"`
	Password         string   `toml:"password" json:"password"`
	FromName         string   `toml:"from_name" json:"from_name"`
	FromEmail        string   `toml:"from_email" json:"from_email"`
	Aliases          []string `toml:"aliases,omitempty" json:"aliases,omitempty"`
	SignatureFile    string   `toml:"signature_file" json:"signature_file"`
	ContentType      string   `toml:"content_type" json:"content_type"`
	TransferEncoding string   `toml:"transfer_encoding" json:"transfer_encoding"`
}

// GetPassword returns Password, or executes PasswordCmd if Password is empty.
func (s *SMTPConfig) GetPassword() string {
	if s.Password != "" {
		return s.Password
	}
	if s.PasswordCmd != "" {
		out, err := ExecuteSecretCommand(s.PasswordCmd)
		if err == nil {
			return out
		}
	}
	return ""
}

// GetSignature reads the signature from SignatureFile if available.
func (s *SMTPConfig) GetSignature() string {
	path := ExpandPath(s.SignatureFile)
	if path == "" {
		return ""
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(content), "\r\n")
}

// EffectiveSignature returns the signature from SignatureFile if available.
func (s *SMTPConfig) EffectiveSignature() string {
	return s.GetSignature()
}

// LKMLConfig holds b4 and lore settings.
type LKMLConfig struct {
	B4Cmd                     string `toml:"b4_cmd" json:"b4_cmd"`
	LoreURL                   string `toml:"lore_url" json:"lore_url"`
	AutoHydrateMissingParents bool   `toml:"auto_hydrate_missing_parents" json:"auto_hydrate_missing_parents"`
}

// MCPConfig holds Model Context Protocol server settings.
type MCPConfig struct {
	Enabled   bool   `toml:"enabled" json:"enabled"`
	Transport string `toml:"transport" json:"transport"`
	SSEPort   int    `toml:"sse_port" json:"sse_port"`
}

// ReviewConfig holds AI review runner settings.
type ReviewConfig struct {
	Command       string `toml:"command" json:"command"`
	WrapperScript string `toml:"wrapper_script" json:"wrapper_script"`
	PromptFile    string `toml:"prompt_file" json:"prompt_file"`
	Prompt        string `toml:"prompt" json:"prompt"`
}

// EffectivePrompt returns PromptFile content if exists, or Prompt, or DefaultReviewPrompt.
func (r *ReviewConfig) EffectivePrompt() string {
	if r.PromptFile != "" {
		p := ExpandPath(r.PromptFile)
		if content, err := os.ReadFile(p); err == nil && len(content) > 0 {
			return strings.TrimSpace(string(content))
		}
	}
	if strings.TrimSpace(r.Prompt) != "" {
		return r.Prompt
	}
	return constants.DefaultReviewPrompt
}

// PatchworkConfig holds patchwork.kernel.org integration settings.
type PatchworkConfig struct {
	Enabled            bool     `toml:"enabled" json:"enabled"`
	URL                string   `toml:"url" json:"url"`
	APIVersion         string   `toml:"api_version" json:"api_version"`
	Username           string   `toml:"username" json:"username"`
	Email              string   `toml:"email" json:"email"`
	TokenCmd           string   `toml:"token_cmd" json:"token_cmd"`
	Token              string   `toml:"token" json:"token"`
	PreferredArchives  []string `toml:"preferred_archives" json:"preferred_archives"`
	DefaultProject     string   `toml:"default_project" json:"default_project"`
	TodoStates         []string `toml:"todo_states,omitempty" json:"todo_states,omitempty"`
	TodoStatesKebab    any      `toml:"todo-states,omitempty" json:"-"`
	DelegateUsers      []string `toml:"delegate_users" json:"delegate_users"`
	DelegateUsersKebab any      `toml:"delegate-users,omitempty" json:"-"`
	TimeoutSeconds     float64  `toml:"timeout_seconds" json:"timeout_seconds"`
}

// GetToken returns Token, or executes TokenCmd if Token is empty.
func (p *PatchworkConfig) GetToken() string {
	if p.Token != "" {
		return p.Token
	}
	if p.TokenCmd != "" {
		out, err := ExecuteSecretCommand(p.TokenCmd)
		if err == nil {
			return out
		}
	}
	return ""
}

// GetMyUsername returns configured username or user from email.
func (p *PatchworkConfig) GetMyUsername(fallbackEmail string) string {
	if p.Username != "" {
		return p.Username
	}
	e := p.GetMyEmail(fallbackEmail)
	if idx := strings.Index(e, "@"); idx > 0 {
		return e[:idx]
	}
	return e
}

// GetMyEmail returns configured email or fallbackEmail.
func (p *PatchworkConfig) GetMyEmail(fallbackEmail string) string {
	if p.Email != "" {
		return p.Email
	}
	return fallbackEmail
}

// IsMe checks if a delegate username or email corresponds to the current user.
func (p *PatchworkConfig) IsMe(delegate any, fallbackEmail string) bool {
	if delegate == nil {
		return false
	}

	myIdentities := make(map[string]bool)
	if u := strings.ToLower(strings.TrimSpace(p.GetMyUsername(fallbackEmail))); u != "" {
		myIdentities[u] = true
	}
	if e := strings.ToLower(strings.TrimSpace(p.GetMyEmail(fallbackEmail))); e != "" {
		myIdentities[e] = true
	}

	var candidates []string
	switch v := delegate.(type) {
	case string:
		candidates = append(candidates, strings.ToLower(strings.TrimSpace(v)))
	case map[string]any:
		if u, ok := v["username"].(string); ok {
			candidates = append(candidates, strings.ToLower(strings.TrimSpace(u)))
		}
		if em, ok := v["email"].(string); ok {
			candidates = append(candidates, strings.ToLower(strings.TrimSpace(em)))
		}
	}

	for _, c := range candidates {
		if c != "" && myIdentities[c] {
			return true
		}
	}
	return false
}

// GetPreferredArchives returns preferred archive list or default project.
func (p *PatchworkConfig) GetPreferredArchives() []string {
	if len(p.PreferredArchives) > 0 {
		return p.PreferredArchives
	}
	if p.DefaultProject != "" {
		return []string{p.DefaultProject}
	}
	return nil
}

// GetTodoStates returns configured patchwork states synced to TODO mailbox.
// Defaults to ["new", "under-review"] if not configured.
func (p *PatchworkConfig) GetTodoStates() []string {
	var raw []string
	if p.TodoStatesKebab != nil {
		switch v := p.TodoStatesKebab.(type) {
		case string:
			raw = append(raw, strings.Split(v, ",")...)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					raw = append(raw, s)
				}
			}
		case []string:
			raw = append(raw, v...)
		}
	} else {
		raw = append(raw, p.TodoStates...)
	}

	var cleaned []string
	seen := make(map[string]bool)
	for _, st := range raw {
		s := strings.ToLower(strings.TrimSpace(st))
		s = strings.ReplaceAll(s, " ", "-")
		s = strings.ReplaceAll(s, "_", "-")
		if s != "" && !seen[s] {
			seen[s] = true
			cleaned = append(cleaned, s)
		}
	}

	if len(cleaned) == 0 {
		return []string{"new", "under-review"}
	}
	return cleaned
}

// GetDelegateUsers returns cleaned list of configured delegate usernames.
func (p *PatchworkConfig) GetDelegateUsers() []string {
	var raw []string
	raw = append(raw, p.DelegateUsers...)
	if p.DelegateUsersKebab != nil {
		switch v := p.DelegateUsersKebab.(type) {
		case string:
			raw = append(raw, v)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					raw = append(raw, s)
				}
			}
		case []string:
			raw = append(raw, v...)
		}
	}

	var res []string
	seen := make(map[string]bool)
	for _, u := range raw {
		for _, part := range strings.Split(u, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" && !seen[trimmed] {
				seen[trimmed] = true
				res = append(res, trimmed)
			}
		}
	}
	if res == nil {
		return []string{}
	}
	return res
}

// TranslateConfig holds settings for the local translation server (local-jp-translate).
type TranslateConfig struct {
	Enabled        bool    `toml:"enabled" json:"enabled"`
	URL            string  `toml:"url" json:"url"`
	SourceLang     string  `toml:"source_lang" json:"source_lang"`
	TargetLang     string  `toml:"target_lang" json:"target_lang"`
	Style          string  `toml:"style" json:"style"`
	MaxTokens      int     `toml:"max_tokens" json:"max_tokens"`
	TimeoutSeconds float64 `toml:"timeout_seconds" json:"timeout_seconds"`
}

// Config represents the complete UndineD configuration tree.
type Config struct {
	General   GeneralConfig            `toml:"general" json:"general"`
	IMAP      IMAPConfig               `toml:"imap" json:"imap"`
	SMTP      SMTPConfig               `toml:"smtp" json:"smtp"`
	LKML      LKMLConfig               `toml:"lkml" json:"lkml"`
	MCP       MCPConfig                `toml:"mcp" json:"mcp"`
	Review    ReviewConfig             `toml:"review" json:"review"`
	Patchwork PatchworkConfig          `toml:"patchwork" json:"patchwork"`
	Translate TranslateConfig          `toml:"translate" json:"translate"`
	Tags      map[string]TagDefinition `toml:"tags" json:"tags"`
}

// DefaultTags returns the built-in color tags mapping.
func DefaultTags() map[string]TagDefinition {
	return map[string]TagDefinition{
		"$cl_1":   {Tag: "Red", Color: "#CC0000"},
		"$cl_2":   {Tag: "Blue", Color: "#3333FF"},
		"$cl_3":   {Tag: "Green", Color: "#006600"},
		"$cl_4":   {Tag: "Gray", Color: "#999999"},
		"$cl_5":   {Tag: "Purple", Color: "#6600CC"},
		"$cl_6":   {Tag: "Light green", Color: "#33CC00"},
		"$cl_7":   {Tag: "Orange", Color: "#FF9900"},
		"$cl_8":   {Tag: "Pink", Color: "#CC33CC"},
		"$cl_9":   {Tag: "Light blue", Color: "#33CCFF"},
		"$cl_10":  {Tag: "Yellow", Color: "#FFFF00"},
		"$label1": {Tag: "Important", Color: "#FF2600"},
		"$label2": {Tag: "Work", Color: "#FF9900"},
		"$label3": {Tag: "Personal", Color: "#009900"},
		"$label4": {Tag: "To Do", Color: "#3333FF"},
		"$label5": {Tag: "Later", Color: "#993399"},
	}
}

// TagPriorityRank returns a numeric priority rank for a tag key:
// $cl_1..$cl_10 -> 1..10, $label1..$label5 -> 11..15, other custom tags -> 50.
func TagPriorityRank(key string) int {
	lower := strings.ToLower(strings.TrimSpace(key))
	if strings.HasPrefix(lower, "$cl_") {
		if n, err := strconv.Atoi(lower[4:]); err == nil && n >= 1 && n <= 99 {
			return n
		}
	}
	if strings.HasPrefix(lower, "$label") {
		if n, err := strconv.Atoi(lower[6:]); err == nil && n >= 1 && n <= 99 {
			return 10 + n
		}
	}
	return 50
}

// ResolveTags checks all tokens in flags against configured tag definitions (case-insensitive)
// and returns all matched tags ordered by priority rank (never nil).
func (c *Config) ResolveTags(flags string) []ResolvedTag {
	result := make([]ResolvedTag, 0)
	if strings.TrimSpace(flags) == "" || c == nil || len(c.Tags) == 0 {
		return result
	}
	cleanFlags := strings.ReplaceAll(flags, ",", " ")
	tokens := strings.Fields(cleanFlags)
	if len(tokens) == 0 {
		return result
	}

	lowerMap := make(map[string]struct {
		origKey string
		tagDef  TagDefinition
	}, len(c.Tags))
	for k, v := range c.Tags {
		lowerMap[strings.ToLower(k)] = struct {
			origKey string
			tagDef  TagDefinition
		}{origKey: k, tagDef: v}
	}

	seen := make(map[string]bool)
	for _, tok := range tokens {
		tokLower := strings.ToLower(tok)
		if entry, ok := lowerMap[tokLower]; ok {
			canonLower := strings.ToLower(entry.origKey)
			if seen[canonLower] {
				continue
			}
			seen[canonLower] = true
			result = append(result, ResolvedTag{
				Key:   entry.origKey,
				Tag:   entry.tagDef.Tag,
				Color: entry.tagDef.Color,
			})
		}
	}

	sort.SliceStable(result, func(i, j int) bool {
		ri := TagPriorityRank(result[i].Key)
		rj := TagPriorityRank(result[j].Key)
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(result[i].Key) < strings.ToLower(result[j].Key)
	})

	return result
}

// ResolveTag checks tokens in flags against configured tag definitions (case-insensitive)
// and returns the highest-priority matching tag info, or nil if no match.
func (c *Config) ResolveTag(flags string) *ResolvedTag {
	tags := c.ResolveTags(flags)
	if len(tags) == 0 {
		return nil
	}
	primary := tags[0]
	return &primary
}

// NewDefaultConfig returns a Config initialized with standard defaults.
func NewDefaultConfig() *Config {
	return &Config{
		General: GeneralConfig{
			Host:                   constants.DefaultHost,
			Port:                   constants.DefaultPort,
			Debug:                  false,
			DataDir:                ExpandPath(constants.DefaultDataDir),
			MaildirPath:            ExpandPath(constants.DefaultMaildirPath),
			DBPath:                 ExpandPath(constants.DefaultDBPath),
			EditorCmd:              constants.DefaultTerminalCmd,
			TerminalCmd:            constants.DefaultTerminalCmd,
			ReplyUseExternalEditor: false,
			KernelGitDir:           ExpandPath(constants.DefaultKernelGitDir),
			ComposerWindowMode:     "modal",
			AllowedHosts:           []string{},
			AllowedOrigins:         []string{},
			LogFile:                ExpandPath(constants.DefaultLogPath),
			LogLevel:               constants.DefaultLogLevel,
			PIDFile:                ExpandPath(constants.DefaultPIDPath),
		},
		IMAP: IMAPConfig{
			Host:                constants.DefaultIMAPHost,
			Port:                constants.DefaultIMAPPort,
			UseSSL:              true,
			VerifyCert:          true,
			Username:            "dev@example.com",
			SyncFolders:         []string{},
			PollIntervalSeconds: constants.DefaultIMAPPollIntervalSeconds,
		},
		SMTP: SMTPConfig{
			Host:             constants.DefaultSMTPHost,
			Port:             constants.DefaultSMTPPort,
			UseSSL:           false,
			UseSTARTTLS:      true,
			UseSMTPUTF8:      false,
			VerifyCert:       true,
			Username:         "dev@example.com",
			FromName:         constants.DefaultFromName,
			FromEmail:        constants.DefaultFromEmail,
			SignatureFile:    ExpandPath(constants.DefaultSignaturePath),
			ContentType:      constants.DefaultContentType,
			TransferEncoding: constants.DefaultTransferEncoding,
		},
		LKML: LKMLConfig{
			B4Cmd:                     constants.DefaultB4Cmd,
			LoreURL:                   constants.DefaultLoreURL,
			AutoHydrateMissingParents: false,
		},
		MCP: MCPConfig{
			Enabled:   true,
			Transport: constants.DefaultMCPTransport,
			SSEPort:   constants.DefaultMCPPort,
		},
		Review: ReviewConfig{
			Command: constants.DefaultReviewCmd,
			Prompt:  constants.DefaultReviewPrompt,
		},
		Patchwork: PatchworkConfig{
			Enabled:           true,
			URL:               constants.DefaultPatchworkURL,
			APIVersion:        constants.DefaultPatchworkAPIVersion,
			Username:          "dev",
			Email:             "dev@example.com",
			PreferredArchives: []string{"linux-trace"},
			TimeoutSeconds:    constants.DefaultPatchworkTimeoutSeconds,
		},
		Translate: TranslateConfig{
			Enabled:        false,
			URL:            constants.DefaultTranslateURL,
			SourceLang:     constants.DefaultTranslateSourceLang,
			TargetLang:     constants.DefaultTranslateTargetLang,
			Style:          constants.DefaultTranslateStyle,
			MaxTokens:      constants.DefaultTranslateMaxTokens,
			TimeoutSeconds: constants.DefaultTranslateTimeoutSeconds,
		},
		Tags: DefaultTags(),
	}
}

// ExpandPath expands leading ~ to user home directory.
func ExpandPath(path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "~/") || path == "~" {
		home, err := os.UserHomeDir()
		if err == nil {
			if path == "~" {
				return home
			}
			return filepath.Join(home, path[2:])
		}
	}
	return os.ExpandEnv(path)
}

// FindConfigFile locates the configuration file in standard locations.
func FindConfigFile(explicitPath string) string {
	if explicitPath != "" {
		expanded := ExpandPath(explicitPath)
		if _, err := os.Stat(expanded); err == nil {
			return expanded
		}
		return expanded
	}

	for _, env := range []string{constants.EnvUndinedConfig, constants.EnvLegacyUndineConfig} {
		if val := os.Getenv(env); val != "" {
			expanded := ExpandPath(val)
			if _, err := os.Stat(expanded); err == nil {
				return expanded
			}
		}
	}

	candidates := []string{
		ExpandPath(constants.DefaultConfigPath),
		ExpandPath("~/.config/undine/config.toml"),
	}

	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}

	return ExpandPath(constants.DefaultConfigPath)
}

// Load loads and parses the TOML config from file. If file does not exist, returns default config.
func Load(explicitPath ...string) (*Config, error) {
	cfg := NewDefaultConfig()

	var path string
	if len(explicitPath) > 0 && explicitPath[0] != "" {
		path = explicitPath[0]
	}
	configPath := FindConfigFile(path)

	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("failed to read config file %s: %w", configPath, err)
	}

	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config TOML %s: %w", configPath, err)
	}

	// Expand paths
	cfg.General.DataDir = ExpandPath(cfg.General.DataDir)
	cfg.General.MaildirPath = ExpandPath(cfg.General.MaildirPath)
	cfg.General.DBPath = ExpandPath(cfg.General.DBPath)
	cfg.General.KernelGitDir = ExpandPath(cfg.General.KernelGitDir)
	if cfg.General.BrowserCmd != "" {
		cfg.General.BrowserCmd = ExpandPath(cfg.General.BrowserCmd)
	}
	cfg.General.LogFile = ExpandPath(cfg.General.LogFile)
	cfg.General.PIDFile = ExpandPath(cfg.General.PIDFile)
	if cfg.General.PIDFile == "" {
		cfg.General.PIDFile = filepath.Join(cfg.General.DataDir, constants.PIDFileName)
	}
	cfg.SMTP.SignatureFile = ExpandPath(cfg.SMTP.SignatureFile)
	if cfg.Review.PromptFile != "" {
		cfg.Review.PromptFile = ExpandPath(cfg.Review.PromptFile)
	}
	if cfg.Review.WrapperScript != "" {
		cfg.Review.WrapperScript = ExpandPath(cfg.Review.WrapperScript)
	}

	// Populate cleaned delegate users list
	cfg.Patchwork.DelegateUsers = cfg.Patchwork.GetDelegateUsers()

	// Merge default tags if not overridden
	if cfg.Tags == nil {
		cfg.Tags = DefaultTags()
	} else {
		defaults := DefaultTags()
		for k, v := range defaults {
			if _, exists := cfg.Tags[k]; !exists {
				cfg.Tags[k] = v
			}
		}
	}

	return cfg, nil
}

// ExecuteSecretCommand executes a command to retrieve a password or token (e.g. secret-tool, pass).
func ExecuteSecretCommand(cmd string) (string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", nil
	}
	out, err := exec.Command("sh", "-c", cmd).Output()
	if err != nil {
		return "", fmt.Errorf("secret command %q failed: %w", cmd, err)
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}
