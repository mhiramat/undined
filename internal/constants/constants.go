// Package constants defines shared constants and default settings for UndineD.
package constants

import "strings"

const (
	// Project Identity
	ProjectName    = "UndineD"
	DefaultXMailer = "UndineD 0.1"

	// Environment Variables
	EnvUndinedConfig      = "UNDINED_CONFIG"
	EnvLegacyUndineConfig = "UNDINE_CONFIG"
	EnvUndinedPort        = "UNDINED_PORT"
	EnvUndinedHost        = "UNDINED_HOST"
	EnvXDGConfigHome      = "XDG_CONFIG_HOME"
	EnvXDGDataHome        = "XDG_DATA_HOME"
	EnvXDGCacheHome       = "XDG_CACHE_HOME"

	// File and Path Names
	ConfigFileName             = "config.toml"
	ConfigExampleName          = "config.toml.example"
	LogFileName                = "undined.log"
	DBFileName                 = "undined.db"
	AuthTokenFileName          = "auth_token"
	GmailOAuthTokenFileName    = "gmail_oauth_token.json"
	GmailMCPOAuthTokenFileName = "gmail_mcp_oauth_token.json"
	SessionCookieName          = "undine_session"
	PIDFileName                = "undined.pid"
	BrowserProfileDirName      = "browser-profile"
	// AppWMClass matches Chromium's Ozone/Wayland --app app_id format (chrome-<host>__-Default)
	// and is also passed via --class so X11/XWayland and Wayland map to StartupWMClass consistently.
	AppWMClass       = "chrome-127.0.0.1__-Default"
	DesktopEntryName = "undined.desktop"

	// Default Paths (unexpanded)
	DefaultConfigDir            = "~/.config/undined"
	DefaultConfigPath           = "~/.config/undined/config.toml"
	DefaultDataDir              = "~/.local/share/undined"
	DefaultMaildirPath          = "~/.local/share/undined/maildir"
	DefaultDBPath               = "~/.local/share/undined/undined.db"
	DefaultLogPath              = "~/.cache/undined/undined.log"
	DefaultSignaturePath        = "~/.signature"
	DefaultKernelGitDir         = "~/linux"
	DefaultAuthTokenPath        = "~/.local/share/undined/auth_token"
	DefaultGmailCredentialsPath = "~/.config/undined/gmail_credentials.json"
	DefaultPIDPath              = "~/.local/share/undined/undined.pid"

	// Standard Mailbox Folders
	FolderInbox     = "INBOX"
	FolderB4Imports = "b4-imports"
	FolderDrafts    = "Drafts"
	FolderTODO      = "TODO"
	FolderOutbox    = "Outbox" // Deprecated in favor of FolderTODO
	FolderSent      = "Sent"
	FolderAIReviews = "AI-reviews"
	FolderTrash     = "Trash"

	// Virtual Mailbox Folders (computed dynamically, never stored as Maildir folders)
	FolderRepliesToMe          = "Replies to Me"
	VirtualFolderIDRepliesToMe = int64(-1)

	// Maildir Flags (RFC 2076 / Maildir Standard)
	FlagSeen    = "S" // Seen / Read
	FlagReplied = "R" // Replied
	FlagFlagged = "F" // Flagged / Important
	FlagDraft   = "D" // Draft
	FlagTrashed = "T" // Trashed
	FlagPassed  = "P" // Passed / Forwarded

	// Server & Network Defaults
	DefaultHost         = "127.0.0.1"
	DefaultPort         = 8080
	DefaultMCPPort      = 8081
	DefaultMCPTransport = "stdio"

	DefaultLogLevel       = "DEBUG"
	DefaultLogMaxBytes    = 10 * 1024 * 1024 // 10 MB
	DefaultLogBackupCount = 5
	DefaultTerminalCmd    = "foot -e nvim +{line} {file}"

	// Mail Sync Providers
	SyncProviderIMAP  = "imap"
	SyncProviderGmail = "gmail"

	// IMAP Defaults
	DefaultIMAPHost                = "imap.example.com"
	DefaultIMAPPort                = 993
	DefaultIMAPPollIntervalSeconds = 60
	MinIMAPPollIntervalSeconds     = 5

	// Gmail Defaults
	DefaultGmailTagLabelPrefix      = "undine/"
	DefaultGmailPollIntervalSeconds = 60
	DefaultGmailTimeoutSeconds      = 30.0

	// SMTP Defaults
	DefaultSMTPHost         = "smtp.example.com"
	DefaultSMTPPort         = 587
	DefaultSMTPSSLPort      = 465
	DefaultFromName         = "Kernel Developer"
	DefaultFromEmail        = "dev@example.com"
	DefaultContentType      = "text/plain; charset=utf-8"
	DefaultTransferEncoding = "8bit"

	// LKML & b4 Defaults
	DefaultB4Cmd   = "b4"
	DefaultLoreURL = "https://lore.kernel.org/all"

	// Patchwork Defaults
	DefaultPatchworkURL            = "https://patchwork.kernel.org"
	DefaultPatchworkAPIVersion     = "1.4"
	DefaultPatchworkTimeoutSeconds = 10.0

	// Local Translation Server Defaults
	DefaultTranslateURL                   = "http://127.0.0.1:8787"
	DefaultTranslateSourceLang            = "en"
	DefaultTranslateTargetLang            = "ja"
	DefaultTranslateStyle                 = "default"
	DefaultTranslateMaxTokens             = 2048
	DefaultTranslateTimeoutSeconds        = 180.0
	DefaultTranslateStartupTimeoutSeconds = 60.0
	DefaultTranslateIdleTimeoutSeconds    = 0

	// AI Review Defaults
	DefaultReviewCmd    = "agy --print"
	DefaultReviewPrompt = "Review patch for message {message_id} (commit {commit_id}). Post diff review comments using the Undine MCP review comment tool or write a draft review response using write_draft_message."

	// Database Defaults
	DefaultSQLiteTimeoutSeconds = 30.0
)

// StandardFolders lists all system mailboxes maintained automatically.
var StandardFolders = []string{
	FolderB4Imports,
	FolderDrafts,
	FolderTODO,
	FolderSent,
	FolderAIReviews,
	FolderTrash,
}

// IsVirtualFolderID reports whether folderID designates a dynamic virtual folder.
func IsVirtualFolderID(folderID int64) bool {
	return folderID == VirtualFolderIDRepliesToMe
}

// IsRepliesToMeFolder reports whether name refers to the "Replies to Me" virtual folder
// (matching canonical spacing as well as hyphen/underscore aliases case-insensitively).
func IsRepliesToMeFolder(name string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(name))
	switch trimmed {
	case "replies to me", "replies-to-me", "replies_to_me":
		return true
	default:
		return false
	}
}
