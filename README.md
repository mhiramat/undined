# UndineD (Golang Edition)

**A Modern, Plaintext-Strict MUA Daemon & Review Workstation for Linux Kernel Development**  
*Single Static Binary · Selective IMAP & Gmail OAuth 2.0 Sync · Side-by-Side Diff · b4 Integration · Model Context Protocol (MCP)*

---

## 1. Overview & Architecture

**UndineD** is a headless email daemon and web workstation tailored specifically for Linux kernel maintainers and contributors. Inspired by the classic Sylpheed email client, it adheres strictly to Linux kernel mailing list (LKML) conventions: **strict plain-text UTF-8**, real tab retention (`tab-size: 8`), zero HTML, and automated inline review quote generation.

```
                    +------------------------------------+
                    |  Web Browser Interface (:8080)     |
                    |  (Sylpheed 3-Pane + Side-by-Side)  |
                    +-----------------+------------------+
                                      | HTTP REST / SSE
                                      v
+------------------+       +---------------------+       +-------------------+
| AI Review Agents | <---> |   UndineD Daemon    | <---> | lore.kernel.org   |
| (via MCP STDIO)  |       |   (bin/undined)     |       | (b4 mbox / git am)|
+------------------+       +----------+----------+       +-------------------+
                                      |
         +----------------------------+----+-----------------------+
         |                                 |                       |
         v                                 v                       v
+-----------------------+       +---------------------+    +-----------------+
| Mail Sync Backends    |       | Outbound Transport  |    | patchwork.kernel|
| - IMAP (Selective)    |       | - SMTP (StrictPlain)|    | (REST API v1.4) |
| - Gmail REST v1 (PKCE)|       | - Gmail users.send  |    +-----------------+
+-----------------------+       +---------------------+
```

### Core Design Principles
* **Strict Plain-Text LKML Delivery**: Guarantees pure 8-bit UTF-8 plain-text, exact tab character retention (`\t`), no line wrapping, no `multipart/alternative`, and injects the canonical `X-Mailer: UndineD 0.1` header (both over SMTP and raw Gmail API `users.messages.send`).
* **Multi-Provider Selective Sync (IMAP & Gmail OAuth 2.0)**: Background polling supports `[imap]` (lightweight `BODY.PEEK[HEADER.FIELDS]` summaries), `[gmail]` (`users.history.list` incremental sync via OAuth 2.0 PKCE + REST API v1), or both concurrently with disjoint folder ownership. Full message bodies are hydrated on demand (`format=raw` verbatim RFC 5322 fetch for Gmail).
* **On-Demand Hydration via b4**: Solitary kernel replies or patch series are dynamically completed from [lore.kernel.org](https://lore.kernel.org) via `b4 mbox`.
* **Model Context Protocol (MCP) Native**: Embedded JSON-RPC 2.0 server allowing AI coding assistants (such as Antigravity and Gemini CLI) to search archives, retrieve thread trees, review patches, and post inline comments.
* **Drop-in Compatibility**: Reads and writes identical Maildir directories, SQLite schemas (`undine.db` with FTS5), and `config.toml` configuration files.

---

## 2. Prerequisites & System Requirements

* **Operating System**: Linux (x86_64 or aarch64; Debian, Ubuntu, Fedora, Arch, etc.)
* **Go Compiler**: Go 1.27 or newer (tested on Go 1.27.3)
* **C Toolchain**: `gcc` / `build-essential` (required for CGO SQLite FTS5 compilation)
* **Kernel & Git Utilities**:
  * `git` (2.25+)
  * `b4` (0.14+ recommended, for lore.kernel.org patch fetching)
* **Terminal Editor (Optional)**: `foot`, `alacritty`, `nvim`, `vim`, `emacsclient` (for external reply editing)
* **Password Helpers (Optional)**: `pass`, `secret-tool`, or `gpg`

### Installing Prerequisites

#### Debian / Ubuntu:
```bash
sudo apt update
sudo apt install -y build-essential git b4
# Ensure Go 1.27+ is installed. If apt provides an older version,
# install the official Go binary from https://go.dev/dl/ or via snap:
# sudo snap install go --classic
```

#### Fedora / RHEL:
```bash
sudo dnf install -y gcc git b4 golang
# Ensure 'go version' >= 1.27
```

#### Arch Linux:
```bash
sudo pacman -S go base-devel git b4
```

### Key Go Dependencies
Managed automatically via `go.mod`:
* `github.com/go-chi/chi/v5` (v5.5.0) — Lightweight HTTP REST router
* `github.com/mattn/go-sqlite3` (v1.14.52) — SQLite3 engine with FTS5 virtual tables
* `github.com/jhillyerd/enmime` (v1.3.0) — MIME email parsing and attachment decoding
* `github.com/emersion/go-imap` (v1.2.1) — IMAP4rev1 client for selective synchronization
* `github.com/pelletier/go-toml/v2` (v2.4.3) — Strict TOML v1.0 configuration loader

---

## 3. Installation & Building

### 3.1 Clone Repository
```bash
git clone https://github.com/mhiramat/undined.git
cd undined
```

### 3.2 Build Standalone Binary
Build using the included [`Makefile`](Makefile) (automatically compiles with the required SQLite FTS5 build tag):
```bash
make build
```
The compiled binary will be placed at `bin/undined`.

To verify the build:
```bash
./bin/undined --version
# Output: UndineD 0.1.0
```

### 3.3 Run Test Suite
Verify that all unit and integration tests pass:
```bash
make test
```

### 3.4 Optional: Install to System PATH
```bash
# Install to user local bin
mkdir -p ~/.local/bin
cp bin/undined ~/.local/bin/

# Or install system-wide
sudo install -m 755 bin/undined /usr/local/bin/
```

---

## 4. Configuration (`config.toml`)

UndineD follows the **XDG Base Directory Specification**:
* **Configuration File**: `~/.config/undined/config.toml` (or custom path via `--config <path>`)
* **Gmail OAuth Client Credentials (Optional)**: `~/.config/undined/gmail_credentials.json` (`0600` regular file)
* **Local Data & Maildir**: `~/.local/share/undined/`
* **Log File**: `~/.cache/undined/undined.log`
* **Auth Token**: `~/.local/share/undined/auth_token` (auto-generated POSIX `0600`)
* **Gmail OAuth Token Store**: `~/.local/share/undined/gmail_oauth_token.json` (auto-managed POSIX `0600`)
* **PID File**: `~/.local/share/undined/undined.pid` (auto-managed for daemon control)

---

### 4.1 Managing Configuration with `undined config`

UndineD provides a built-in `undined config` CLI tool to inspect, edit, and validate configuration safely without risking syntax errors or displaying obsolete settings.

#### 1. Show Active Configuration (`undined config show`)
Displays all active configuration settings grouped by section. Any setting that has not been explicitly configured is shown with its default value preceded by a `#` comment symbol. Plaintext secrets (`imap.password`, `gmail.client_secret`, `smtp.password`, `patchwork.token`) are automatically masked as `"[REDACTED]"`:

```bash
undined config show
# or simply:
undined config
```

Example output:
```toml
# Configuration: ~/.config/undined/config.toml

[general]
host = "127.0.0.1"
port = 8080
# debug = false
data_dir = "~/.local/share/undined"
maildir_path = "~/.local/share/undined/maildir"
db_path = "~/.local/share/undined/undined.db"
editor_cmd = "foot -e nvim +{line} {file}"
reply_use_external_editor = false
kernel_git_dir = "~/linux"
# composer_window_mode = "modal"
# allow_external_fonts = false
# allowed_hosts = []
# allowed_origins = []
# browser_cmd = ""
log_file = "~/.cache/undined/undined.log"
log_level = "info"
# pid_file = "~/.local/share/undined/undined.pid"

[imap]
enabled = true
host = "imap.example.com"
port = 993
use_ssl = true
verify_cert = true
# ca_cert_path = ""
username = "dev@example.com"
# password = ""
password_cmd = "pass show mail/dev"
sync_folders = ["INBOX", "LKML", "Sent"]
poll_interval_seconds = 60

[gmail]
# enabled = false
# use_for_send = false
# email = ""
# credentials_file = "~/.config/undined/gmail_credentials.json"
# client_id = ""
# client_secret = ""
# client_secret_cmd = ""
# sync_labels = []
# tag_label_prefix = "undine/"
# poll_interval_seconds = 60
# timeout_seconds = 30.0

[smtp]
host = "smtp.example.com"
port = 587
use_ssl = false
use_starttls = true
# use_smtputf8 = false
verify_cert = true
username = "dev@example.com"
# password = ""
password_cmd = "pass show mail/dev"
from_name = "Kernel Developer"
from_email = "dev@example.com"
signature_file = "~/.signature"
content_type = "text/plain; charset=utf-8"
transfer_encoding = "8bit"

[lkml]
b4_cmd = "b4"
lore_url = "https://lore.kernel.org/all"
auto_hydrate_missing_parents = false

[review]
command = "agy --print --model=flash"
# wrapper_script = ""
# prompt_file = ""

[patchwork]
enabled = true
url = "https://patchwork.kernel.org"
api_version = "1.4"
username = "dev"
# token = ""
token_cmd = "pass show api/patchwork.kernel.org"
todo_states = ["new", "under-review"]
delegate-users = ["dev", "reviewer"]

[translate]
# enabled = false
# url = "http://127.0.0.1:8787"
# start_cmd = ""
# stop_cmd = ""
# startup_timeout_seconds = 60.0
# idle_timeout_seconds = 0
# source_lang = "en"
# target_lang = "ja"
# style = "default"
# max_tokens = 2048
# timeout_seconds = 180.0
```

#### 2. Edit Configuration Interactively (`undined config edit`)
Opens the active configuration file in your `$EDITOR` (or `$VISUAL`, defaulting to `nano`/`vim`). If the file does not yet exist, an initial template is created automatically with secure `0600` permissions.

Crucially, **TOML syntax is validated before changes are saved**: if a syntax error is introduced, `undined config edit` warns you and offers to re-open the editor, preventing accidental corruption of daemon settings.

```bash
undined config edit
```

#### 3. Query Specific Settings (`undined config get`)
Fetch the effective value of a single configuration key:

```bash
# Query Patchwork delegate users
undined config get patchwork.delegate-users

# Query SMTP From email
undined config get smtp.from_email

# Shorthand dot notation is also accepted directly:
undined config general.editor_cmd
```

#### 4. Update Specific Settings (`undined config set`)
Safely update or add a configuration key while preserving comments and existing formatting:

```bash
# Set external editor command
undined config set general.editor_cmd 'foot -e nvim +{line} {file}'

# Update Patchwork delegate users list
undined config set patchwork.delegate-users '["dev", "reviewer"]'

# Set IMAP poll interval
undined config set imap.poll_interval_seconds 120

# Allow a ChromeOS Crostini VM hostname for automatic port forwarding
undined config set general.allowed_hosts penguin.linux.test

# Optional: opt in to loading JetBrains Mono from Google Fonts (default: false)
undined config set general.allow_external_fonts true
```

#### 5. Show Configuration File Path (`undined config path`)
Print the absolute path to the active configuration file:

```bash
undined config path
# Output: ~/.config/undined/config.toml
```

#### 6. Custom Configuration File
To inspect or edit an alternate configuration file, pass `-C` or `--config`:

```bash
undined config -C /path/to/custom-config.toml show
undined config -C /path/to/custom-config.toml edit
undined config -C /path/to/custom-config.toml set smtp.from_name "Kernel Developer"
```

---

### 4.2 Configuration File Reference (`config.toml`)

Create `~/.config/undined/config.toml` based on [`config.toml.example`](config.toml.example) (or edit it directly with `undined config edit`):

```toml
[general]
host = "127.0.0.1"
port = 8080
maildir_path = "~/.local/share/undined/maildir"
db_path = "~/.local/share/undined/undined.db"
log_file = "~/.cache/undined/undined.log"
log_level = "info"
# Optional: load JetBrains Mono from Google Fonts instead of local monospace fonts (default: false)
# allow_external_fonts = false
# Optional: extra trusted Host headers for VM auto-forwarding (e.g. ChromeOS Crostini) or proxies
# allowed_hosts = ["penguin.linux.test"]
# Optional: extra trusted Origins (e.g. an HTTPS reverse proxy)
# allowed_origins = ["https://undine.example.internal"]

[imap]
enabled = true
host = "imap.example.com"
port = 993
username = "dev@example.com"
# Retrieve password dynamically via CLI command or raw password:
password_cmd = "pass show mail/dev"
use_ssl = true
verify_cert = true
poll_interval_seconds = 60
sync_folders = ["INBOX", "LKML", "Sent"]

[gmail]
enabled = false
use_for_send = false
email = "dev@example.com"
credentials_file = "~/.config/undined/gmail_credentials.json"
sync_labels = []
tag_label_prefix = "undine/"
poll_interval_seconds = 60
timeout_seconds = 30.0

[smtp]
host = "smtp.example.com"
port = 587
username = "dev@example.com"
password_cmd = "pass show mail/dev"
from_name = "Kernel Developer"
from_email = "dev@example.com"
use_starttls = true
signature_file = "~/.signature"

[lkml]
b4_cmd = "b4"
git_cmd = "git"
target_git_repo = "~/linux"
# External terminal editor launcher command (optional):
editor_cmd = "foot -e nvim +{line} {file}"
reply_use_external_editor = false

[review]
command = "agy --print --model=flash"
auto_review = false

[patchwork]
url = "https://patchwork.kernel.org"
api_version = "1.4"
token_cmd = "pass show api/patchwork.kernel.org"
todo_states = ["new", "under-review"]

[translate]
# Disabled by default; set to true to show the 🌐 Translate button in the Web UI
enabled = false
url = "http://127.0.0.1:8787"
# Optional: auto-start command when 🌐 Translate is clicked and the server is not running
# start_cmd = "local-jp-translate serve"
# Optional: stop command for daemonized servers (e.g. systemd); empty stops the managed child PGID
# stop_cmd = ""
# startup_timeout_seconds = 60.0
# Optional: stop an auto-started server after N idle seconds (0 disables idle auto-stop)
# idle_timeout_seconds = 600
source_lang = "en"
target_lang = "ja"
style = "default"

# Optional: customize built-in color tags ($cl_1..$cl_10, $label1..$label5) or add custom tags
[tags]
"$cl_1" = { tag = "P1-Urgent", color = "#FF7B72" }
"$cl_2" = { tag = "P2-High",   color = "#FFA657" }
"$cl_3" = { tag = "P3-Normal", color = "#3FB950" }
"$cl_4" = { tag = "Needs-Ack", color = "#79C0FF" }
```

---

### 4.3 Setting Up Gmail OAuth 2.0 & REST API Integration

UndineD supports synchronizing Gmail accounts natively over the **Gmail REST API v1** using standard **Web OAuth 2.0 (Authorization Code + PKCE `S256`)** instead of IMAP App Passwords or legacy XOAUTH2 IMAP access. You can run Gmail alone (`[imap] enabled = false`) or simultaneously alongside another IMAP account (`[imap] enabled = true` + `[gmail] enabled = true`).

#### 1. Google Cloud Console Setup
1. Create or open a project in the [Google Cloud Console](https://console.cloud.google.com/) and enable the **Gmail API** (`gmail.googleapis.com`).
2. Configure the **OAuth consent screen**:
   * Select **Internal** (Google Workspace) or **External** (personal Gmail).
   * Add the scope `https://www.googleapis.com/auth/gmail.modify` (required for selective label synchronization, verbatim raw message download, Trash move on delete, bidirectional color tag labels, and optional outbound `users.messages.send`).
   * Add your Gmail address under **Test users** while in Testing status (or publish the app to **In production** — see [Important Caveats](#4-important-caveats--operational-notes) below regarding the 7-day refresh token expiration).
3. Go to **Credentials → Create Credentials → OAuth client ID**:
   * Choose Application type: **Desktop app** (critical: produces an `installed` OAuth client supporting dynamic `http://127.0.0.1:<port>/oauth2/callback` loopback redirects).
   * Download the JSON file and save it as a regular file with strict permissions:
     ```bash
     mkdir -p ~/.config/undined
     mv ~/Downloads/client_secret_*.json ~/.config/undined/gmail_credentials.json
     chmod 600 ~/.config/undined/gmail_credentials.json
     ```
   * Alternatively, instead of `credentials_file`, configure `client_id` together with `client_secret_cmd` (or `client_secret`) directly under `[gmail]`.

#### 2. Sample Configuration Patterns (`config.toml`)

* **Pattern A — Gmail REST Only (Sync + Gmail API Outbound Send)**:
  ```toml
  [imap]
  enabled = false

  [gmail]
  enabled = true
  use_for_send = true
  email = "dev@example.com"
  credentials_file = "~/.config/undined/gmail_credentials.json"
  sync_labels = ["INBOX", "lkml/trace"]
  tag_label_prefix = "undine/"
  poll_interval_seconds = 60
  timeout_seconds = 30.0
  ```

* **Pattern B — Dual-Provider Mode (IMAP + Gmail Concurrently)**:
  Keep `[imap]` enabled for a corporate/kernel IMAP server while syncing selected Gmail labels simultaneously. Use `"LocalFolder=GmailLabel"` alias syntax whenever local folder names would otherwise collide (such as `INBOX`):
  ```toml
  [imap]
  enabled = true
  host = "imap.example.com"
  port = 993
  username = "dev@example.com"
  password_cmd = "pass show mail/dev"
  sync_folders = ["INBOX", "LKML"]
  poll_interval_seconds = 60

  [gmail]
  enabled = true
  # Keep SMTP for primary [imap]/[smtp] sending, or set true to send via Gmail API
  use_for_send = false
  email = "dev@example.com"
  credentials_file = "~/.config/undined/gmail_credentials.json"
  # Alias remote Gmail "INBOX" to local "Gmail-INBOX" so it does not collide with [imap] "INBOX"
  sync_labels = ["Gmail-INBOX=INBOX", "lkml/bpf"]
  tag_label_prefix = "undine/"
  poll_interval_seconds = 60
  timeout_seconds = 30.0
  ```

#### 3. OAuth 2.0 PKCE Initialization & Management (CLI & Web UI)

1. **Initialize from CLI (Desktop Browser)**:
   ```bash
   ./bin/undined auth gmail login
   # Verify token status and test access token refresh:
   ./bin/undined auth gmail status --verify
   ```
   This starts a one-time `127.0.0.1` loopback listener, opens Google's OAuth 2.0 consent page with PKCE (`S256`) and cryptographic `state` validation, and writes the token atomically (`0600`) to `~/.local/share/undined/gmail_oauth_token.json`.

2. **Initialize in Headless / Remote SSH Environments (`--no-browser`)**:
   ```bash
   ./bin/undined auth gmail login --no-browser
   ```
   Open the printed authorization URL in a local browser, complete sign-in, and when the browser redirects to `http://127.0.0.1:<port>/oauth2/callback?code=...&state=...` (even if localhost fails to connect remotely), copy the full redirected URL from the browser address bar and paste it into the terminal prompt.
   * Useful flags: `--port <port>` (pin a fixed loopback port instead of ephemeral `0`), `--timeout <duration>` (default `3m`), and `-C, --config <path>`.

3. **Check Status or Revoke / Sign Out via CLI**:
   ```bash
   # Show local token state without network calls (pass --verify to validate/refresh live)
   ./bin/undined auth gmail status
   ./bin/undined auth gmail status --verify

   # Revoke OAuth token remotely and remove local gmail_oauth_token.json
   ./bin/undined auth gmail logout
   # Or delete only the local token file without remote revocation:
   ./bin/undined auth gmail logout --no-revoke
   ```

4. **Re-Authenticate & Monitor Status in the Web UI**:
   When `[gmail].enabled = true`, the **Mailboxes (`☰`)** sidebar dropdown displays live authentication status (`Authenticated`, `Re-auth required`, `Authorizing...`, `Unauthenticated`, `Unconfigured`) driven by `/api/auth/gmail/*` and live `auth.gmail_updated` SSE events, along with **🔑 Authenticate Gmail** / **🔄 Re-authenticate Gmail** and **🔒 Sign out Gmail** actions. If browser popups are blocked, a fallback authorization link appears directly in the sidebar.

#### 4. Important Caveats & Operational Notes

* **Google OAuth "Testing" App 7-Day Refresh Token Expiration**: External Google Cloud OAuth apps left in **"Testing"** publishing status automatically expire refresh tokens after **7 days**, transitioning UndineD into `Re-auth required` (`needs_reauth`) weekly. For personal or Workspace accounts, set publishing status to **In production** (or **Internal** on Google Workspace) to obtain long-lived refresh tokens.
* **Must Use a "Desktop app" OAuth Client ID**: Loopback login uses ephemeral `http://127.0.0.1:<port>/oauth2/callback` redirect URIs. Google rejects unregistered ephemeral ports (`redirect_uri_mismatch`) on **"Web application"** clients, which breaks Web UI authentication and default `login` unless you fix the port with `--port` on CLI. Always create a **Desktop app** client ID.
* **Folder & Label Disjointness Rules**: When both `[imap]` and `[gmail]` are enabled, local folder names in `[imap].sync_folders` and `[gmail].sync_labels` cannot overlap case-insensitively (use `"LocalFolder=GmailLabel"` aliases such as `"Gmail-INBOX=INBOX"`). Reserved system/virtual names (`Drafts`, `Sent`, `Trash`, `TODO`, `b4-imports`, `AI-reviews`, `Outbox`, `Replies to Me`) and labels starting with `tag_label_prefix` are rejected at startup by `ValidateMailSyncConfig()`.
* **Delete Moves to Gmail Trash (No Re-Sync Loop)**: Deleting a Gmail-synced message in UndineD moves the remote message to **Gmail Trash** (`users.messages.trash`) and removes Gmail-synced folder copies locally so deleted messages do not immediately reappear on the next poll. Local copies in `TODO`, `b4-imports`, `Drafts`, `Sent`, or `AI-reviews` are left intact.
* **Bidirectional Color Tag Mapping (`tag_label_prefix`)**: Undine color tags (`$cl_1`..`$cl_10`, `$label1`..`$label5`, custom `[tags]`) sync bidirectionally with Gmail user labels named `<tag_label_prefix><Tag>` (default `undine/<Tag>`), mapping hex colors onto Gmail's palette on creation. Do not configure normal mail folders under the `undine/` prefix.
* **Regular Files Only (`O_NOFOLLOW`) & `0600` Permissions**: For security against symlink attacks, UndineD rejects symlinks for both `credentials_file` (1 MiB limit) and `gmail_oauth_token.json`, enforces `0600` on managed token files, and blocks AI agents from attaching OAuth files or credentials via MCP.
* **Outbound Gmail API Send (`use_for_send = true`)**: Builds strict 8-bit plain-text RFC 5322 messages preserving `\t` tabs verbatim (`users.messages.send`). Note that Gmail enforces sending as the authenticated account address (or a verified Gmail *"Send mail as"* alias); if Gmail rewrites the `Message-ID` on send, UndineD retrieves the server-assigned header and updates follow-up `In-Reply-To`/`References` headers across staged patch series items automatically.

---

## 5. Usage & Workflows

### 5.1 Launching the Daemon & Web Workstation

#### Background Daemon Mode (Recommended)
To run UndineD detached from your terminal:
```bash
./bin/undined --daemon
# or shorthand:
./bin/undined -d
```
On startup, UndineD displays the necessary connection parameters and PID details, writes the PID file (`~/.local/share/undined/undined.pid`), and detaches from the terminal:

```
=================================================================
 Starting Project UndineD (Linux Kernel MUA Daemon & Web UI)
=================================================================
🚀 Web UI running at:    http://127.0.0.1:8080/?token=404dfcf8f602... (Token authentication required)
🤖 MCP Server tool:      undined --mcp-stdio
🔑 Auth Token file:      ~/.local/share/undined/auth_token
🔑 Authentication Token: 404dfcf8f602b9e672f23fc8e64c20f1...
📝 Log file:             ~/.cache/undined/undined.log
📌 PID file:             ~/.local/share/undined/undined.pid (PID: 12345)
=================================================================
Daemon started in background. To terminate, run: undined --quit
```

#### Stopping the Daemon
To cleanly terminate a running UndineD instance:
```bash
./bin/undined --quit
# or shorthand:
./bin/undined -q
```
This reads the PID file, signals the process with `SIGTERM` for graceful shutdown, verifies process exit, and cleans up the PID file.

#### Foreground Mode
To run UndineD directly in the foreground attached to your current terminal session:
```bash
./bin/undined
```
Press `Ctrl+C` or send `SIGTERM` to stop gracefully.

Open the Web UI URL in your browser to access the Sylpheed-style 3-pane review interface.

#### Standalone Desktop App Mode (`--open-app`)
To launch UndineD directly into a dedicated, chromeless desktop application window (no browser tabs or address bar) without manual token entry:
```bash
# Foreground server + standalone app window
./bin/undined --open-app

# Or background daemon + standalone app window
./bin/undined --daemon --open-app

# Override browser executable explicitly (or set [general] browser_cmd in config.toml)
./bin/undined --open-app --browser chromium
```

**Security & Window Isolation**:
- `--open-app` never places the persistent `auth_token` in `/proc/<pid>/cmdline`. Instead, UndineD mints an in-memory **256-bit single-use bootstrap token** (30s TTL) and opens `http://127.0.0.1:<port>/?bootstrap=<nonce>`. On first visit, the token is atomically consumed, exchanged for the `HttpOnly; SameSite=Strict` session cookie, and any replay returns `401 Unauthorized`.
- Chromium-family browsers (`google-chrome`, `google-chrome-stable`, `chromium`, `chromium-browser`, `brave-browser`, `microsoft-edge`, `microsoft-edge-stable`) are launched with an isolated profile (`--user-data-dir=<data_dir>/browser-profile`, `--no-first-run`, `--no-default-browser-check`), `--app=<url>`, `--class=chrome-127.0.0.1__-Default`, and `CHROME_DESKTOP=undined.desktop` so desktop docks bind the running window to the UndineD launcher icon; if none are found, UndineD falls back to `xdg-open`.
- Clicking the desktop launcher (`--daemon --open-app`) while UndineD is already running reads the `0600` `auth_token`, requests a fresh single-use nonce via Bearer-authenticated `POST /api/auth/bootstrap`, and opens a new app window without starting a duplicate daemon.

#### Linux Desktop Entry & Application Icon Installation
UndineD includes a Freedesktop launcher template ([`desktop/undined.desktop`](desktop/undined.desktop)), PWA Web Manifest (`/manifest.webmanifest`), and an automated installer ([`scripts/install_desktop.sh`](scripts/install_desktop.sh)) that installs `frontend/icon.png` (512x512) and `frontend/favicon.svg` (scalable) as `Icon=undined` with `StartupWMClass=chrome-127.0.0.1__-Default` (override via `--wm-class <cls>` if using a custom bind host):
```bash
# Build UndineD and install .desktop entry + icons to ~/.local/share
make build && make install-desktop

# Explicitly pin Google Chrome for Chromium --app launch
./scripts/install_desktop.sh --browser google-chrome

# Remove the installed .desktop entry and application icons
make uninstall-desktop
```
Right-clicking the UndineD desktop launcher icon provides a **Quit UndineD Daemon** action (`undined --quit`).

#### Remote Access via SSH & VM Port Forwarding
UndineD enforces strict DNS-rebinding (`Host` header) and CSRF (`Origin` / `Referer` + `Sec-Fetch-Site` + JSON `Content-Type`) protections while supporting common remote tunneling workflows:

- **SSH Local Port Forwarding (Zero Configuration)**:
  Forward any local port to the remote UndineD loopback port:
  ```bash
  ssh -L 18080:127.0.0.1:8080 <remote-host>
  ```
  Then open `http://127.0.0.1:18080` (or `http://localhost:18080`) in your local browser. Because UndineD validates that `Origin`/`Referer` matches the validated `Host` header (`scheme://host:port`) together with `Sec-Fetch-Site: same-origin`, arbitrary forwarded local ports work out of the box while cross-port localhost CSRF (e.g., from another local app on `:3000`) remains blocked.
- **ChromeOS VM (Crostini) Automatic Port Forwarding & Custom Hostnames**:
  When accessing UndineD via an auto-forwarded VM hostname such as `penguin.linux.test`, explicitly trust that hostname in `[general] allowed_hosts` (and restart `undined`):
  ```bash
  undined config set general.allowed_hosts penguin.linux.test
  ```
  ```toml
  [general]
  allowed_hosts = ["penguin.linux.test"]
  ```
  Once registered, any automatically assigned port on `penguin.linux.test` is permitted for same-origin requests. Wildcard entries (such as `*` or `*.example.com`) are rejected.
- **HTTPS Reverse Proxy**:
  If terminating TLS in front of UndineD, add both the proxy hostname and external HTTPS origin:
  ```toml
  [general]
  allowed_hosts = ["undine.example.internal"]
  allowed_origins = ["https://undine.example.internal"]
  ```
- **API & Font Security Defaults**:
  - REST API endpoints (`/api/*`) accept only `Authorization: Bearer <token>` or the `HttpOnly; SameSite=Strict` session cookie (`?token=` is restricted to the `/` login bootstrap redirect).
  - External Google Fonts loading is disabled by default (`[general] allow_external_fonts = false`) so the Web UI runs with zero external network requests under a self-hosted Content Security Policy. To opt in to loading `JetBrains Mono` from Google Fonts, set `undined config set general.allow_external_fonts true`.

#### Command-Line Flags
| Flag | Shorthand | Description | Default |
|---|---|---|---|
| `--daemon` | `-d` | Run UndineD as a background daemon detached from terminal | `false` |
| `--quit` | `-q` | Terminate running UndineD daemon instance | `false` |
| `--pid-file <path>` | | Path to PID file (overrides config) | `~/.local/share/undined/undined.pid` |
| `--config <path>` | `-C <path>` | Path to TOML configuration file | `~/.config/undined/config.toml` |
| `--config-path` | | Output active configuration file path and exit | |
| `--show-config` | | Print active configuration file and exit | |
| `--config-get <key>` | | Print value of a config setting (`section.key`) and exit | |
| `--config-set <key>=<val>` | | Update a setting in `config.toml` and exit | |
| `--config-edit` | `--edit-config` | Open `config.toml` in `$EDITOR` with syntax validation | |
| `--host <host>` | | Host interface to bind Web UI | `127.0.0.1` (or from config) |
| `--port <port>` | `-p <port>` | Port number to bind Web UI | `8080` (or from config) |
| `--open-app` | | Automatically open Web UI in a standalone Chromium `--app` window (uses a single-use bootstrap token) | `false` |
| `--browser <cmd>` | | Browser executable or path for `--open-app` (overrides `[general] browser_cmd`) | `""` (auto-detect) |
| `--mcp-stdio` | | Run in MCP JSON-RPC 2.0 STDIO mode | `false` |
| `--log-level <lvl>` | | Log level (`debug`, `info`, `warning`, `error`) | `info` |
| `--renew-token` | | Renew authentication token (generates a new token and overwrites auth_token file) | `false` |
| `--no-server` | | Do not start the HTTP server (useful with `--renew-token` to rotate token and exit) | `false` |
| `--version` | `-v` | Output version and exit | |
| `--help` | `-h` | Display usage options | |

#### Configuration Management (`undined config`)
UndineD provides built-in subcommands to inspect, edit, and validate configuration directly from the terminal (see [Section 4.1](#41-managing-configuration-with-undined-config) for complete details):
```bash
# Display active configuration grouped by section with defaults
undined config show

# Open config.toml in $EDITOR with automatic syntax validation
undined config edit

# Query or update specific settings
undined config get patchwork.delegate-users
undined config set patchwork.delegate-users '["dev", "reviewer"]'
undined config set general.editor_cmd 'foot -e nvim +{line} {file}'

# Display path of active config.toml
undined config path
```

*(Traditional flag syntax `--show-config`, `--config-get`, `--config-set`, and `--config-edit` is also supported).*

#### Gmail OAuth 2.0 CLI Subcommands (`undined auth gmail`)
Manage Gmail OAuth 2.0 PKCE credentials and tokens from the terminal (see [Section 4.3](#43-setting-up-gmail-oauth-20--rest-api-integration) for Google Cloud Console setup and caveats):
```bash
# Authorize Gmail access via local browser loopback PKCE flow (supports -C/--config, --port, --timeout)
undined auth gmail login

# Headless / remote SSH login (prints URL and reads redirected callback URL from stdin)
undined auth gmail login --no-browser

# Inspect stored OAuth token status (use --verify to validate and test refresh)
undined auth gmail status
undined auth gmail status --verify

# Revoke remote token and remove local ~/.local/share/undined/gmail_oauth_token.json (or keep remote with --no-revoke)
undined auth gmail logout
```

#### Renewing Authentication Token
To rotate your authentication token:
- **Renew and start daemon**:
  ```bash
  ./bin/undined --renew-token
  ```
  Generates a new cryptographically secure 256-bit token, updates `auth_token`, and starts the Web UI server with the new token.
- **Renew and exit immediately** (without starting the server or binding ports):
  ```bash
  ./bin/undined --renew-token --no-server
  ```

---

### 5.2 Model Context Protocol (MCP) Server for AI Review Agents

UndineD natively speaks the **Model Context Protocol (MCP)** over STDIO, allowing AI review agents (like Antigravity or Gemini CLI) to interact directly with your Linux kernel mail archive.

#### Registering with Antigravity (`agy`):
```bash
agy mcp add undine ./bin/undined --mcp-stdio
```

#### Available MCP Tools:
| Tool Name | Parameters | Description |
|---|---|---|
| `list_folders` | *(none)* | List all local mailboxes and virtual folders (including `Replies to Me`) with unread and total counts from local SQLite. |
| `list_recent_emails` | `folder`, `limit`, `offset`, `exclude_from`, `has_tags`, `without_tags`, `is_patch` | List recent email summaries with pagination, sender/tag/patch filters, `tags`, and `thread_id` (supports `"Replies to Me"`). |
| `list_threads` | `folder`, `limit`, `cursor`, `exclude_from`, `patches_only`, `has_tags`, `without_tags`, `sort` | Aggregate folder emails into threads/patch series (or focused subtrees in `"Replies to Me"`) with cursor pagination and triage metadata. |
| `search_emails` | `query`, `limit`, `folder`, `has_tags`, `without_tags` | Full-text search emails using SQLite FTS5 with folder/tag filtering, `folder_name`, and `tags` (supports `"Replies to Me"`). |
| `get_email` (`get_message`) | `message_id`, `include_diff` | Retrieve locally cached email metadata, `tags`, `body_hydrated`, `trailers`, `diffstat`, attachments, and body (no IMAP fetch). |
| `get_thread_context` | `message_id`, `include_diff`, `deduplicate` | Retrieve locally cached thread hierarchy with optional diff stripping and cross-folder deduplication. |
| `update_email_tags` | `message_ids`, `add_tags`, `remove_tags`, `replace_tags`, `scope`, `folder`, `dry_run` | Add, remove, or replace RFC 3501 keyword tags across messages/threads with cross-folder sync, `imap_sync_queue`, and SSE updates. |
| `list_tags` | `folder` | List configured color labels and known custom tags with optional per-folder counts (supports `"Replies to Me"`). |
| `get_user_identity` | *(none)* | Return configured user `display_name`, `primary_email`, and `aliases` (no secrets). |
| `import_patch_series_b4` | `message_id_or_url` | Download thread from lore.kernel.org via `b4` into Maildir. |
| `export_thread_mbox` | `message_id`, `output_path`, `patches_only` | Export a local thread/series as a `git am`-ready mbox with collected review trailers. |
| `write_draft_message` (`write_draft`, `save_draft`) | `body`, `in_reply_to`, `to`, `cc`, `subject`, `inline_notes`, `attachments` | Stage a reply or standalone draft (with optional attachments) into Maildir `Drafts`. |
| `create_review_draft` | `target_message_id`, `general_feedback`, `inline_notes`, `attachments` | Build an LKML quoted review email in Maildir `Drafts`. |
| `create_mail_draft` | `to`, `cc`, `subject`, `body`, `in_reply_to`, `references`, `extra_headers`, `tags` | Stage a standalone strict 8-bit plain-text draft (e.g. Pull Request) into Maildir `Drafts`. |
| `stage_patch_series` | `series_key`, `to`, `cc`, `messages`, `replace_existing`, ... | Stage a threaded `0/N..N/N` patch series draft queue into Maildir `Drafts` and SQLite. |
| `get_patchwork_patch_info` | `message_id` | Query patchwork.kernel.org for CI checks and delegation. |
| `list_my_delegated_patches` | `state`, `project`, `limit` | List patches assigned to maintainer on Patchwork. |
| `update_patchwork_patch` | `patch_id`, `state`, `delegate_to_me` | Update patch review state or self-delegate. |
| `post_review_comment` | `message_id`, `target`, `comment`, `side` | Post inline review note at `FILE:LINE` onto patch diff. |
| `post_diff_comment` | `...` | Alias for `post_review_comment`. |
| `add_diff_comment` | `...` | Alias for `post_review_comment`. |

*MCP tools strictly enforce **Zero-SMTP-Transmission**, **Zero-Deletion / Zero-Move**, and **Local-Cache-Only** (no on-demand IMAP `FETCH`) invariants. All MCP tool calls write structured audit logs to `~/.cache/undined/undined.log`.*

---

### 5.3 Review Workflows

1. **Browsing, Virtual `Replies to Me` & Thread Navigation**:
   * Select **Replies to Me** at the top of the folder pane to focus exclusively on subtrees where others replied to your own emails or patch items across IMAP folders, `b4-imports`, and `TODO` (with `Sent` parent fallback and non-destructive read/tag/reply workflow).
   * Navigate message summaries with keyboard shortcuts `j` (down) and `k` (up).
   * Search message bodies and subjects with SQLite FTS5 using `/`, or filter the current folder with `tag:<name>`, `from:<author>`, `is:unread`, or `is:patch`.
2. **Multi-Tag Prioritization & Cross-Folder Sync**:
   * Attach multiple custom color tags to any email via the **🏷️ Tag** menu or keyboard shortcuts `1`–`9` (toggles `$cl_1`..`$cl_9` on/off; press `0` to clear all tags).
   * Click the **Tag** column header in `TODO` (or any folder) to sort patches by tag priority rank (`$cl_1`..`$cl_10`, `$label1`..`$label5`, custom tags), keeping untagged messages below tagged ones.
   * Tags automatically synchronize across folders (`TODO`, `INBOX`, `b4-imports`) for copies sharing the same `Message-ID`.
   * Hold `Ctrl+Click` (or `Meta+Click`) on rows in the message list to enter multi-selection mode and bulk-tag (**🏷️ Tag them**) or bulk-delete (**🗑️ Trash them**) messages.
3. **Side-by-Side Patch Review & Applying Patches**:
   * Patch emails (including patches with `base-commit:` trailers) automatically render in dual-column pre-image and post-image diff view.
   * Hover over any line number in the diff gutter and click `+` to open an inline review note.
   * Click **Apply Patch with git am** to apply the patch or series to your local kernel tree; when a `base-commit:` trailer is present, the base commit input is pre-populated automatically.
4. **One-Click Draft Merging**:
   * Click **Reply** or press `r` to aggregate inline notes into standard LKML quoted plain text with 2–3 lines of context (auto-wrapped at 75 columns with undo/redo support).
   * Edit using the built-in tab-preserving editor or launch your external `$EDITOR` via `Ctrl+E`.
5. **Patchwork Synchronization**:
   * View CI check results directly in the email header drawer.
   * Update patch state (e.g. *Under Review*, *Accepted*, *Changes Requested*) or click `👤 Delegate to Me`.
6. **Local Email Reflow & Translation**:
   * When enabled (`[translate] enabled = true`), click **🌐 Translate (JA)** in the message viewer toolbar to unwrap 80-column hard-wrapped lines and `>` quoted replies into natural sentences and translate them locally in batched paragraphs via `local-jp-translate`.

---

### 5.4 Setting Up Local Email Translation (`local-jp-translate`)

UndineD includes a **🌐 Translate** button in the message viewer that formats hard-wrapped (~80-column) LKML emails and quoted replies (`>`, `>>`) into natural sentences and translates them offline using [**`local-jp-translate`**](https://github.com/marvelousu/local-jp-translate) (a local loopback HTTP translation server powered by `llama.cpp` and `plamo-2-translate` / `plamo-3-translate` GGUF models).

For architectural details on the 80-column reflow parser, quote-depth preservation, and chunking, see [`docs/DESIGN-LOCAL-TRANSLATE.md`](docs/DESIGN-LOCAL-TRANSLATE.md).

#### 1. Install and Start `local-jp-translate`
Follow the [`local-jp-translate` repository instructions](https://github.com/marvelousu/local-jp-translate) to install and start the local translation server on `127.0.0.1:8787`:

```bash
# Clone and start local-jp-translate (default port: 127.0.0.1:8787)
git clone https://github.com/marvelousu/local-jp-translate.git
cd local-jp-translate
# Start the server (see local-jp-translate README for model setup)
./local-jp-translate
```

Verify that the translation server is running and ready:
```bash
curl -s http://127.0.0.1:8787/ready
# Expected output: {"ready":true,"model":"..."}
```

> **Note**: You do **not** need to pass `--cors-origin` to `local-jp-translate`, because UndineD proxies translation requests server-to-server (`POST /api/messages/{id}/translate` -> `http://127.0.0.1:8787/translate`). If `local-jp-translate` is not running when you click **🌐 Translate**, UndineD either auto-starts it (when `[translate].start_cmd` is configured) or displays an error toast notifying you to start the server.

#### 2. Enable Translation in Configuration
Translation is **disabled by default** (`translate.enabled = false`), and the **🌐 Translate** button is hidden in the Web UI until enabled. Enable it in `config.toml` (`[translate] enabled = true`) or via `undined config set`:

```bash
# Enable the translation feature (shows the 🌐 Translate button in the Web UI)
undined config set translate.enabled true

# Optional: change target language (default: "ja"; e.g., "ja", "de", "fr", "zh-hans", "ko")
undined config set translate.target_lang ja

# Optional: change Japanese translation style (default: "default"; "default", "polite", or "plain")
undined config set translate.style polite

# Optional: use a custom local-jp-translate URL/port (default: "http://127.0.0.1:8787")
undined config set translate.url "http://127.0.0.1:8787"
```

#### 3. Optional: On-Demand Auto-Start & Idle Auto-Stop
Because local LLM translation backends consume GPU VRAM / RAM while resident, you can configure UndineD to start the server on demand only when you click **🌐 Translate** and stop it automatically after an idle period:

```toml
[translate]
enabled = true
url = "http://127.0.0.1:8787"
# Command (or wrapper script) executed if the server at `url` is not yet running.
# Supports both foreground commands and daemonizing launchers (e.g., systemd or a background script).
start_cmd = "local-jp-translate serve"
# Optional stop command (recommended when `start_cmd` starts an external service such as systemd).
# When empty, UndineD terminates the managed foreground child process group directly.
# stop_cmd = "systemctl --user stop local-jp-translate"
# Maximum seconds to wait for `url` to respond and finish loading the model (default: 60.0)
startup_timeout_seconds = 60.0
# Automatically stop an auto-started server after N idle seconds (0 disables idle auto-stop)
idle_timeout_seconds = 600
```

Or via `undined config set`:
```bash
undined config set translate.start_cmd "local-jp-translate serve"
undined config set translate.startup_timeout_seconds 60.0
undined config set translate.idle_timeout_seconds 600
# Optional (for daemonized services like systemd):
# undined config set translate.stop_cmd "systemctl --user stop local-jp-translate"
```

* **Foreground & daemonizing commands**: `start_cmd` is executed directly without `/bin/sh` (respecting quotes and `~/` paths). Both long-running foreground processes and daemonizing commands that exit `0` immediately are supported as long as `url` becomes ready within `startup_timeout_seconds`.
* **Safe lifecycle management**: Pre-existing servers started manually outside UndineD are never stopped by idle timeout or UndineD shutdown. For servers started by UndineD, the idle timer pauses while translations are running, stops the server after `idle_timeout_seconds` of inactivity, and cleans up automatically when `undined` exits.

---

## 6. Development & Testing

```bash
# Clean build artifacts
make clean

# Compile binary
make build

# Run all test suites
make test

# Run daemon directly
make run
```

---

## 7. License

Project UndineD is licensed under the **Apache License 2.0**. See `LICENSE` for details.
