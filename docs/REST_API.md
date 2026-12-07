# UndineD Backend REST Interface Specification

This document provides a comprehensive technical specification of the REST API exposed by the **UndineD** daemon (`backend/app.py`).

Interactive Swagger UI documentation is available at `/docs` (e.g., `http://127.0.0.1:8080/docs`) and raw OpenAPI v3 schemas are served at `/openapi.json`.

---

## 1. Architectural Overview & Security Model

The UndineD backend is implemented with **FastAPI** / **Uvicorn** and strictly enforces local-first multi-layered security (Section 8 of `DESIGN.md`):

1. **Layer 1: Secret Filesystem Token**
   - On daemon startup, a 256-bit entropy token is generated and written to `~/.local/share/undined/auth_token` with strict POSIX `0600` permissions.
   - Persistent application logs strictly record only the SHA-256 fingerprint of the token.
2. **Layer 2: Authentication Handshake**
   - Every request to `/api/*` requires a valid authentication token provided via one of:
     - `Authorization: Bearer <token>` header
     - Session cookie: `undine_session=<token>` (HTTPOnly, SameSite=Strict)
     - Query parameter: `?token=<token>` (used for initial browser bootstrap)
3. **Layer 3: Host Header & DNS Rebinding Defense**
   - Incoming `Host` headers must strictly match allowed local interfaces (`127.0.0.1:<port>`, `localhost:<port>`, `127.0.0.1`, `localhost`).
4. **Layer 4: CSRF Origin Protection**
   - Mutation requests (`POST`, `PUT`, `DELETE`, `PATCH`) must originate from trusted local origins (`http://127.0.0.1:<port>`, `http://localhost:<port>`).

---

## 2. Authentication & Web UI Endpoints

### `GET /`
Serves the single-page application frontend (`index.html`) or redirects to bootstrap session cookies.

- **Query Parameters**:
  - `token` (optional, string): Persistent authentication token for manual browser bootstrap.
  - `bootstrap` (optional, string): Short-lived (30s TTL) single-use bootstrap nonce issued for `--open-app` desktop window launches.
- **Behavior**:
  - If a valid `token` or unconsumed/unexpired `bootstrap` nonce is supplied in the query string, atomically consumes `bootstrap` (when used), responds with HTTP 302 redirecting to `/` and sets the `undine_session` cookie (`HttpOnly; SameSite=Strict; Path=/`).
  - If `bootstrap` is expired, replayed, or invalid, responds immediately with HTTP 401 without falling back to any existing cookie.
  - If an authenticated session cookie is present, serves `frontend/index.html`.
  - Otherwise, responds with HTTP 401 rendering the terminal-themed login HTML page.

### `GET /manifest.webmanifest`
Serves the unauthenticated PWA Web App Manifest (`application/manifest+json`) referencing `/icon.png` (512x512) and `/favicon.svg` for standalone desktop window integration.

### `POST /api/auth/bootstrap`
Mints a fresh short-lived, single-use bootstrap token (`30s` TTL) so a secondary `--open-app` invocation can open an authenticated browser window against an already-running daemon without exposing the persistent `auth_token` on the browser command line.

- **Authentication**: Requires **explicit** `Authorization: Bearer <auth_token>` header (cookie-only requests are rejected with `401 Unauthorized`).
- **Response Headers**: `Cache-Control: no-store`
- **Response (`200 OK`)**:
  ```json
  {
    "bootstrap_token": "0123456789abcdef...",
    "ttl_seconds": 30
  }
  ```

### `GET /login`
Renders the terminal-themed authentication HTML login page.

### `POST /login`
Authenticates a user via web form or JSON payload.

- **Content-Type**: `application/x-www-form-urlencoded` or `application/json`
- **Request Body**:
  ```json
  {
    "token": "3e3d242c3ab1870f5c68dcdbf6d138a1b09ac39f6a60fa19e49796dd999ecf5e"
  }
  ```
- **Responses**:
  - `302 Found`: Valid token; redirects to `/` with `Set-Cookie: undine_session=<token>; HttpOnly; SameSite=Strict; Path=/`.
  - `401 Unauthorized`: Invalid token; re-renders login form with error notification.

### `GET /api/auth/gmail/status`
Returns the current non-secret Gmail OAuth 2.0 configuration and authentication status snapshot without executing `client_secret_cmd` or leaking tokens/secrets.

- **Response Headers**: `Cache-Control: no-store`
- **Response (`200 OK`)**:
  ```json
  {
    "enabled": true,
    "use_for_send": true,
    "configured_email": "dev@example.com",
    "sync_labels": ["Gmail-INBOX=INBOX", "lkml/trace"],
    "has_credentials": true,
    "auth_state": "authenticated",
    "authenticated_email": "dev@example.com",
    "expires_at": "2026-12-08T01:54:00Z",
    "last_error": ""
  }
  ```
- **Fields**:
  - `auth_state` (string): One of `"disabled"`, `"unconfigured"`, `"auth_in_progress"`, `"needs_reauth"`, `"authenticated"`, or `"unauthenticated"`.
  - `expires_at` (string, optional): RFC 3339 access token expiry timestamp (omitted when unset).
  - `last_error` (string): Most recent sanitized OAuth failure message (secret query parameters such as `code`, `state`, `code_verifier`, `access_token`, `refresh_token`, `client_secret`, and `token` are redacted).

### `POST /api/auth/gmail/start`
Starts an asynchronous single-flight OAuth 2.0 Authorization Code + PKCE (`S256`) loopback authorization session on `127.0.0.1` for the Web UI.

- **CSRF & Header Requirements**: Requires valid `Host`, `Origin`/`Referer` validation, and either `Authorization: Bearer <token>` or session cookie authentication with `Content-Type: application/json` (`415 Unsupported Media Type` if missing on cookie-authenticated `POST`).
- **Response Headers**: `Cache-Control: no-store`
- **Request Body** (optional JSON object):
  ```json
  {}
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "ok",
    "auth_url": "https://accounts.google.com/o/oauth2/v2/auth?...",
    "expires_in_sec": 300
  }
  ```
- **Behavior & Errors**:
  - The client opens `auth_url` in a browser tab/window. Upon loopback callback completion (or timeout/error), the daemon updates the `0600` token store, triggers immediate Gmail sync on success, and emits `auth.gmail_updated` over SSE.
  - `400 Bad Request`: Invalid JSON payload, Gmail disabled, or OAuth client credentials not configured/unresolvable.
  - `503 Service Unavailable`: Server is shutting down (`OAuthSessionManager` closed).

### `POST /api/auth/gmail/logout`
Cancels any active Gmail OAuth flow, best-effort revokes the stored refresh/access token remotely, deletes the local `gmail_oauth_token.json` file, clears poller re-authentication backoff, and emits `auth.gmail_updated` over SSE.

- **CSRF & Header Requirements**: Same as `POST /api/auth/gmail/start` (`Content-Type: application/json` required for cookie-authenticated `POST`).
- **Response Headers**: `Cache-Control: no-store`
- **Request Body** (optional JSON object):
  ```json
  {
    "no_revoke": false
  }
  ```
  - `no_revoke` (optional, boolean, default `false`): When `true`, skips remote Google token revocation and only deletes the local token file.
- **Response (`200 OK`)**: Updated `GmailAuthStatus` JSON snapshot (identical schema to `GET /api/auth/gmail/status`).

---

## 3. Server-Sent Events (SSE) Stream

### `GET /api/events`
Real-time SSE notification stream broadcasting state invalidations to web clients.

- **Authentication**: Requires session cookie (`undine_session`) or `Authorization: Bearer <token>` header.
- **Request Headers**:
  - `Last-Event-ID` (optional, string): Sequence ID of the last processed event. If provided, the server replays missed events cached in its 128-event ring buffer. If the client has fallen behind the buffer, the server emits `system.resync_required`.
- **Query Parameters**:
  - `last_event_id` (optional, string): Alternative to `Last-Event-ID` header.
- **Response Headers**:
  - `Content-Type: text/event-stream`
  - `Cache-Control: no-cache`
  - `Connection: keep-alive`
  - `X-Accel-Buffering: no`
- **Wire Format & Comments**:
  - Initial connection frame: `: connected\n\n`
  - Periodic heartbeat (every 30 seconds): `: heartbeat\n\n`
  - Standard event frame:
    ```
    id: 42
    event: review.comment_added
    data: {"message_id":"<patch@kernel.org>","comment_id":10,"file":"main.c","line_no":12,"author":"Kernel Developer"}

    ```
- **Event Catalog**:
  - `mail.sync_completed`: Emitted when IMAP sync finishes indexing new messages.
    ```json
    { "folder": "INBOX", "new_count": 3, "timestamp": 1793264400 }
    ```
  - `thread.hydrated`: Emitted when `b4 mbox` import finishes downloading a patch series.
    ```json
    { "root_message_id": "<cover@kernel.org>", "imported_count": 5, "timestamp": 1793264400 }
    ```
  - `review.comment_added`: Emitted when inline comments or notes are added or discarded.
    ```json
    { "message_id": "<patch@kernel.org>", "comment_id": 10, "file": "main.c", "line_no": 12, "author": "Kernel Developer" }
    ```
  - `patch.applied`: Emitted when `git am` patch application completes.
    ```json
    { "message_id": "<patch@kernel.org>", "target_repo": "/linux", "branch": "review-patch", "success": true, "error": "" }
    ```
  - `draft.created` / `draft.updated`: Emitted when a composer draft is saved.
    ```json
    { "draft_id": 15, "subject": "Re: [PATCH] fix", "recipient": "dev@example.com" }
    ```
  - `series_draft_updated`: Emitted when a patch series draft queue is staged, updated, or discarded.
    ```json
    { "series_id": "ser_...", "series_key": "topic/fprobe-cleanup:v2", "message_count": 4, "status": "draft" }
    ```
  - `series_send_progress`: Emitted during human-initiated sequential SMTP transmission of a patch series (`sending`, `sent`, `paused`, `failed`).
    ```json
    { "series_id": "ser_...", "seq_index": 1, "status": "sent", "sent_count": 2, "total_count": 4 }
    ```
  - `message.updated`: Emitted when flags, tags, or read/replied status change.
    ```json
    { "message_id": "<patch@kernel.org>", "folder": "INBOX", "is_read": true, "tag": "$cl_1" }
    ```
  - `system.resync_required`: Emitted when client ring buffer overflows or database was modified externally.
    ```json
    { "reason": "missed_events" }
    ```

---

## 4. Mailbox / Folder Endpoints

### `GET /api/folders`
Lists all mailboxes indexed in SQLite and Maildir storage, prepended by the dynamic **`Replies to Me`** virtual folder (`id: -1`, `is_virtual: true`). Remote folders include provider metadata (`sync_provider`, and for Gmail folders `gmail_label_id` and `gmail_history_id`, omitted when empty).

- **Response `200 OK`**:
  ```json
  [
    {
      "id": -1,
      "name": "Replies to Me",
      "last_synced_uid": 0,
      "sync_enabled": false,
      "is_imap": false,
      "is_virtual": true,
      "unread_count": 1,
      "total_count": 3
    },
    {
      "id": 1,
      "name": "INBOX",
      "sync_enabled": true,
      "is_imap": true,
      "sync_provider": "imap",
      "unread_count": 5,
      "total_count": 120
    },
    {
      "id": 2,
      "name": "Gmail-INBOX",
      "sync_enabled": true,
      "is_imap": false,
      "sync_provider": "gmail",
      "gmail_label_id": "INBOX",
      "gmail_history_id": "987654",
      "unread_count": 2,
      "total_count": 40
    },
    {
      "id": 3,
      "name": "TODO",
      "sync_enabled": false,
      "is_imap": false,
      "unread_count": 2,
      "total_count": 15
    },
    {
      "id": 4,
      "name": "b4-imports",
      "sync_enabled": false,
      "is_imap": false,
      "unread_count": 0,
      "total_count": 42
    },
    {
      "id": 5,
      "name": "AI-reviews",
      "sync_enabled": false,
      "is_imap": false,
      "unread_count": 1,
      "total_count": 8
    }
  ]
  ```

### `POST /api/folders/{folder_id}/sync-full`
Triggers an incremental/full summary download from IMAP for the designated mailbox without downloading full email bodies.

- **Path Parameters**:
  - `folder_id` (integer): Database ID of the folder.
- **Responses**:
  - `200 OK`:
    ```json
    {
      "status": "ok",
      "folder_id": 1,
      "folder_name": "kernel.org/dev",
      "synced_count": 34,
      "removed_count": 2
    }
    ```
  - `400 Bad Request`: Folder is not an IMAP account folder or IMAP is not configured.
  - `404 Not Found`: Folder does not exist.
  - `409 Conflict`: Sync is already in progress for this folder.

### `GET /api/folders/{folder_id}/sync-status`
Retrieves background sync progress for a mailbox.

- **Path Parameters**:
  - `folder_id` (integer): Database ID of the folder.
- **Response `200 OK`**:
  ```json
  {
    "is_syncing": true,
    "synced": 150,
    "total": 300,
    "status": "syncing"
  }
  ```

### `POST /api/folders/{folder_id}/sync-cancel`
Cancels an ongoing IMAP summary sync.

- **Response `200 OK`**:
  ```json
  {
    "status": "ok",
    "folder_id": 1,
    "cancelled": true
  }
  ```

---

## 5. Message Management Endpoints

### `GET /api/messages`
Lists message summaries with support for sorting, folder filtering (including virtual folder `folder_id=-1` for `Replies to Me`), and pagination.

- **Query Parameters**:
  - `folder_id` (optional, integer): Filter by folder ID (`-1` selects the virtual `Replies to Me` subtrees).
  - `limit` (optional, integer, $\ge 1$): Maximum messages to return.
  - `offset` (optional, integer, $\ge 0$, default `0`): Pagination offset.
  - `threaded` (optional, boolean, default `true`): Whether messages should be ordered for thread hierarchy.
  - `sort_by` (optional, string, default `"date"`): Sort key (`"date"`, `"subject"`, `"from"`, `"tag"`).
  - `sort_order` (optional, string, default `"desc"`): Sort direction (`"asc"`, `"desc"`).
- **Virtual Folder Notes (`folder_id=-1`)**: Each returned message retains its real `folder_id` / `folder_name`, includes `is_from_me` when authored by the configured user (or sourced from `Sent`), and guarantees non-null `tags` slices.
- **Response `200 OK`**:
  ```json
  [
    {
      "id": 101,
      "folder_id": 1,
      "folder_name": "INBOX",
      "message_id": "<20261015010203.12345-1-dev@kernel.org>",
      "subject": "[PATCH v2 1/2] tracing/probes: Fix symbol parsing",
      "from_name": "Kernel Developer",
      "from_addr": "dev@kernel.org",
      "to_addr": "linux-trace-kernel@vger.kernel.org",
      "date": "Wed, 15 Oct 2026 10:02:03 +0000",
      "epoch_timestamp": 1792058523,
      "in_reply_to": null,
      "is_read": 0,
      "is_replied": 0,
      "is_patch": 1,
      "review_commit_id": "4ac73dd24e3123cdcdb3e938dc7bd74be66a3f77",
      "tag_key": "$cl_1",
      "tag_name": "Review",
      "tag_color": "#f38ba8"
    }
  ]
  ```

### `GET /api/messages/{message_id_or_db_id}`
Retrieves full message details, including parsed RFC822 headers, unquoted plain-text body, parsed patch hunks, inline review comments, parent thread linking, and Patchwork / AI review associations.

- **Path Parameters**:
  - `message_id_or_db_id` (string or integer): Message database ID or RFC822 `Message-ID`.
- **Response `200 OK`**:
  ```json
  {
    "message": {
      "id": 101,
      "folder_id": 1,
      "message_id": "<20261015010203.12345-1-dev@kernel.org>",
      "subject": "[PATCH v2 1/2] tracing/probes: Fix symbol parsing",
      "from_name": "Kernel Developer",
      "from_addr": "dev@kernel.org",
      "to_addr": "linux-trace-kernel@vger.kernel.org",
      "cc_addr": "dev@kernel.org",
      "body_plain": "Commit message details...\n---\n diff --git a/kernel/trace/trace_probe.c...",
      "is_patch": 1,
      "is_read": 1,
      "is_replied": 0,
      "file_path": "/home/dev/.local/share/undined/maildir/INBOX/cur/1792058523.M123P456:2,S",
      "review_commit_id": "4ac73dd24e3123cdcdb3e938dc7bd74be66a3f77"
    },
    "comments": [
      {
        "id": 1,
        "message_id": "<20261015010203.12345-1-dev@kernel.org>",
        "file_path": "kernel/trace/trace_probe.c",
        "line_no": 45,
        "side": "new",
        "state": "draft",
        "author": "user",
        "text": "Check return value of kstrdup here."
      }
    ],
    "missing_parent": false,
    "parent_msgid": "<20261015010000.12300-1-dev@kernel.org>",
    "parent_info": {
      "id": 99,
      "subject": "[PATCH v2 0/2] tracing/probes: Cleanups",
      "folder_id": 1,
      "folder_name": "INBOX",
      "is_same_folder": true
    },
    "parsed_diff": {
      "is_patch": true,
      "files": [
        {
          "old_path": "kernel/trace/trace_probe.c",
          "new_path": "kernel/trace/trace_probe.c",
          "hunks": [
            {
              "old_start": 40,
              "old_lines": 10,
              "new_start": 40,
              "new_lines": 12,
              "header": "@@ -40,10 +40,12 @@ static int parse_probe_vars...",
              "lines": [
                {"type": "context", "old_no": 40, "new_no": 40, "text": " int ret;"},
                {"type": "add", "old_no": null, "new_no": 41, "text": "+    if (!var) return -EINVAL;"}
              ]
            }
          ]
        }
      ]
    },
    "raw_headers": "From: dev@kernel.org\nTo: linux-trace-kernel@vger.kernel.org\n...",
    "attachments": [
      {
        "index": 0,
        "filename": "0001-fix.patch",
        "content_type": "text/x-diff",
        "size": 3330
      }
    ],
    "lore_url": "https://lore.kernel.org/r/20261015010203.12345-1-dev@kernel.org",
    "reviewed_message": null
  }
  ```

### `GET /api/messages/{message_id_or_db_id}/attachments/{index}`
Downloads the specified MIME attachment decoded from its transfer encoding (Base64, Quoted-Printable, 7bit/8bit). Also accessible via `GET /api/messages/{message_id_or_db_id}/attachments/{index}/{filename}` for friendly browser saving and tools like `curl -OJ`.

- **Path Parameters**:
  - `message_id_or_db_id` (string or integer): Message database ID or RFC822 `Message-ID`.
  - `index` (integer, $\ge 0$): 0-based attachment index.
  - `filename` (optional, string): Friendly filename in path.
- **Headers Returned**:
  - `Content-Type`: MIME content type (e.g., `text/x-diff`, `application/pdf`, `image/png`).
  - `Content-Disposition`: `attachment; filename="<filename>"; filename*=UTF-8''<encoded>`
  - `Content-Length`: Size of the decoded attachment in bytes.
  - `X-Content-Type-Options`: `nosniff`
  - `Content-Security-Policy`: `default-src 'none'`
- **Responses**:
  - `200 OK`: Binary/text payload of the decoded attachment.
  - `400 Bad Request`: Invalid attachment index.
  - `404 Not Found`: Message or attachment index not found.

### `GET /api/messages/{message_id_or_db_id}/raw-header`
Retrieves the unparsed RFC822 email headers.

- **Response `200 OK`**:
  ```json
  {
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "raw_headers": "From: dev@kernel.org\nTo: linux-trace-kernel@vger.kernel.org\nSubject: ...\nDate: ..."
  }
  ```

### `GET /api/messages/{message_id_or_db_id}/mbox-path`
Resolves and verifies the current on-disk message/maildir file path. Hydrates missing files if necessary.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "file_path": "/home/dev/.local/share/undined/maildir/INBOX/cur/1792058523.M123P456:2,S"
  }
  ```

### `DELETE /api/messages/{message_id_or_db_id}`
Deletes a message from database indexing and Maildir storage. For Gmail-backed messages in synced (non-local-only) folders, the backend first moves the message to Trash via the Gmail REST API (`users.messages.trash`) and then deletes all Gmail-synced copies from SQLite and Maildir while leaving copies in local-only folders (`TODO`, `b4-imports`, `Drafts`, `Sent`, `AI-reviews`) intact.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "status": "ok",
    "id": 101,
    "deleted_id": 101,
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "message": "Message deleted successfully"
  }
  ```

### `POST /api/messages/{message_db_id}/read`
Updates the read/seen status (`\Seen` Maildir flag `S`).

- **Request Body**:
  ```json
  {
    "is_read": true
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "is_read": true,
    "file_path": "/home/dev/.local/share/undined/maildir/INBOX/cur/1792058523.M123P456:2,S"
  }
  ```

### `POST /api/messages/{message_db_id}/replied`
Updates the replied/answered status (`\Answered` Maildir flag `R`).

- **Request Body**:
  ```json
  {
    "is_replied": true
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "is_replied": true,
    "file_path": "/home/dev/.local/share/undined/maildir/INBOX/cur/1792058523.M123P456:2,RS"
  }
  ```

### `POST /api/messages/{message_db_id}/tag`
Applies or removes user-defined color/label tags (`$cl_1` – `$cl_9` or custom keyword flags), synchronizing with IMAP flags if applicable.

- **Request Body**:
  ```json
  {
    "tag": "$cl_1"
  }
  ```
  *(Pass `null` or `""` to clear the tag)*
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "message_id": 101,
    "flags": "$cl_1",
    "tag_key": "$cl_1",
    "tag_name": "Review",
    "tag_color": "#f38ba8"
  }
  ```

---

## 6. Inline Review Comments & Notes

### `GET /api/messages/{message_id_or_db_id}/comments`
Lists inline patch review comments for a message.

- **Query Parameters**:
  - `state` (optional, string): Filter by `"draft"` or `"submitted"`.
- **Response `200 OK`**:
  ```json
  {
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "comments": [
      {
        "id": 1,
        "message_id": "<20261015010203.12345-1-dev@kernel.org>",
        "file_path": "kernel/trace/trace_probe.c",
        "line_no": 45,
        "side": "new",
        "state": "draft",
        "author": "user",
        "text": "Need NULL check here.",
        "created_at": 1792059000
      }
    ]
  }
  ```

### `POST /api/messages/{message_id_or_db_id}/comments`
Creates or updates an inline review comment.

- **Request Body**:
  ```json
  {
    "file": "kernel/trace/trace_probe.c",
    "line_no": 45,
    "side": "new",
    "state": "draft",
    "author": "user",
    "text": "Need NULL check here.",
    "comment_id": null
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "comment": {
      "id": 1,
      "file_path": "kernel/trace/trace_probe.c",
      "line_no": 45,
      "side": "new",
      "state": "draft",
      "text": "Need NULL check here."
    }
  }
  ```

### `POST /api/messages/{message_id_or_db_id}/comments/discard`
Discards all draft comments for a message.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "discarded_count": 3
  }
  ```

### `DELETE /api/messages/{message_id_or_db_id}/comments/{comment_id}`
Deletes a specific comment by ID.

- **Response `200 OK`**:
  ```json
  {
    "success": true
  }
  ```

---

## 7. AI Review Automation Endpoints

Automates background code reviews using Google Antigravity (`agy --print`) or custom command runners. Reviews are queued and status is recorded in the `AI-reviews` folder as messages with status `Queued` or `In-progress`.

### `POST /api/review/trigger`
Triggers or queues a background AI review for a patch.

- **Request Body** (or query parameter `message_id`):
  ```json
  {
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "commit_id": "4ac73dd24e3123cdcdb3e938dc7bd74be66a3f77"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "status": "queued",
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "commit_id": "4ac73dd24e3123cdcdb3e938dc7bd74be66a3f77",
    "review_db_id": 205
  }
  ```
- **Errors**:
  - `400 Bad Request`: Missing message or commit reference.
  - `409 Conflict`: Review already in progress or queued for this patch.

### `GET /api/review/status`
Returns the status of the review worker and pending job queue.

- **Response `200 OK`**:
  ```json
  {
    "is_running": true,
    "active_message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "active_commit_id": "4ac73dd24e3123cdcdb3e938dc7bd74be66a3f77",
    "active_review_db_id": 205,
    "status": "in-progress",
    "error": null,
    "output": "Analyzing patch hunks...",
    "queue": [
      {
        "message_id": "<20261015020000.67890-1-dev@kernel.org>",
        "commit_id": "89b4fa2c3ab1",
        "status": "queued",
        "review_db_id": 206
      }
    ],
    "queue_length": 1
  }
  ```

### `POST /api/review/cancel`
Cancels a running or queued review job.

- **Request Body** (or query parameter `message_id`):
  ```json
  {
    "message_id": "<20261015010203.12345-1-dev@kernel.org>"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "cancelled": true
  }
  ```

---

## 8. Search & b4 Integration Endpoints

### `GET /api/search`
Searches indexed emails using SQLite Full-Text Search. Supports keyword prefixes (`from:`, `to:`, `subject:`, `body:`, `has:patch`, `is:unread`, `tag:`).

- **Query Parameters**:
  - `q` (string, required): Query string.
  - `limit` (integer, default `20`): Result limit.
- **Response `200 OK`**:
  ```json
  [
    {
      "id": 101,
      "subject": "[PATCH v2 1/2] tracing/probes: Fix symbol parsing",
      "from_name": "Kernel Developer",
      "from_addr": "dev@kernel.org",
      "date": "Wed, 15 Oct 2026 10:02:03 +0000"
    }
  ]
  ```

### `POST /api/threads/import-b4`
Fetches a complete patch series or thread from `lore.kernel.org` using `b4 mbox` and indexes messages into the `b4-imports` mailbox.

- **Request Body**:
  ```json
  {
    "message_id": "20261015010203.12345-1-dev@kernel.org"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "message_id": "20261015010203.12345-1-dev@kernel.org",
    "imported_count": 2,
    "indexed_ids": [101, 102]
  }
  ```

---

## 9. Git Patch Application Endpoints

### `POST /api/patch/apply`
Applies a patch series to the local git working tree via `git am -3`.

- **Request Body**:
  ```json
  {
    "message_id": "20261015010203.12345-1-dev@kernel.org",
    "target_git_repo": "~/ksrc/review",
    "branch_name": "undine-review/20261015010203",
    "base_commit": "HEAD"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "applied_commits": [
      {
        "commit_id": "4ac73dd24e3123cdcdb3e938dc7bd74be66a3f77",
        "subject": "tracing/probes: Fix symbol parsing",
        "message_id": "20261015010203.12345-1-dev@kernel.org"
      }
    ],
    "branch": "undine-review/20261015010203",
    "original_branch": "master",
    "head_before": "e3c1f13f5e48"
  }
  ```

### `POST /api/patch/apply/abort`
Aborts an in-progress patch application (`git am --abort`) and returns the git working tree to its original branch.

- **Request Body**:
  ```json
  {
    "target_git_repo": "~/ksrc/review",
    "original_branch": "master",
    "head_before": "e3c1f13f5e48"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "message": "Git am aborted and restored to master"
  }
  ```

---

## 10. Patchwork Integration (`patchwork.kernel.org`)

### `GET /api/patchwork/info`
Looks up a patch on Patchwork by `Message-ID`.

- **Query Parameters**:
  - `msgid` (string, required): Message-ID.
  - `refresh` (boolean, default `false`): Bypass cache and query live API.
- **Response `200 OK`**:
  ```json
  {
    "enabled": true,
    "found": true,
    "id": 1234567,
    "state": "under-review",
    "delegate": "dev",
    "is_delegated_to_me": true,
    "checks": {"total": 4, "success": 4, "warning": 0, "failure": 0},
    "series_id": 98765
  }
  ```

### `GET /api/patchwork/my-patches`
Lists patches delegated to the configured maintainer account.

- **Query Parameters**:
  - `state` (optional, string): Filter by state (`"new"`, `"under-review"`, `"queued"`).
  - `project` (optional, string): Filter by project name.
  - `limit` (optional, integer, default `50`).
- **Response `200 OK`**:
  ```json
  {
    "enabled": true,
    "my_username": "dev",
    "count": 1,
    "patches": [
      {
        "id": 1234567,
        "name": "[v2,1/2] tracing/probes: Fix symbol parsing",
        "state": "under-review",
        "delegate": {"username": "dev"},
        "msgid": "20261015010203.12345-1-dev@kernel.org"
      }
    ]
  }
  ```

### `POST /api/patchwork/sync-todo`
Synchronizes delegated patches from Patchwork into the local `TODO` mailbox.

- **Query Parameters / Request Body**:
  - `states` (optional, array of string or comma-separated string): Statuses to synchronize (defaults to configured `patchwork.todo_states` or `["new", "under-review"]`).
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "total_delegated": 25,
    "synced_count": 3,
    "removed_count": 1,
    "patches": [
      {
        "id": 1234567,
        "name": "[v2,1/2] tracing/probes: Fix symbol parsing",
        "msgid": "20261015010203.12345-1-dev@kernel.org",
        "db_id": 105
      }
    ]
  }
  ```

### `GET /api/patchwork/patches/{patch_id}`
Returns raw patch details from the Patchwork REST API v1.4.

### `GET /api/patchwork/patches/{patch_id}/checks`
Returns CI test results and static analyzer checks for a patch.

### `GET /api/patchwork/series/{series_id}`
Returns details for a patch series.

### `PATCH /api/patchwork/patches/{patch_id}`
Updates patch review state, delegate assignment, or commit reference.

- **Request Body**:
  ```json
  {
    "state": "accepted",
    "delegate": "dev",
    "commit_ref": "4ac73dd24e31"
  }
  ```
  *(Pass `delegate: null` to unassign a delegate)*
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "patch": {"id": 1234567, "state": "accepted", "delegate": "dev"}
  }
  ```

### `POST /api/patchwork/patches/{patch_id}/delegate-to-me`
Convenience endpoint to assign patch delegate to the maintainer.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "patch": {"id": 1234567, "delegate": "dev"},
    "message": "Patch #1234567 delegated to dev"
  }
  ```

### `GET /api/patchwork/projects`
Lists configured or available projects on the Patchwork instance.

---

## 11. Composer, Editor & SMTP Endpoints

### `POST /api/composer/preview-quote`
Merges inline diff review comments into the original email body using LKML quoting conventions (`>` quoting, comment indentation, signature).

- **Request Body**:
  ```json
  {
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "notes": [
      {
        "file": "kernel/trace/trace_probe.c",
        "line_no": 45,
        "side": "new",
        "text": "Check return value of kstrdup here."
      }
    ],
    "general_comment": "Thanks for the patch, looks mostly good with one note:"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "quote_text": "Thanks for the patch, looks mostly good with one note:\n\nOn Wed, 15 Oct 2026, Kernel Developer wrote:\n> @@ -40,10 +40,12 @@ static int parse_probe_vars...\n> +    if (!var) return -EINVAL;\nCheck return value of kstrdup here.\n\n-- \nKernel Maintainer <dev@kernel.org>",
    "body": "..."
  }
  ```

### `POST /api/composer/open-editor`
Generates a complete RFC822 reply draft with inline comments merged, writes it to a temporary file (`/tmp/undine-reply-*.eml`), and spawns the configured external editor command (`editor_cmd` or `terminal_cmd`).

- **Request Body**:
  ```json
  {
    "message_id": "<20261015010203.12345-1-dev@kernel.org>",
    "notes": [],
    "general_comment": null,
    "custom_to": "dev@kernel.org",
    "custom_cc": "linux-trace-kernel@vger.kernel.org",
    "custom_subject": "Re: [PATCH v2 1/2] tracing/probes: Fix symbol parsing",
    "custom_body": null
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "temp_file": "/tmp/undine-reply-a1b2c3d4e5f6.eml",
    "command": "foot -e nvim +10 /tmp/undine-reply-a1b2c3d4e5f6.eml",
    "message": "Editor launched"
  }
  ```

### `POST /api/composer/save-draft`
Saves an email draft to the local `Drafts` mailbox (`maildir/Drafts` and SQLite).

- **Request Body**:
  ```json
  {
    "to_addr": "dev@kernel.org",
    "cc_addr": "linux-trace-kernel@vger.kernel.org",
    "subject": "Re: [PATCH v2 1/2] tracing/probes: Fix symbol parsing",
    "body_text": "Looks good.\n\nAcked-by: Kernel Maintainer <dev@kernel.org>",
    "in_reply_to": "<20261015010203.12345-1-dev@kernel.org>",
    "references": "<20261015010203.12345-1-dev@kernel.org>"
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "message_id": "<20261016010000.draft.12345@undined>",
    "db_id": 110,
    "file_path": "/home/dev/.local/share/undined/maildir/Drafts/cur/1792059500.M123P456:2,D"
  }
  ```

### `POST /api/smtp/send`
Transmits an email via the configured SMTP transport (supporting both STARTTLS and SMTP over SSL / SMTPS). Automatically stamps the `X-Mailer: UndineD <version>` header and marks replied parent messages with the `\Answered` (`R`) flag.

- **Request Body**:
  ```json
  {
    "to_addr": "dev@kernel.org",
    "cc_addr": "linux-trace-kernel@vger.kernel.org",
    "subject": "Re: [PATCH v2 1/2] tracing/probes: Fix symbol parsing",
    "body_text": "Reviewed-by: Kernel Maintainer <dev@kernel.org>",
    "in_reply_to": "<20261015010203.12345-1-dev@kernel.org>",
    "references": "<20261015010203.12345-1-dev@kernel.org>",
    "orig_msg_id": 101
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "message": "Message sent successfully"
  }
  ```
- **Errors**:
  - `500 Internal Server Error`: SMTP transport failure or authentication error.

---

## 12. Configuration & Metadata Endpoints

### `GET /api/config`
Retrieves public, non-sensitive configuration parameters for the frontend client.

- **Response `200 OK`**:
  ```json
  {
    "editor_cmd": "foot -e nvim +{line} {file}",
    "has_external_editor": true,
    "reply_use_external_editor": false,
    "kernel_git_dir": "/home/dev/ksrc/review",
    "from_name": "Kernel Maintainer",
    "from_email": "dev@kernel.org",
    "patchwork_enabled": true,
    "patchwork_url": "https://patchwork.kernel.org/api/1.4",
    "patchwork_my_username": "dev",
    "patchwork_delegate_users": ["dev", "maintainer"],
    "patchwork_can_update": true,
    "review_cmd": "agy --print",
    "review_prompt_file": "/home/dev/.config/undined/review_prompt.txt",
    "tags": {
      "$cl_1": {"tag": "Review", "color": "#f38ba8", "shortcut": "1"},
      "$cl_2": {"tag": "Bug", "color": "#fab387", "shortcut": "2"},
      "$cl_3": {"tag": "Feature", "color": "#a6e3a1", "shortcut": "3"}
    },
    "imap_enabled": true,
    "gmail": {
      "enabled": true,
      "use_for_send": true,
      "configured_email": "dev@example.com",
      "sync_labels": ["Gmail-INBOX=INBOX", "lkml/trace"],
      "has_credentials": true,
      "auth_state": "authenticated",
      "authenticated_email": "dev@example.com",
      "expires_at": "2026-12-08T01:54:00Z",
      "last_error": ""
    },
    "translate": {
      "enabled": false,
      "url": "http://127.0.0.1:8787",
      "source_lang": "en",
      "target_lang": "ja",
      "style": "default",
      "max_tokens": 2048,
      "timeout_seconds": 180
    }
  }
  ```

### `GET /api/tags`
Retrieves tag mappings and keyboard shortcuts.

- **Response `200 OK`**:
  ```json
  {
    "$cl_1": {"tag": "Review", "color": "#f38ba8", "shortcut": "1"},
    "$cl_2": {"tag": "Bug", "color": "#fab387", "shortcut": "2"}
  }
  ```

---

## 13. Known Addresses & Autocomplete Endpoints

### `GET /api/addresses`
Queries the Known Addresses database to retrieve email addresses and display names collected from past emails' `To` and `Cc` headers. Results are ordered with prefix matches first, followed by historical frequency and last-seen timestamps.

- **Query Parameters**:
  - `query` / `q` (string, optional): Search query to filter by email address or display name.
  - `limit` (integer, optional, default `20`, max `100`): Maximum number of matching records to return.
- **Response `200 OK`**:
  ```json
  [
    {
      "id": 1,
      "name": "Kernel Developer",
      "address": "dev@example.com",
      "frequency": 12,
      "last_seen": "2026-10-18 10:00:00",
      "created_at": "2026-10-01 08:00:00"
    },
    {
      "id": 2,
      "name": "Steven Rostedt",
      "address": "rostedt@goodmis.org",
      "frequency": 8,
      "last_seen": "2026-10-17 14:30:00",
      "created_at": "2026-10-02 09:15:00"
    }
  ]
  ```

### `POST /api/addresses/collect`
Triggers a re-scan of all indexed emails in the `messages` table, extracting and harvesting addresses from the `to_addr` and `cc_addr` fields into the `known_addresses` database.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "processed": 142,
    "total": 58
  }
  ```

---

## 14. Patch Series Drafts & Controlled Sequential Send Endpoints

All endpoints in this section require standard UndineD Web UI authentication (`undine_session` cookie or `Authorization: Bearer <token>`, plus CSRF Origin validation on mutating requests) and are **never** exposed over MCP.

### `GET /api/series`
Lists active and recently sent patch series draft queues ordered by `updated_at DESC`, including their ordered `items`.

- **Response `200 OK`**:
  ```json
  {
    "series": [
      {
        "series_id": "ser_...",
        "series_key": "topic/fprobe-cleanup:v2",
        "branch": "topic/fprobe-cleanup",
        "version": 2,
        "base_commit": "a1b2c3d4e5f6...",
        "to_addrs": ["linux-kernel@vger.kernel.org"],
        "cc_addrs": ["linux-trace-kernel@vger.kernel.org"],
        "in_reply_to": "",
        "status": "draft",
        "send_delay_sec": 2,
        "created_at": "2026-11-23T11:25:00Z",
        "updated_at": "2026-11-23T11:25:00Z",
        "items": [
          {
            "series_id": "ser_...",
            "seq_index": 0,
            "is_cover_letter": true,
            "draft_msg_id": "101",
            "rfc_message_id": "<20261123112500.41022-1-dev@kernel.org>",
            "subject": "[PATCH v2 0/2] fprobe: cleanup",
            "commit_sha": "",
            "extra_to": [],
            "extra_cc": [],
            "status": "draft",
            "error_message": ""
          }
        ]
      }
    ]
  }
  ```

### `GET /api/series/{id}`
Retrieves full metadata, live Maildir bodies for each item, deduplicated recipient lists, SMTP account info, and non-blocking validation warnings (`missing_signed_off_by`, `diff_hunk_mismatch`, `spaces_instead_of_tabs`) for a patch series queue.

- **Path Parameters**: `id` (string): Series identifier (`series_id`).
- **Response `200 OK`**:
  ```json
  {
    "series_id": "ser_...",
    "series_key": "topic/fprobe-cleanup:v2",
    "status": "draft",
    "send_delay_sec": 2,
    "sent_count": 0,
    "total_count": 3,
    "all_to_addrs": ["linux-kernel@vger.kernel.org"],
    "all_cc_addrs": ["linux-trace-kernel@vger.kernel.org"],
    "from_email": "dev@kernel.org",
    "smtp_host": "smtp.example.com",
    "is_sending_now": false,
    "warnings": [],
    "items": [
      {
        "seq_index": 0,
        "is_cover_letter": true,
        "draft_msg_id": "101",
        "rfc_message_id": "<20261123112500.41022-1-dev@kernel.org>",
        "subject": "[PATCH v2 0/2] fprobe: cleanup",
        "body": "Overview of changes...\n",
        "status": "draft"
      }
    ]
  }
  ```
- **Error Responses**: `404 Not Found` if `id` does not exist.

### `PUT /api/series/{id}/headers`
Bulk-updates shared `to_addrs`, `cc_addrs`, `in_reply_to`, and `send_delay_sec` across the series record and rewrites headers on all unsent Maildir `Drafts` files verbatim (preserving bodies byte-for-byte). Emits `series_draft_updated`.

- **Request Body**:
  ```json
  {
    "to_addrs": ["maintainer@kernel.org"],
    "cc_addrs": ["linux-kernel@vger.kernel.org"],
    "in_reply_to": "<prev-v1@kernel.org>",
    "send_delay_sec": 2
  }
  ```
- **Response `200 OK`**: Updated `GET /api/series/{id}` detail payload.
- **Error Responses**: `400 Bad Request` (empty `to_addrs`), `404 Not Found`, `409 Conflict` (series currently sending).

### `PUT /api/series/{id}/items/{index}`
Saves human edits to a specific unsent cover letter or patch item, updating its Maildir `Drafts` file verbatim (preserving `\t` tabs and line endings) and running non-blocking diff integrity checks for non-cover patches. Emits `series_draft_updated`.

- **Path Parameters**: `id` (string), `index` (integer `seq_index`).
- **Request Body**:
  ```json
  {
    "subject": "[PATCH v2 1/2] fprobe: simplify entry",
    "body": "Commit message...\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n---\n...",
    "extra_to": [],
    "extra_cc": ["reviewer@example.com"]
  }
  ```
- **Response `200 OK`**:
  ```json
  {
    "item": { "seq_index": 1, "subject": "...", "body": "...", "status": "draft" },
    "warnings": [
      { "seq_index": 1, "code": "diff_hunk_mismatch", "message": "Patch 1 has unified diff hunk line counts that do not match its @@ header." }
    ]
  }
  ```
- **Error Responses**: `400 Bad Request`, `404 Not Found`, `409 Conflict` (item already sent or series currently sending).

### `POST /api/series/{id}/test-send-self`
Dry-run transmission that sends the series **only** to `smtp.from_email` with a `[TEST]` subject prefix and internal `X-Undine-Series-*` headers stripped. Generates fresh per-run `.test.` `Message-ID`s, clears external `In-Reply-To`, and assigns sequential send-time `Date:` headers so test messages form an isolated thread that never collides with production `Message-ID`s. Does not save copies to local `Sent`, never marks items as `sent`, and never deletes `Drafts` files.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "sent_count": 3
  }
  ```

### `POST /api/series/{id}/send`
Starts or resumes human-initiated sequential SMTP transmission (`0/N` -> `1/N` -> ... -> `N/N`) for all remaining unsent (`draft`/`failed`) items. Enforces a per-series single-flight lock, strips `X-Undine-Series-*` headers, persists each item as `sent` immediately upon SMTP `250 OK` (moving it out of `Drafts` into `Sent`), waits `send_delay_sec` between messages, and broadcasts live `series_send_progress` SSE events.

- **Response `202 Accepted`**:
  ```json
  {
    "success": true,
    "series_id": "ser_...",
    "status": "sending"
  }
  ```
- **Error Responses**: `404 Not Found`, `409 Conflict` (already sending or all items already sent).

### `POST /api/series/{id}/cancel`
Gracefully pauses an active sequential send after the currently transmitting email finishes, transitioning the series to `status = "paused"` and emitting `series_send_progress`.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "series_id": "ser_...",
    "cancelled": true
  }
  ```

### `DELETE /api/series/{id}`
Discards a patch series draft queue and deletes its remaining unsent Maildir `Drafts` files and SQLite records. Emits `series_draft_updated`.

- **Response `200 OK`**:
  ```json
  {
    "success": true,
    "series_id": "ser_..."
  }
  ```
- **Error Responses**: `404 Not Found`, `409 Conflict` (series currently sending).


