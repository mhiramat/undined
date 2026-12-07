# **Project UndineD (Go Implementation)**

**A Modern, Plaintext-Strict MUA for Linux Kernel Development with Selective Sync, Side-by-Side Diff, b4 Integration, Patchwork Management, and Model Context Protocol (MCP)**

---

## **1. Overview & Core Philosophy**

### **1.1 Heritage & Purpose**

Project **UndineD** is inspired by the classic Sylpheed email client. While Sylpheed provided decades of lightweight, keyboard-driven, and highly reliable email management based on the one-email-one-file principle, modern desktop environments demand a decoupled, headless architecture with native AI agent integration.

UndineD decouples the traditional MUA into:
1. **A Headless Daemon Engine (in Golang)**: Managing IMAP polling, Maildir storage, SQLite indexing with FTS5, strict plain-text SMTP transport, external tool orchestration (`b4`, `git`, `agy`, `$EDITOR`), Patchwork REST API integration, and an embedded Model Context Protocol (MCP) server.
2. **A Responsive Local Web Frontend**: Serving a classic Sylpheed-style 3-pane UI accessible via `http://localhost:<port>`, featuring a responsive Side-by-Side patch viewer, inline line-number annotation bubbles, built-in plaintext composer, and Patchwork metadata controls.

### **1.2 Kernel Development Principles**

* **Strict Plain-Text Fidelity**: Zero HTML generation. No multipart/alternative, no format=flowed, no line wrapping or whitespace mangling. Tab stops strictly respect 8-character alignments (`tab-size: 8`). Outgoing mail enforces 8-bit UTF-8 plaintext with `X-Mailer: UndineD 0.1`.
* **Patch Integrity & Non-ASCII Rejection**: Patches containing non-ASCII characters in diff lines are treated as corrupted. Rather than silently normalizing characters (which threatens kernel codebase hygiene and compiler safety), UndineD rejects SideDiff, alerts the reviewer, and displays raw text with non-ASCII characters visually escaped. See [POLICY_PATCH_INTEGRITY.md](POLICY_PATCH_INTEGRITY.md).
* **Selective IMAP Sync & Lightweight Header Fetching**: Never poll bloated LKML archival folders from IMAP. Synchronize only designated personal/direct labels. Fetch fast header summaries to render mail lists instantly, downloading full RFC822 bodies on-demand.
* **On-Demand Hydration via b4**: Dynamically fetch missing parent threads and patch series from `lore.kernel.org` using `b4 mbox` whenever a solitary reply or patch arrives.
* **Patchwork Management**: Full integration with `patchwork.kernel.org` (REST API v1.4) to view patch review status, assign delegates, check CI test results, and download delegated patches directly into the local `TODO` mailbox.
* **Dual Editor Architecture**: Inline review notes taken in the browser are automatically merged into clean, RFC-compliant plain-text quotes. Reviewers can compose replies directly in the built-in browser editor (featuring a dedicated Undo/Redo stack with Ctrl+Z/Ctrl+Y, toolbar controls, and tab preservation) or hand off to an external desktop terminal editor (`foot`, `nvim`, `vim`).
* **AI-Agent Native (MCP)**: First-class MCP tool endpoints allowing Antigravity or other agents to search archives, retrieve threads, inspect Patchwork metadata, review patches, and post targeted line-specific review comments.

---

## **2. System Architecture**

```
                    +-------------------------------------------------------+
                    |                    Remote Services                    |
                    |  IMAP           | SMTP        | lore.kernel.org       | patchwork.kernel.org
                    |  (Selective)    | (Plaintext) | (b4 mbox / am)        | (REST API v1.4)
                    +--------+--------------+---------------+---------------+
                             |              ^               ^               ^
                             v              |               |               v
+-----------------------------------------------------------------------------------------------+
|                                 UndineD Go Backend Daemon                                     |
|                                                                                               |
|   +-------------------+    +--------------------+    +---------------+    +---------------+   |
|   | Selective IMAP    |    | Strict SMTP Engine |    | b4 Runner     |    | Patchwork     |   |
|   | Poller (goroutine)|    | (8-bit plain-text) |    | & Git am      |    | Client (v1.4) |   |
|   +---------+---------+    +---------+----------+    +-------+-------+    +-------+-------+   |
|             |                        |                       |                    |           |
|             v                        |                       v                    v           |
|      +---------------+               |             +-----------------+    +---------------+   |
|      | Maildir Store | <-------------+-------------+ lore.kernel.org |    | TODO Mailbox  |   |
|      | (1-mail-1-file)               |             +-----------------+    | Sync Engine   |   |
|      +-------+-------+               |                                    +-------+-------+   |
|              |                       |                                            |           |
|              v                       |                                            v           |
|      +---------------+               |                                    +---------------+   |
|      | SQLite FTS5   | <-------------+------------------------------------+ Review Runner |   |
|      | (Meta/Threads)|                                                    | (agy --print) |   |
|      +-------+-------+                                                    +-------+-------+   |
|              |                                                                    |           |
|       +------+-----------------------+--------------------------------------------+           |
|       |                                        |                                              |
|       v                                        v                                              |
|  +------------------------+             +---------------------------+                         |
|  | REST API Router        |             | MCP Server Engine         |                         |
|  | (go-chi/chi/v5)        |             | (STDIO & SSE transports)  |                         |
|  +-----------+------------+             +-------------+-------------+                         |
+--------------|----------------------------------------|---------------------------------------+
               |                                        |
               v                                        v
     +-------------------+                    +-------------------+
     | Local Web UI      |                    | Antigravity / AI  |
     | (Browser Client)  |                    | (Context & Review)|
     +-------------------+                    +-------------------+
```

---

## **3. Technology Stack & Directory Structure**

* **Language**: Go 1.27+
* **HTTP Routing**: `github.com/go-chi/chi/v5` (v5.5.0)
* **Database**: SQLite 3 with FTS5 virtual tables and WAL mode (`github.com/mattn/go-sqlite3` v1.14.52)
* **Configuration**: TOML v1.0 (`github.com/pelletier/go-toml/v2` v2.4.3)
* **Email & MIME Parsing**: `github.com/jhillyerd/enmime` (v1.3.0) & `net/mail`
* **Protocols**:
  * Selective IMAP: `github.com/emersion/go-imap` (v1.2.1)
  * Gmail OAuth 2.0 & REST API v1: Standard `net/http` with Authorization Code + PKCE (`S256`) over loopback `127.0.0.1`
  * Strict Plaintext SMTP: Standard `net/smtp` + `crypto/tls` (or optional Gmail API `users.messages.send`)
  * Model Context Protocol: Native JSON-RPC 2.0 over STDIO
* **Subprocess Orchestration**: `os/exec` for `b4`, `git`, `agy`, and `$EDITOR`

### **Directory Layout**

```
undined/
├── cmd/
│   └── undined/
│       ├── main.go                  # CLI entrypoint, flag parsing, daemon bootstrap
│       ├── auth_cmd.go              # `undined auth gmail login|status|logout` CLI commands
│       └── wire.go                  # Shared BaseRuntime, MCP, and Daemon composition root
├── internal/
│   ├── config/                      # TOML configuration loader, formatter, and validator
│   ├── constants/                   # Shared mailbox names, flags, headers, default ports
│   ├── security/                    # POSIX 0600 token, DNS rebinding & CSRF protection
│   ├── service/                     # Shared application services & MultiProviderCoordinator
│   ├── storage/
│   │   ├── maildir/                 # Maildir read/write/flags/delete
│   │   ├── database/                # SQLite connection, DDL, safe migrations, threading
│   │   └── parser/                  # MIME plain-text extraction and decoding
│   ├── lkml/
│   │   ├── patch/                   # Unified diff parser and paired rows for SideDiff
│   │   ├── quote/                   # LKML quote merger and inline comment insertion
│   │   ├── b4/                      # b4 mbox and git am subprocess wrapper
│   │   └── review/                  # Background AI review runner (agy --print)
│   ├── imap/                        # Selective IMAP polling and header summary fetching
│   ├── gmail/                       # Gmail OAuth2 PKCE, 0600 token store, REST poller & sender
│   ├── smtp/                        # Strict plain-text SMTP transport with X-Mailer
│   ├── patchwork/                   # Patchwork REST API v1.4 client
│   ├── bridge/                      # External terminal editor bridge ($EDITOR)
│   ├── api/                         # REST API handlers and static file serving
│   └── mcp/                         # Model Context Protocol server (STDIO & SSE)
├── frontend/                        # Vanilla JavaScript 3-pane client
├── docs/
│   ├── DESIGN.md                    # System architecture and design documentation
│   ├── DESIGN_UNDINED_SERIES_DRAFT.md # MCP draft-only tools & series send UI spec
│   ├── REST_API.md                  # REST API interface specification
│   └── AGENT.md                     # AI Agent skills & MCP protocol specification
├── go.mod
├── go.sum
└── Makefile
```

---

## **4. Backend Subsystems & Specifications**

### **4.1 Storage & SQLite Schema (`internal/storage/database`)**

Messages are stored as individual immutable files within Maildir directories (`cur/`, `new/`, `tmp/`). SQLite serves as the high-speed query and thread-resolution index.

```sql
CREATE TABLE IF NOT EXISTS folders (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT UNIQUE NOT NULL,
    last_synced_uid INTEGER DEFAULT 0,
    sync_enabled BOOLEAN DEFAULT 1
);

CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id TEXT NOT NULL,
    folder_id INTEGER NOT NULL REFERENCES folders(id),
    imap_uid INTEGER,
    file_path TEXT NOT NULL,
    subject TEXT,
    from_name TEXT,
    from_addr TEXT,
    to_addr TEXT,
    cc_addr TEXT,
    date TEXT,
    epoch_timestamp INTEGER,
    in_reply_to TEXT,
    references_header TEXT,
    body_plain TEXT,
    is_patch BOOLEAN DEFAULT 0,
    is_read BOOLEAN DEFAULT 0,
    is_replied BOOLEAN DEFAULT 0,
    has_notes BOOLEAN DEFAULT 0,
    flags TEXT DEFAULT '',
    review_commit_id TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(folder_id, message_id)
);

CREATE TABLE IF NOT EXISTS review_commits (
    message_id TEXT PRIMARY KEY,
    commit_id TEXT NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS patch_comments (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id TEXT NOT NULL,
    message_db_id INTEGER REFERENCES messages(id) ON DELETE CASCADE,
    file_path TEXT NOT NULL,
    line_no INTEGER NOT NULL,
    side TEXT DEFAULT 'new',
    text TEXT NOT NULL,
    state TEXT DEFAULT 'draft',
    author TEXT DEFAULT 'user',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS patch_series_drafts (
    series_id       TEXT PRIMARY KEY,
    series_key      TEXT NOT NULL,
    branch          TEXT DEFAULT '',
    version         INTEGER DEFAULT 1,
    base_commit     TEXT DEFAULT '',
    to_addrs        TEXT NOT NULL,
    cc_addrs        TEXT NOT NULL,
    in_reply_to     TEXT DEFAULT '',
    status          TEXT NOT NULL,
    send_delay_sec  INTEGER DEFAULT 2,
    created_at      DATETIME NOT NULL,
    updated_at      DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS patch_series_items (
    series_id       TEXT NOT NULL REFERENCES patch_series_drafts(series_id) ON DELETE CASCADE,
    seq_index       INTEGER NOT NULL,
    is_cover_letter INTEGER NOT NULL DEFAULT 0,
    draft_msg_id    TEXT NOT NULL,
    rfc_message_id  TEXT NOT NULL,
    subject         TEXT NOT NULL,
    commit_sha      TEXT DEFAULT '',
    extra_to        TEXT DEFAULT '[]',
    extra_cc        TEXT DEFAULT '[]',
    status          TEXT NOT NULL,
    error_message   TEXT DEFAULT '',
    sent_at         DATETIME,
    PRIMARY KEY (series_id, seq_index)
);

CREATE INDEX IF NOT EXISTS idx_messages_in_reply_to ON messages(in_reply_to);
CREATE INDEX IF NOT EXISTS idx_messages_folder ON messages(folder_id);
CREATE INDEX IF NOT EXISTS idx_messages_epoch ON messages(epoch_timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_msgid ON messages(message_id);
CREATE INDEX IF NOT EXISTS idx_messages_folder_msgid ON messages(folder_id, message_id);
CREATE INDEX IF NOT EXISTS idx_messages_imap_uid ON messages(folder_id, imap_uid);
CREATE INDEX IF NOT EXISTS idx_messages_flags ON messages(flags);
CREATE INDEX IF NOT EXISTS idx_messages_is_replied ON messages(is_replied);
CREATE INDEX IF NOT EXISTS idx_messages_review_commit_id ON messages(review_commit_id);
CREATE INDEX IF NOT EXISTS idx_messages_has_notes ON messages(has_notes);

CREATE INDEX IF NOT EXISTS idx_patch_comments_msgid ON patch_comments(message_id);
CREATE INDEX IF NOT EXISTS idx_patch_comments_msg_db_id ON patch_comments(message_db_id);
CREATE INDEX IF NOT EXISTS idx_patch_comments_state ON patch_comments(state);
CREATE INDEX IF NOT EXISTS idx_patch_comments_file_line ON patch_comments(message_id, file_path, line_no);

CREATE INDEX IF NOT EXISTS idx_patch_series_drafts_key ON patch_series_drafts(series_key);
CREATE INDEX IF NOT EXISTS idx_patch_series_drafts_status ON patch_series_drafts(status);
CREATE INDEX IF NOT EXISTS idx_patch_series_items_draft_msg_id ON patch_series_items(draft_msg_id);
CREATE INDEX IF NOT EXISTS idx_patch_series_items_rfc_msgid ON patch_series_items(rfc_message_id);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    message_id UNINDEXED,
    subject,
    from_addr,
    body_plain,
    content='messages',
    content_rowid='id'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, message_id, subject, from_addr, body_plain)
  VALUES (new.id, new.message_id, new.subject, new.from_addr, new.body_plain);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, message_id, subject, from_addr, body_plain)
  VALUES('delete', old.id, old.message_id, old.subject, old.from_addr, old.body_plain);
END;

CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, message_id, subject, from_addr, body_plain)
  VALUES('delete', old.id, old.message_id, old.subject, old.from_addr, old.body_plain);
  INSERT INTO messages_fts(rowid, message_id, subject, from_addr, body_plain)
  VALUES (new.id, new.message_id, new.subject, new.from_addr, new.body_plain);
END;
```

#### **Safe Migration Ordering (Rule 2)**
When initializing the database (`db.InitDB()`):
1. Check if table `messages` exists via `SELECT 1 FROM sqlite_master WHERE type='table' AND name='messages'`.
2. If it exists, execute `ALTER TABLE messages ADD COLUMN ...` for missing columns (`imap_uid`, `flags`, `review_commit_id`, `has_notes`, `is_replied`) **before** running index declarations.
3. Check for legacy single-column `UNIQUE(message_id)` constraint and migrate to composite `UNIQUE(folder_id, message_id)` via temporary table migration.
4. Execute `SCHEMA_SQL` to guarantee all indexes and triggers are in place.
5. Seed standard mailboxes: `b4-imports`, `Drafts`, `TODO`, `Sent`, `Trash`, `AI-reviews`, migrating deprecated `Outbox` to `TODO`.

### **4.2 Selective IMAP Poller (`internal/imap`)**
* Connects via SSL/TLS (default port 993).
* Iterates only across mailboxes with `sync_enabled = 1`.
* Executes incremental fetch via `UID SEARCH UID {last_synced_uid + 1}:*`.
* Supports two-tier synchronization:
  1. Header Summary Mode: fetches `RFC822.HEADER` and flags (`\Seen`, `\Answered`, color flags).
  2. Full Sync Mode: fetches full RFC822 bodies on demand.

### **4.2.1 Gmail OAuth 2.0 + REST API Provider (`internal/gmail`, Multi-Provider Coordinator)**
* **Multi-Provider Routing (`service.MultiProviderCoordinator`)**:
  * `[imap].enabled` (default `true`) and `[gmail].enabled` (default `false`) may operate independently or concurrently inside the same daemon. `InitBaseRuntime` invokes `Config.ValidateMailSyncConfig()` to guarantee disjoint local folder ownership between `[imap].sync_folders` and `[gmail].sync_labels`, reject duplicate local/remote mappings, prevent `tag_label_prefix` collisions, and block reserved system or virtual folder names.
  * Each folder in SQLite records `sync_provider` (`"imap"` or `"gmail"`), and Gmail-backed folders track `gmail_label_id` and `gmail_history_id`. `MultiProviderCoordinator` routes background polling (`Start`), manual full-folder syncs (`SyncFullFolder`), progress/cancellation (`GetSyncStatus`, `CancelFolderSync`), on-demand body hydration (`HydrateRemoteMessage`), read/tag updates (`MarkMessageReadMsg`, `UpdateMessageCustomTagsMsg`), and remote trashing (`TrashRemoteMessage`) to the owning backend.
  * `[gmail].sync_labels` supports both plain label names (e.g., `"lkml/trace"`) and `"LocalFolder=GmailLabel"` alias mappings (e.g., `"Gmail-INBOX=INBOX"`) via `ParseGmailSyncLabels`, allowing IMAP and Gmail accounts to synchronize their respective inboxes concurrently without folder name collisions.
  * **Outbound Transport (`service.MailSender` / `service.VerifiedMessageIDSender`)**: When `[gmail].enabled = true` and `[gmail].use_for_send = true`, `BuildDaemonRuntime` selects `gmail.Sender` (`users.messages.send`) instead of `smtp.Client` (and `Config.EffectiveSenderEmail()` falls back from unset or default `FromEmail` to `[gmail].email`). `gmail.Sender` resolves `gmail_thread_id` from local SQLite thread references, fetches server metadata after send to record any Gmail-rewritten `Message-ID`, and updates follow-up patch series `In-Reply-To`/`References` headers (`UpdatePatchSeriesItemRFCMessageID` + `replaceRootThreadHeaders`) so threads remain intact.

* **Configuration (`[imap]` & `[gmail]` in `config.toml`)**:
  ```toml
  [imap]
  enabled = true
  # ...

  [gmail]
  enabled = true
  use_for_send = true
  email = "dev@example.com"
  credentials_file = "~/.config/undined/gmail_credentials.json"
  sync_labels = ["Gmail-INBOX=INBOX", "lkml/trace"]
  tag_label_prefix = "undine/"
  poll_interval_seconds = 60
  timeout_seconds = 30.0
  ```
  * Inline `client_id` / `client_secret` / `client_secret_cmd` may be used instead of `credentials_file` if preferred; `client_secret` is automatically redacted as `"[REDACTED]"` in `undined config show`.

* **Google Cloud Console Setup & CLI Authentication**:
  1. In Google Cloud Console, enable the **Gmail API** (`gmail.googleapis.com`) for your project.
  2. Configure the **OAuth consent screen** and add the `https://www.googleapis.com/auth/gmail.modify` scope (which covers label synchronization, message modification/trashing, raw download, and `users.messages.send`).
     * **7-Day Refresh Token Expiration Notice**: While an OAuth consent screen remains in **"Testing"** publishing status for an external user type, Google expires issued refresh tokens after **7 days**, requiring periodic re-authentication. To avoid weekly re-logins, either publish the app to **"In Production"** (for personal/external use, or select **"Internal"** for Google Workspace organizations).
  3. Under **Credentials → Create Credentials → OAuth client ID**, choose **Desktop app** (`installed` JSON), download the client JSON to `~/.config/undined/gmail_credentials.json` (`chmod 0600`), and point `[gmail].credentials_file` to it.
  4. Authenticate via CLI or Web UI:
     * `undined auth gmail login` (supports `--no-browser` for headless/SSH callback URL pasting, `--port`, `--timeout`, `-C`/`--config`) runs an Authorization Code + PKCE (`S256`) flow with a `127.0.0.1` loopback listener and persists tokens atomically (`0600`) to `<data_dir>/gmail_oauth_token.json`.
     * `undined auth gmail status [--verify]` inspects local token state and optionally validates/refreshes the access token.
     * `undined auth gmail logout [--no-revoke]` revokes the remote token and removes the local token file.
     * The Web UI also exposes **Authenticate Gmail** / **Re-authenticate Gmail** / **Logout** controls backed by `/api/auth/gmail/{status,start,logout}` and live `auth.gmail_updated` SSE updates.

* **Sync, Hydration, Trash & Bidirectional Tag Semantics**:
  * **Header Summary Bootstrap & `users.history.list`**: New Gmail folders bootstrap via `users.messages.list` (`includeSpamTrash=false`) and parallel metadata fetches; subsequent cycles query `users.history.list` from the lowest folder `gmail_history_id`. On HTTP `404` (`ErrHistoryExpired`), `reconcileExpiredHistory` reconciles all missing and removed messages against the full label listing before advancing `gmail_history_id`.
  * **Verbatim `format=raw` Hydration**: Opening an uncached message calls `GetMessageRaw` (`format=raw`), decoding the raw RFC 5322 bytes directly into Maildir and SQLite without stripping `\t` tabs or normalizing non-ASCII bytes—preserving `is_corrupted` detection for SideDiff integrity.
  * **Trash Soft-Delete**: Deleting a Gmail-backed message calls `users.messages.trash` first (`TrashMessage`) and purges all Gmail-synced SQLite/Maildir copies while leaving local-only folders (`TODO`, `b4-imports`, `Drafts`, `Sent`, `AI-reviews`) intact.
  * **Bidirectional Color Tag Sync**: `LabelRegistry` maps Undine color tags (`$cl_1`..`$cl_10`, `$label1`..`$label5`, custom `[tags]`) to Gmail user labels `<tag_label_prefix><Tag>` (default `undine/<Tag>`), mapping hex colors onto Gmail's official label palette (`MapToLabelColor`) on label creation and draining `--mcp-stdio` `imap_sync_queue` entries via `ListPendingGmailSyncQueueAfter`.

### **4.3 b4 & Git Integration (`internal/lkml/b4`)**
* Detects missing parent threads by inspecting `In-Reply-To` and `References`.
* Executes `b4 mbox -o - "<cleaned_msgid>"` to fetch entire series from lore.kernel.org.
* Parses mbox stream in-memory and indexes emails directly into `b4-imports`.
* Executes `b4 am` or `git am` to apply patches onto target repositories and records `review_commit_id`.

### **4.4 Diff Parser & Quote Merger (`internal/lkml/patch`, `internal/lkml/quote`)**
* **Diff Parser**: Parses unified diffs into files, hunks, and horizontally aligned paired rows (`left` pre-image, `right` post-image) for SideDiff rendering.
* **Quote Merger**: Follows LKML etiquette:
  1. Inserts `On {date}, {author} <{email}> wrote:`.
  2. Retains 2–3 lines of context around lines with review notes.
  3. Omits unannotated hunks and files entirely.
  4. Prefixes original lines with `> `.
  5. Inserts reviewer notes without indentation, flanked by blank lines.
  6. Appends `.signature` at the end.

### **4.5 Strict Plain-Text SMTP (`internal/smtp`)**
* Enforces strict plaintext delivery:
  * `Content-Type: text/plain; charset=utf-8`
  * `Content-Transfer-Encoding: 8bit`
  * `X-Mailer: UndineD 0.1`
* Preserves tabs and trailing spaces with strict LF line endings.
* Updates parent message in SQLite to `is_replied = 1` and sets `\Answered` flag upon dispatch.

### **4.6 Patchwork Client (`internal/patchwork`)**
* Integrates with `patchwork.kernel.org` via REST API v1.4.
* Syncs delegated patches into the local `TODO` mailbox.
* Supports partial updates (`PATCH /api/patchwork/patches/{id}`) preserving `null` values to unassign fields (Rule 4).

### **4.7 AI Review Runner (`internal/lkml/review`)**
* Spawns `agy --print` (or custom review command) in the background.
* Enforces single-review concurrency lock.
* Persists final report message into `AI-reviews` mailbox with links to original patch.

---

## **5. Multi-User Security & IPC Hardening (`internal/security`)**

1. **POSIX 0600 Secret Token**:
   * Generates a 256-bit cryptographically secure token (`crypto/rand`).
   * Writes to `$XDG_DATA_HOME/undined/auth_token` with mode `0600`.
2. **DNS Rebinding Defense**:
   * Validates `Host` header against `127.0.0.1:<port>` and `localhost:<port>`. Mismatches receive HTTP 403 Forbidden.
3. **CSRF Origin Defense**:
   * On mutating methods (`POST`, `PUT`, `DELETE`, `PATCH`), validates `Origin` or `Referer` against local origin.
4. **Session Cookie & Bearer Token**:
   * Browser bootstrap via `GET /?token=<secret>` sets `HttpOnly; SameSite=Strict` cookie `undine_session`.
   * CLI / MCP clients authenticate via `Authorization: Bearer <secret>`.

---

## **6. Model Context Protocol (MCP) Server (`internal/mcp`)**

Exposes 23 JSON-RPC 2.0 tool entries (18 core tools plus backward-compatible aliases) matching the `undine-mcp-review` skill, strictly enforcing **Zero-SMTP-Transmission**, **Zero-Deletion / Zero-Move**, and **Local-Cache-Only** (no on-demand IMAP `FETCH`) safety boundaries:
1. `list_recent_emails` (supports `offset`, `exclude_from` with `"self"`, `has_tags`, `without_tags`, `is_patch`; returns `tags`, `thread_id`)
2. `list_threads` (series/thread-level aggregation, cursor pagination, `exclude_from`, `patches_only`, `has_tags`, `without_tags`, `sort`)
3. `search_emails` (supports `folder`, `has_tags`, `without_tags`; returns `folder_name`, `tags`)
4. `get_email` (alias: `get_message`; supports `include_diff`, returns `tags`, `body_hydrated`, `trailers`, `diffstat`)
5. `get_thread_context` (supports `include_diff`, `deduplicate`, returns `tags`, `folders`, `folder_ids`, `body_hydrated`)
6. `update_email_tags` (RFC 3501 keyword tag add/remove/replace, `scope=message|thread`, cross-folder sync, `folder` guard, `dry_run`, SQLite `imap_sync_queue`, SSE `email_tags_updated`)
7. `list_tags` (configured color labels and custom tags with optional folder counts)
8. `get_user_identity` (configured `display_name`, `primary_email`, `aliases` without secrets)
9. `import_patch_series_b4`
10. `write_draft_message` (aliases: `write_draft`, `save_draft`)
11. `create_review_draft`
12. `create_mail_draft`
13. `stage_patch_series`
14. `export_thread_mbox`
15. `get_patchwork_patch_info`
16. `list_my_delegated_patches`
17. `update_patchwork_patch`
18. `post_review_comment` (aliases: `post_diff_comment`, `add_diff_comment`)

* **Transports**:
  * **STDIO Mode**: `undined --mcp-stdio`. Standard input/output reserved strictly for JSON-RPC 2.0; logs written to file.
  * **SSE Mode**: HTTP server on port 8081 (`/sse` and `/messages`) protected by Bearer token and Host validation.
* **Access Logging**:
  * Formatted to `~/.cache/undined/undined.log`:
    `YYYY-MM-DD HH:MM:SS [INFO] [undine.mcp] MCP access: <TOOL>(<ARGS>) -> <OUTCOME> (<METRICS>) [<DURATION>ms]`
