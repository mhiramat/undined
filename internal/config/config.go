// Package config handles loading, parsing, and validating TOML configuration for UndineD.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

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
	if id.PrimaryEmail == "" && c.Gmail.Enabled && strings.Contains(c.Gmail.Email, "@") {
		id.PrimaryEmail = strings.TrimSpace(c.Gmail.Email)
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
	if c.Gmail.Enabled {
		if gmailEmail := strings.TrimSpace(c.Gmail.Email); strings.Contains(gmailEmail, "@") {
			if isDefaultPrimary || !strings.EqualFold(gmailEmail, constants.DefaultFromEmail) {
				addAlias(gmailEmail)
			}
		}
	}

	return id
}

// EffectiveSenderEmail returns the configured outbound sender email address,
// preferring custom [smtp].from_email and falling back to [gmail].email when
// Gmail is enabled for sending (enabled && use_for_send) and [smtp].from_email
// is either empty or still set to the placeholder default.
func (c *Config) EffectiveSenderEmail() string {
	if c == nil {
		return ""
	}
	fromEmail := strings.TrimSpace(c.SMTP.FromEmail)
	if c.Gmail.Enabled && c.Gmail.UseForSend {
		if gmailEmail := strings.TrimSpace(c.Gmail.Email); gmailEmail != "" {
			if fromEmail == "" || strings.EqualFold(fromEmail, constants.DefaultFromEmail) {
				return gmailEmail
			}
		}
	}
	return fromEmail
}

// GeneralConfig holds server, storage, and editor settings.
type GeneralConfig struct {
	Host                   string   `toml:"host" json:"host"`
	Port                   int      `toml:"port" json:"port"`
	Debug                  bool     `toml:"debug" json:"debug"`
	DataDir                string   `toml:"data_dir" json:"data_dir"`
	MaildirPath            string   `toml:"maildir_path" json:"maildir_path"`
	DBPath                 string   `toml:"db_path" json:"db_path"`
	EditorCmd              string   `toml:"editor_cmd" json:"editor_cmd"`
	TerminalCmd            string   `toml:"terminal_cmd" json:"terminal_cmd"`
	ReplyUseExternalEditor bool     `toml:"reply_use_external_editor" json:"reply_use_external_editor"`
	KernelGitDir           string   `toml:"kernel_git_dir" json:"kernel_git_dir"`
	ComposerWindowMode     string   `toml:"composer_window_mode" json:"composer_window_mode"`
	AllowExternalFonts     bool     `toml:"allow_external_fonts" json:"allow_external_fonts"`
	AllowedHosts           []string `toml:"allowed_hosts" json:"allowed_hosts"`
	AllowedOrigins         []string `toml:"allowed_origins" json:"allowed_origins"`
	BrowserCmd             string   `toml:"browser_cmd" json:"browser_cmd"`
	LogFile                string   `toml:"log_file" json:"log_file"`
	LogLevel               string   `toml:"log_level" json:"log_level"`
	PIDFile                string   `toml:"pid_file" json:"pid_file"`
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
	Enabled             bool     `toml:"enabled" json:"enabled"`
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

const maxGmailCredentialsFileBytes = 1 << 20 // 1 MiB

// GmailConfig holds settings for Gmail API synchronization and optional send transport.
type GmailConfig struct {
	Enabled             bool     `toml:"enabled" json:"enabled"`
	UseForSend          bool     `toml:"use_for_send" json:"use_for_send"`
	Email               string   `toml:"email" json:"email"`
	CredentialsFile     string   `toml:"credentials_file" json:"credentials_file"`
	ClientID            string   `toml:"client_id" json:"client_id"`
	ClientSecret        string   `toml:"client_secret" json:"client_secret"`
	ClientSecretCmd     string   `toml:"client_secret_cmd" json:"client_secret_cmd"`
	MCPTokenFile        string   `toml:"mcp_token_file" json:"mcp_token_file"`
	MCPCredentialsFile  string   `toml:"mcp_credentials_file" json:"mcp_credentials_file"`
	MCPClientID         string   `toml:"mcp_client_id" json:"mcp_client_id"`
	MCPClientSecret     string   `toml:"mcp_client_secret" json:"mcp_client_secret"`
	MCPClientSecretCmd  string   `toml:"mcp_client_secret_cmd" json:"mcp_client_secret_cmd"`
	SyncLabels          []string `toml:"sync_labels" json:"sync_labels"`
	TagLabelPrefix      string   `toml:"tag_label_prefix" json:"tag_label_prefix"`
	PollIntervalSeconds int      `toml:"poll_interval_seconds" json:"poll_interval_seconds"`
	TimeoutSeconds      float64  `toml:"timeout_seconds" json:"timeout_seconds"`
}

// GmailLabelMapping maps a local Undine mailbox folder name to a remote Gmail label name.
type GmailLabelMapping struct {
	LocalFolder string
	GmailLabel  string
}

func validateSyncFolderName(name, kind string) error {
	if name == "" {
		return fmt.Errorf("%s name must not be empty", kind)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s %q contains invalid control characters", kind, name)
		}
	}
	if strings.ContainsRune(name, '\\') {
		return fmt.Errorf("%s %q must not contain backslashes", kind, name)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return fmt.Errorf("%s %q must not have leading or trailing slashes", kind, name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" {
			return fmt.Errorf("%s %q must not contain empty path segments", kind, name)
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("%s %q must not contain relative path traversal segments", kind, name)
		}
	}
	return nil
}

func isReservedSystemFolder(name string) bool {
	if constants.IsRepliesToMeFolder(name) {
		return true
	}
	if strings.EqualFold(name, constants.FolderOutbox) {
		return true
	}
	for _, sys := range constants.StandardFolders {
		if strings.EqualFold(name, sys) {
			return true
		}
	}
	return false
}

// ParseGmailSyncLabels parses [gmail].sync_labels entries into local-to-remote label mappings.
// Entries may be plain ("lkml/trace") or aliased ("Gmail-INBOX=INBOX").
func ParseGmailSyncLabels(entries []string) ([]GmailLabelMapping, error) {
	mappings := make([]GmailLabelMapping, 0, len(entries))
	for _, raw := range entries {
		if strings.ContainsAny(raw, "\x00\r\n") {
			return nil, fmt.Errorf("gmail sync_labels entry %q contains invalid control characters", raw)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("gmail sync_labels entry must not be empty")
		}
		localFolder := trimmed
		gmailLabel := trimmed
		if left, right, hasAlias := strings.Cut(trimmed, "="); hasAlias {
			localFolder = strings.TrimSpace(left)
			gmailLabel = strings.TrimSpace(right)
		}
		if err := validateSyncFolderName(localFolder, "gmail local folder"); err != nil {
			return nil, err
		}
		if err := validateSyncFolderName(gmailLabel, "gmail label"); err != nil {
			return nil, err
		}
		mappings = append(mappings, GmailLabelMapping{
			LocalFolder: localFolder,
			GmailLabel:  gmailLabel,
		})
	}
	return mappings, nil
}

// HasClientCredentialsConfigured reports whether OAuth client credentials are configured
// without executing external client_secret_cmd subprocesses.
func (g *GmailConfig) HasClientCredentialsConfigured() bool {
	if g == nil {
		return false
	}
	return hasOAuthCredentialsConfigured(g.ClientID, g.ClientSecret, g.ClientSecretCmd, g.CredentialsFile)
}

// HasMCPClientCredentialsConfigured reports whether MCP-dedicated (agentic) Gmail OAuth
// client credentials are configured without executing external mcp_client_secret_cmd subprocesses.
func (g *GmailConfig) HasMCPClientCredentialsConfigured() bool {
	if g == nil {
		return false
	}
	return hasOAuthCredentialsConfigured(g.MCPClientID, g.MCPClientSecret, g.MCPClientSecretCmd, g.MCPCredentialsFile)
}

func hasOAuthCredentialsConfigured(clientID, clientSecret, clientSecretCmd, credsFile string) bool {
	if strings.TrimSpace(clientID) != "" {
		return strings.TrimSpace(clientSecret) != "" || strings.TrimSpace(clientSecretCmd) != ""
	}
	credsPath := strings.TrimSpace(credsFile)
	if credsPath == "" {
		return false
	}
	expanded := ExpandPath(credsPath)
	linfo, err := os.Lstat(expanded)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return false
	}
	f, err := os.OpenFile(expanded, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer func() {
		// Read-only stat probe; close errors do not affect the metadata check.
		_ = f.Close()
	}()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || finfo.Size() > maxGmailCredentialsFileBytes {
		return false
	}
	return true
}

// ValidateMCPTokenFile ensures mcp_token_file (when explicitly set) contains no control
// characters and does not collide with the primary human-facing Gmail OAuth token file.
func (g *GmailConfig) ValidateMCPTokenFile(dataDir string) error {
	if g == nil {
		return nil
	}
	rawMCPToken := strings.TrimSpace(g.MCPTokenFile)
	if rawMCPToken == "" {
		return nil
	}
	if strings.ContainsAny(rawMCPToken, "\x00\r\n") {
		return fmt.Errorf("gmail mcp_token_file contains invalid control characters")
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = constants.DefaultDataDir
	}
	humanTokenPath := filepath.Clean(filepath.Join(ExpandPath(dataDir), constants.GmailOAuthTokenFileName))
	mcpTokenPath := filepath.Clean(ExpandPath(rawMCPToken))
	if absHuman, err := filepath.Abs(humanTokenPath); err == nil {
		humanTokenPath = absHuman
	}
	if absMCP, err := filepath.Abs(mcpTokenPath); err == nil {
		mcpTokenPath = absMCP
	}
	if mcpTokenPath == humanTokenPath {
		return fmt.Errorf("gmail mcp_token_file must be separate from the primary Gmail OAuth token file (%s)", DisplayPath(humanTokenPath))
	}
	return nil
}

// ResolveMCPTokenPath returns the persisted OAuth token path for MCP/agentic Gmail access.
// When mcp_token_file is unset, it defaults to <dataDir>/gmail_mcp_oauth_token.json so it
// never shares the human-facing gmail_oauth_token.json file.
func (g *GmailConfig) ResolveMCPTokenPath(dataDir string) string {
	if g != nil {
		if custom := strings.TrimSpace(g.MCPTokenFile); custom != "" {
			return ExpandPath(custom)
		}
	}
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(ExpandPath(dataDir), constants.GmailMCPOAuthTokenFileName)
}

// ResolveClientCredentials resolves the OAuth client ID and secret from inline settings,
// client_secret_cmd, or the Google Cloud OAuth credentials JSON file.
func (g *GmailConfig) ResolveClientCredentials() (clientID, clientSecret string, err error) {
	if g == nil {
		return "", "", fmt.Errorf("gmail config is nil")
	}
	return resolveOAuthClientCredentials("gmail", g.ClientID, g.ClientSecret, g.ClientSecretCmd, g.CredentialsFile)
}

// ResolveMCPClientCredentials resolves the MCP-dedicated (agentic) OAuth client ID and secret
// without ever falling back to the human-facing [gmail] client credentials.
func (g *GmailConfig) ResolveMCPClientCredentials() (clientID, clientSecret string, err error) {
	if g == nil {
		return "", "", fmt.Errorf("gmail config is nil")
	}
	return resolveOAuthClientCredentials("gmail mcp", g.MCPClientID, g.MCPClientSecret, g.MCPClientSecretCmd, g.MCPCredentialsFile)
}

func resolveOAuthClientCredentials(label, rawClientID, rawClientSecret, rawClientSecretCmd, rawCredsFile string) (clientID, clientSecret string, err error) {
	clientID = strings.TrimSpace(rawClientID)
	clientSecret = strings.TrimSpace(rawClientSecret)
	if clientID != "" {
		if clientSecret == "" && strings.TrimSpace(rawClientSecretCmd) != "" {
			secret, cmdErr := ExecuteSecretCommand(rawClientSecretCmd)
			if cmdErr != nil {
				return "", "", fmt.Errorf("failed to resolve %s client secret: %w", label, cmdErr)
			}
			clientSecret = strings.TrimSpace(secret)
		}
		return clientID, clientSecret, nil
	}

	credsPath := strings.TrimSpace(rawCredsFile)
	if credsPath == "" {
		if label == "gmail mcp" {
			return "", "", fmt.Errorf("gmail mcp_client_id or mcp_credentials_file is not configured")
		}
		return "", "", fmt.Errorf("gmail client_id or credentials_file is not configured")
	}

	expanded := ExpandPath(credsPath)
	display := DisplayPath(expanded)
	info, err := os.Lstat(expanded)
	if err != nil {
		return "", "", fmt.Errorf("failed to stat %s credentials file %s: %w", label, display, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", "", fmt.Errorf("%s credentials file %s must not be a symlink", label, display)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s credentials file %s must be a regular file", label, display)
	}

	f, err := os.OpenFile(expanded, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", "", fmt.Errorf("%s credentials file %s must not be a symlink", label, display)
		}
		return "", "", fmt.Errorf("failed to open %s credentials file %s: %w", label, display, err)
	}
	defer func() {
		// Read-only file; close errors do not affect already-read bytes.
		_ = f.Close()
	}()

	finfo, err := f.Stat()
	if err != nil {
		return "", "", fmt.Errorf("failed to stat opened %s credentials file %s: %w", label, display, err)
	}
	if !finfo.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s credentials file %s must be a regular file", label, display)
	}
	if finfo.Size() > maxGmailCredentialsFileBytes {
		return "", "", fmt.Errorf("%s credentials file %s exceeds 1 MiB limit", label, display)
	}
	if perm := finfo.Mode().Perm(); perm&0077 != 0 {
		log.Printf("Warning: %s credentials file %s has permissive permissions %04o (recommend 0600)", label, display, perm)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxGmailCredentialsFileBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("failed to read %s credentials file %s: %w", label, display, err)
	}
	if int64(len(data)) > maxGmailCredentialsFileBytes {
		return "", "", fmt.Errorf("%s credentials file %s exceeds 1 MiB limit", label, display)
	}

	type oauthClientBlock struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	var parsed struct {
		Installed *oauthClientBlock `json:"installed"`
		Web       *oauthClientBlock `json:"web"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", "", fmt.Errorf("failed to parse %s credentials file %s: %w", label, display, err)
	}

	var block *oauthClientBlock
	if parsed.Installed != nil && strings.TrimSpace(parsed.Installed.ClientID) != "" {
		block = parsed.Installed
	} else if parsed.Web != nil && strings.TrimSpace(parsed.Web.ClientID) != "" {
		block = parsed.Web
	}
	if block == nil {
		return "", "", fmt.Errorf("%s credentials file %s missing installed or web client_id", label, display)
	}

	return strings.TrimSpace(block.ClientID), strings.TrimSpace(block.ClientSecret), nil
}

// ValidateMailSyncConfig validates IMAP sync_folders and Gmail sync_labels for reserved
// system folders, unsafe path segments, duplicates, tag label prefix collisions, and
// cross-provider local folder collisions.
func (c *Config) ValidateMailSyncConfig() error {
	if c == nil {
		return fmt.Errorf("configuration is nil")
	}

	imapSeen := make(map[string]string)
	if c.IMAP.Enabled {
		for _, rawFolder := range c.IMAP.SyncFolders {
			if strings.ContainsAny(rawFolder, "\x00\r\n") {
				return fmt.Errorf("imap sync_folders entry %q contains invalid control characters", rawFolder)
			}
			folder := strings.TrimSpace(rawFolder)
			if err := validateSyncFolderName(folder, "imap sync folder"); err != nil {
				return err
			}
			if isReservedSystemFolder(folder) {
				return fmt.Errorf("imap sync folder %q conflicts with reserved system folder", folder)
			}
			lower := strings.ToLower(folder)
			if prev, exists := imapSeen[lower]; exists {
				return fmt.Errorf("duplicate imap sync folder %q (conflicts with %q)", folder, prev)
			}
			imapSeen[lower] = folder
		}
	}

	if c.Gmail.Enabled {
		mappings, err := ParseGmailSyncLabels(c.Gmail.SyncLabels)
		if err != nil {
			return err
		}

		localSeen := make(map[string]string)
		remoteSeen := make(map[string]string)
		tagPrefix := strings.TrimSpace(c.Gmail.TagLabelPrefix)
		lowerTagPrefix := strings.ToLower(tagPrefix)

		for _, m := range mappings {
			if isReservedSystemFolder(m.LocalFolder) {
				return fmt.Errorf("gmail local folder %q conflicts with reserved system folder", m.LocalFolder)
			}
			lowerLocal := strings.ToLower(m.LocalFolder)
			if prev, exists := localSeen[lowerLocal]; exists {
				return fmt.Errorf("duplicate gmail local folder %q (conflicts with %q)", m.LocalFolder, prev)
			}
			localSeen[lowerLocal] = m.LocalFolder

			lowerRemote := strings.ToLower(m.GmailLabel)
			if prev, exists := remoteSeen[lowerRemote]; exists {
				return fmt.Errorf("duplicate gmail label %q (conflicts with %q)", m.GmailLabel, prev)
			}
			remoteSeen[lowerRemote] = m.GmailLabel

			if tagPrefix != "" && strings.HasPrefix(lowerRemote, lowerTagPrefix) {
				return fmt.Errorf("gmail sync label %q conflicts with tag_label_prefix %q", m.GmailLabel, tagPrefix)
			}

			if c.IMAP.Enabled {
				if imapFolder, exists := imapSeen[lowerLocal]; exists {
					return fmt.Errorf("sync folder %q is configured in both [imap].sync_folders (%q) and [gmail].sync_labels; rename or alias the gmail mapping (e.g. %q)",
						m.LocalFolder, imapFolder, "Gmail-"+m.LocalFolder+"="+m.GmailLabel)
				}
			}
		}

		if err := c.Gmail.ValidateMCPTokenFile(c.General.DataDir); err != nil {
			return err
		}
	}

	return nil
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
	Enabled               bool    `toml:"enabled" json:"enabled"`
	URL                   string  `toml:"url" json:"url"`
	StartCmd              string  `toml:"start_cmd" json:"start_cmd"`
	StopCmd               string  `toml:"stop_cmd" json:"stop_cmd"`
	StartupTimeoutSeconds float64 `toml:"startup_timeout_seconds" json:"startup_timeout_seconds"`
	IdleTimeoutSeconds    int     `toml:"idle_timeout_seconds" json:"idle_timeout_seconds"`
	SourceLang            string  `toml:"source_lang" json:"source_lang"`
	TargetLang            string  `toml:"target_lang" json:"target_lang"`
	Style                 string  `toml:"style" json:"style"`
	MaxTokens             int     `toml:"max_tokens" json:"max_tokens"`
	TimeoutSeconds        float64 `toml:"timeout_seconds" json:"timeout_seconds"`
}

// Config represents the complete UndineD configuration tree.
type Config struct {
	General   GeneralConfig            `toml:"general" json:"general"`
	IMAP      IMAPConfig               `toml:"imap" json:"imap"`
	Gmail     GmailConfig              `toml:"gmail" json:"gmail"`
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
			Enabled:             true,
			Host:                constants.DefaultIMAPHost,
			Port:                constants.DefaultIMAPPort,
			UseSSL:              true,
			VerifyCert:          true,
			Username:            "dev@example.com",
			SyncFolders:         []string{},
			PollIntervalSeconds: constants.DefaultIMAPPollIntervalSeconds,
		},
		Gmail: GmailConfig{
			Enabled:             false,
			UseForSend:          false,
			CredentialsFile:     ExpandPath(constants.DefaultGmailCredentialsPath),
			SyncLabels:          []string{},
			TagLabelPrefix:      constants.DefaultGmailTagLabelPrefix,
			PollIntervalSeconds: constants.DefaultGmailPollIntervalSeconds,
			TimeoutSeconds:      constants.DefaultGmailTimeoutSeconds,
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
			Enabled:               false,
			URL:                   constants.DefaultTranslateURL,
			StartupTimeoutSeconds: constants.DefaultTranslateStartupTimeoutSeconds,
			IdleTimeoutSeconds:    constants.DefaultTranslateIdleTimeoutSeconds,
			SourceLang:            constants.DefaultTranslateSourceLang,
			TargetLang:            constants.DefaultTranslateTargetLang,
			Style:                 constants.DefaultTranslateStyle,
			MaxTokens:             constants.DefaultTranslateMaxTokens,
			TimeoutSeconds:        constants.DefaultTranslateTimeoutSeconds,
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
	if cfg.Gmail.CredentialsFile != "" {
		cfg.Gmail.CredentialsFile = ExpandPath(cfg.Gmail.CredentialsFile)
	}
	if cfg.Gmail.MCPTokenFile != "" {
		cfg.Gmail.MCPTokenFile = ExpandPath(cfg.Gmail.MCPTokenFile)
	}
	if cfg.Gmail.MCPCredentialsFile != "" {
		cfg.Gmail.MCPCredentialsFile = ExpandPath(cfg.Gmail.MCPCredentialsFile)
	}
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
