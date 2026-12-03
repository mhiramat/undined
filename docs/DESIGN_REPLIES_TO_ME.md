# DESIGN-REPLIES-TO-ME: Dedicated `Replies to Me` Virtual Folder (Web UI, REST & MCP)

## 1. Overview & Objectives

On high-volume Linux kernel mailing lists (LKML), contributors and maintainers regularly receive replies across multiple IMAP folders, imported `b4-imports` archives, and `TODO` patch queues. Meanwhile, outgoing messages recorded only in `Sent` often lack local IMAP copies in the thread tree, and large multi-patch series (`[PATCH 0/N]`–`[PATCH N/N]`) or deep discussions authored by third parties clutter flat search filters when a developer simply wants to check **who replied to their own emails**.

This document specifies **`Replies to Me`**: a read-only **virtual folder** computed dynamically from the local SQLite archive and exposed consistently across the Web UI, REST API, and Model Context Protocol (MCP) server.

### Design Goals

1. **Focused Subtree Extraction**: Surface every email authored by the user that has received **at least one reply from someone else**, showing **only the subtree rooted at that specific user-authored email** (including subsequent replies and follow-up back-and-forth), rather than dragging in unreplied sibling patches (`0/5, 1/5, 2/5, 4/5, 5/5`) or unrelated branches of third-party threads.
2. **Mid-Thread Participation Support**: Capture not only threads and patch series started by the user, but also **mid-thread review comments** posted by the user inside another developer's thread whenever someone replies to that comment.
3. **Cross-Folder Aggregation & `Sent` Parent Supplementation**: Aggregate across all IMAP folders, `b4-imports`, and `TODO` (excluding `Drafts`, `Trash`, `AI-reviews`, and `Outbox`), deduplicating identical `Message-ID`s while falling back to `Sent` to display the user's original sent message as the subtree parent root when no list copy exists.
4. **Shared Single Source of Truth**: Implement the graph extraction algorithm once in `internal/service` (`MessageService.ComputeRepliesToMe`) so both `internal/api` and `internal/mcp` share identical filtering, deduplication, and unread-count semantics.
5. **AI Agent Discovery & Triage via MCP**: Allow AI coding agents to inspect unread reply counts (`list_folders`) and triage replied subtrees (`list_threads`, `list_recent_emails`, `search_emails`, `list_tags` with `folder: "Replies to Me"`) while upholding MCP's local-cache-only, zero-SMTP, zero-delete invariants.
6. **Non-Destructive UX**: Because `Replies to Me` projects messages spanning multiple real mailboxes and `Sent`, **deletion/trash actions are disabled** inside the virtual folder view, whereas reading, tagging, and replying operate cleanly on the underlying real message records.

### Non-Goals

- Creating a physical Maildir directory or a persistent SQLite `folders` table row for `Replies to Me`.
- Triggering remote IMAP `FETCH` or SMTP operations from the virtual folder computation.
- Matching heuristic replies solely by subject string without `In-Reply-To` / `References` linkage (to avoid false positives on unrelated threads sharing common subjects).

---

## 2. Constants, Data Model & Virtual Folder Identity

### 2.1 Constants (`internal/constants/constants.go`)

| Constant / Helper | Value / Signature | Purpose |
| :--- | :--- | :--- |
| `FolderRepliesToMe` | `"Replies to Me"` | Canonical display and MCP folder name. |
| `VirtualFolderIDRepliesToMe` | `int64(-1)` | Reserved negative folder ID (never collides with SQLite `folders.id >= 1`). |
| `IsVirtualFolderID(id int64) bool` | `id == VirtualFolderIDRepliesToMe` | Checks whether a numeric folder ID refers to a virtual folder. |
| `IsRepliesToMeFolder(name string) bool` | Matches `"replies to me"`, `"replies-to-me"`, `"replies_to_me"` (trimmed, case-insensitive) | Resolves user/agent folder strings in MCP tools without colliding with real folders. |

### 2.2 Struct Extensions

1. **`database.Folder`** (`internal/storage/database/folders.go`):
   ```go
   IsVirtual bool `json:"is_virtual,omitempty"`
   ```
   When returned by `GET /api/folders` or MCP `list_folders`, the virtual folder entry is:
   ```json
   {
     "id": -1,
     "name": "Replies to Me",
     "last_synced_uid": 0,
     "sync_enabled": false,
     "is_imap": false,
     "is_virtual": true,
     "unread_count": 2,
     "total_count": 5
   }
   ```

2. **`database.Message`** (`internal/storage/database/messages.go`):
   ```go
   IsFromMe bool `json:"is_from_me,omitempty"`
   ```
   Populated by `ComputeRepliesToMe()` (and serialized in `GET /api/messages?folder_id=-1`) so clients can distinguish the user's own root/follow-up messages from replies sent by others (e.g., for unread reply counting and UI hints).

---

## 3. Subtree Extraction Algorithm (`internal/service/replies_to_me.go`)

### 3.1 Candidate Ingestion Scope

SQLite query `Database.ListMessagesForRepliesToMe()` retrieves lightweight message rows (omitting `body_plain` string payloads and projecting `LENGTH(COALESCE(m.body_plain, '')) > 0` as `HasBodyPlain`) across `messages m JOIN folders f ON m.folder_id = f.id`, excluding non-conversation / temporary folders:

- Excluded: `Drafts`, `Trash`, `AI-reviews`, `Outbox`
- Included: All IMAP folders (`f.is_imap = 1` / non-standard folder names), `b4-imports`, `TODO`, and `Sent`

### 3.2 Self-Authorship Determination

A deduplicated message node is marked `isSelf = true` if **any** copy sharing its normalized `Message-ID` satisfies either condition:

1. Its source folder is `Sent` (`m.FolderName == constants.FolderSent`), OR
2. Its trimmed, lowercased `FromAddr` matches any address in `cfg.UserIdentity()` (`PrimaryEmail` and all `Aliases`, case-insensitive).

Checking every copy before selecting the single display representative ensures that if the user owns both a `Sent` copy and an echoed list copy in `INBOX` under the same `Message-ID`, choosing the `INBOX` copy as the display representative still preserves `isSelf = true`.

### 3.3 Cross-Folder Deduplication Priority

When the same normalized `Message-ID` (`mailid.CleanMsgID(m.MessageID)`, falling back to `id-<db_id>` if empty) appears across multiple eligible folders, a single representative row is selected by deterministic priority:

1. **Tier 3 (Highest)**: IMAP folder copy (`is_imap == true`)
2. **Tier 2**: Local non-`Sent` copy (`b4-imports`, `TODO`, etc.)
3. **Tier 1 (Lowest)**: `Sent` folder copy
4. **Tie-breakers**: Hydrated copy (`HasBodyPlain || FilePath != ""`) > higher SQLite `m.id`

Consequently, whenever an outgoing email exists **only** in `Sent` and another developer's reply references that `Message-ID` from `INBOX` or `b4-imports`, the `Sent` copy is preserved as Tier 1 and seamlessly acts as the subtree root parent.

### 3.4 Parent Resolution & Subtree Graph Construction

Using the deduplicated map `repByKey`:

1. **Parent Linking**: For each node `k`, resolve `parentKey` via `In-Reply-To` (reversed order of extracted Message-IDs, excluding self-loops `cand == k`) falling back to `References` (reversed order, matching the nearest present ancestor in `repByKey`). Verify acyclic ancestry before recording `parentOf[k] = parentKey` and appending `k` to `children[parentKey]`.
2. **Subtree Selection**: Iterate over every **non-self** node `k` (`!isSelf[k]`):
   - Let `p := parentOf[k]`.
   - If `p != "" && isSelf[p]`:
     - Mark `included[p] = true` (the user's email `S` that directly received the reply).
     - Mark `included[k] = true` and **recursively mark all descendants of `k`** in `children` as `included[desc] = true`.

#### Crucial Invariant: Walking Descendants of `k`, Never Descendants of `p`

Consider a 5-part patch series sent by the user (`0/5` through `5/5`, where `1/5`–`5/5` all have `In-Reply-To: <0/5>`):

```text
0/5 (self)
├── R0 (reviewer@example.com, reply to cover letter)
├── 1/5 (self)              <-- NO external reply -> EXCLUDED
├── 2/5 (self)              <-- NO external reply -> EXCLUDED
├── 3/5 (self)
│   └── R3 (reviewer@example.com)
│       └── F3 (self follow-up)
│           └── R3b (reviewer@example.com)
├── 4/5 (self)              <-- NO external reply -> EXCLUDED
└── 5/5 (self)              <-- NO external reply -> EXCLUDED
```

Because the descendant walk starts at the **non-self reply `k`** (`R0`, `R3`) and includes only the single parent `p` (`0/5`, `3/5`), unrelated self-authored sibling patches (`1/5`, `2/5`, `4/5`, `5/5`) are never pulled into the subtree even when `0/5` also received a reply. Similarly:

- **Mid-thread comment**: If Alice posts `A` -> Bob posts `B_other` -> Kernel Developer posts `M1` (replying to `A`) -> Carol posts `C1` (replying to `M1`) -> Kernel Developer posts `M2` -> Carol posts `C2`, then `parentOf[C1] = M1` (self), so `{M1, C1, M2, C2}` are included and rooted at `M1`, while `A` and `B_other` remain excluded.
- **Missing intermediate reply**: If `M1 (self) -> X (missing from local DB) -> C1 (other, References: <A> <M1> <X>)`, reversed `References` lookup sets `parentOf[C1] = M1` (self), cleanly recovering `{M1, C1}`.
- **Self-only messages**: If a user's email or patch series receives only self-authored follow-ups (`0/5 -> 1/5..5/5`), no `!isSelf[k]` satisfies `isSelf[parentOf[k]]`, so nothing is included.

### 3.5 Subtree Partitioning & Unread Count Calculation

- **Subtree Roots**: Every included node `k` whose `parentOf[k]` is empty or `!included[parentOf[k]]` is a subtree root (`ThreadDepth = 0`).
- **Focused Subtree Grouping**: A DFS over `children` restricted to `included` partitions the output into `[]RepliesToMeSubtree` entries (used by MCP `list_threads`) and flat `Messages` (passed through `database.ThreadMessages` for REST `GET /api/messages?folder_id=-1`).
- **Unread Count Formula**:
  ```text
  UnreadCount = count of included messages m where (!m.IsFromMe && !m.IsRead)
  ```
  User-authored subtree parents (including supplemented `Sent` emails or self follow-ups) never inflate the `Replies to Me` unread badge even if `is_read` happens to be `false`.

---

## 4. REST API Contract (`internal/api`)

### 4.1 `GET /api/folders`

Prepends the computed `Replies to Me` virtual folder (`id: -1`, `is_virtual: true`) at index `0` of the returned JSON array, followed by the SQLite folders ordered by `id ASC`. `UnreadCount` reflects unread replies from others inside the matched subtrees; `TotalCount` equals the total number of messages across all matched subtrees.

### 4.2 `GET /api/messages?folder_id=-1`

Handles `folder_id=-1` via `MessageService.ListMessages(...)`:

- Returns only the extracted subtree messages, each carrying its **real** `folder_id` and `folder_name` (e.g., `"INBOX"`, `"Sent"`, `"b4-imports"`) plus resolved `tags` (`[]` when empty) and `is_from_me`.
- Supports `threaded` (`true` by default, using `database.ThreadMessages` so each `S` renders at `thread_depth = 0`), `sort_by` (`date`, `subject`, `from`, `tag`), `sort_order` (`desc`, `asc`), `limit`, and `offset`.
- Returns `[]` (non-null JSON array) when no replies to self exist.

All other message endpoints (`GET /api/messages/{id}`, `POST /api/messages/{id}/read`, `POST /api/messages/{id}/tag`, `POST /api/smtp/send`, etc.) operate directly on the real underlying numeric message ID `m.id`, automatically preserving existing cross-folder read/replied/tag synchronization.

---

## 5. Model Context Protocol (MCP) Integration (`internal/mcp`)

AI agents interact with `Replies to Me` through five MCP tools backed by `MessageService.ComputeRepliesToMe()`, with zero IMAP network calls and strictly read-only `s.Config` access:

### 5.1 New Tool: `list_folders`

Lists all local Maildir/SQLite folders and virtual folders (`Replies to Me`) with `id`, `name`, `sync_enabled`, `is_imap`, `is_virtual`, `unread_count`, and `total_count`.

- **Parameters**: None required (`{}`).
- **Output**:
  ```json
  {
    "folders": [
      {
        "id": -1,
        "name": "Replies to Me",
        "last_synced_uid": 0,
        "sync_enabled": false,
        "is_imap": false,
        "is_virtual": true,
        "unread_count": 2,
        "total_count": 5
      },
      {
        "id": 1,
        "name": "INBOX",
        "last_synced_uid": 420,
        "sync_enabled": true,
        "is_imap": true,
        "unread_count": 4,
        "total_count": 120
      }
    ]
  }
  ```
An agent can call `list_folders` first to check `unread_count` on `"Replies to Me"` before inspecting threads.

### 5.2 Extended Existing MCP Tools (`folder: "Replies to Me"`)

All tools accepting `folder` recognize `"Replies to Me"` (plus case-insensitive aliases `"replies-to-me"` and `"replies_to_me"`):

1. **`list_recent_emails`**:
   - When `folder` matches `Replies to Me`, filters `ComputeRepliesToMe().Messages` by `exclude_from` (supports `'self'` expansion to show only replies from others), `has_tags`, `without_tags`, and `is_patch`, sorted by `epoch_timestamp DESC, id DESC`, with `limit` / `offset`.
   - Includes `folder_name`, `is_read`, `is_from_me`, `tags`, and `thread_id`.
2. **`list_threads`**:
   - When `folder` matches `Replies to Me`, aggregates **each matched subtree as one focused thread summary** rooted at the replied-to self email (`S`).
   - Populates `thread_id`, `root_message_id`, `subject`, `author_name`, `author_addr`, `latest_date`, `patch_count_in_folder`, `total_messages_in_thread`, `reply_count`, `unread_reply_count`, `folder_message_ids`, `tags`, `tags_consistent`, `has_my_reply`, and `has_unhydrated_replies`.
   - Supports `exclude_from`, `patches_only`, `has_tags`, `without_tags`, `sort` (`latest_date_desc` / `latest_date_asc`), `cursor`, and `limit`.
3. **`search_emails`**:
   - When `folder` matches `Replies to Me`, restricts SQLite FTS5 `SearchWithOptions` results to the DB IDs present in `ComputeRepliesToMe().IncludedDBIDs` (honoring `has_tags`, `without_tags`, and `limit`).
4. **`list_tags`**:
   - When `folder` matches `Replies to Me`, aggregates configured color label counts and custom tag counts across `ComputeRepliesToMe().Messages`.
5. **`update_email_tags` Safety Guard**:
   - Passing a virtual folder name (`"Replies to Me"`) as `folder` to `update_email_tags` returns `InvalidParamsError` (`-32602`). Agents should omit `folder` (to update all real copies sharing the target `Message-ID`) or specify a concrete real folder name.

---

## 6. Web UI Behavior & Safety Invariants (`frontend/src/`)

1. **`FolderPane.js` Section Layout**:
   - Renders `is_virtual` folders (`Replies to Me`) at the top of the left sidebar inside `.virtual-folder-list` separated by `.folder-section-divider` above the physical Maildir/IMAP folder list.
   - Displays the unread reply counter badge (`.unread-badge`) whenever `unread_count > 0`.
   - The `Mailboxes` hamburger menu continues to gate IMAP summary sync on `is_imap` and Patchwork sync on `name === "TODO"`, so only `Refresh mailboxes` appears while `Replies to Me` is active.
2. **Initial Folder Selection (`store.js`)**:
   - On startup, default auto-selection skips `f.is_virtual` and selects the first `sync_enabled` real folder (or `b4-imports` / first real folder). Selecting `Replies to Me` happens explicitly by user click.
3. **Disable Delete / Trash Actions (`ViewerPane.js`, `SummaryPane.js`)**:
   - When `store.isSelectedFolderVirtual()` is `true`, the toolbar `#btn-trash-message` button and the multi-selection bar `#btn-bulk-trash` button are omitted from the DOM and guarded in handlers.
   - Reading (`markMessageRead`), tagging (`setMessageTag`, `setMessagesTagBatch`, `0`–`9` shortcuts), replying (`triggerReply`, `triggerForward`), and `b4` thread hydration remain enabled on the real message ID.
4. **Live Unread Badge & SSE Refresh (`store.js`, `events.js`)**:
   - `updateMessageRead()` in `store.js` recalculates the `Replies to Me` `unread_count` from `!m.is_from_me && !m.is_read` when the virtual folder is active.
   - `NotificationChannel.debouncedSyncFolders()` in `events.js` refreshes message lists on `mail.sync_completed` whenever the currently active folder matches `targetFolder` **or** is virtual (`currentFolder.is_virtual`).

---

## 7. Security & Layering Compliance

- **Zero Credential / Path Leakage**: All tests and documentation use anonymized identities (`"Kernel Developer"`, `"dev@example.com"`, `"dev@kernel.org"`) and relative/temporary directories (`t.TempDir()`).
- **Zero Null JSON Arrays**: All slices returned by REST (`folders`, `messages`, `tags`) and MCP (`folders`, `threads`, `result`) are non-nil.
- **SQLite Layer Purity**: `internal/storage/database` performs pure SQL queries without importing `parser`, `maildir`, or `lkml/patch`; Maildir / `mailid` / `config` coordination for `Replies to Me` stays inside `internal/service`.
- **SQLite Parameter Limits**: `SearchWithOptions` handles arbitrarily large `AllowedMessageIDs` sets safely without hitting SQLite's bind-parameter limit (`SQLITE_MAX_VARIABLE_NUMBER`).

---

## 8. Verification & Test Plan

1. **Service Unit Tests (`internal/service/replies_to_me_test.go`)**:
   - Patch series (`0/5`–`5/5`) where only `3/5` receives a reply -> `{3/5, reply}` only.
   - Patch series (`0/5`–`5/5`) where both `0/5` and `3/5` receive replies -> `{0/5, R0, 3/5, R3}` only; unreplied `1/5, 2/5, 4/5, 5/5` remain excluded.
   - Mid-thread reply in third-party thread (`A -> B_other`, `A -> M1(self) -> C1(other) -> M2(self) -> C2(other)`) -> `{M1, C1, M2, C2}` only, rooted at `M1`.
   - Missing intermediate non-self parent recovered via `References` fallback.
   - `Sent`-only parent supplementation when no IMAP/`b4-imports`/`TODO` copy exists.
   - Deduplication priority (`IMAP` > `b4-imports`/`TODO` > `Sent`) while retaining self-authorship from `Sent`.
   - Exclusion of `Drafts`, `Trash`, `AI-reviews`, and self-only follow-up chains.
   - Cycle safety in `In-Reply-To`/`References` headers.
   - Unread badge excludes self-authored messages.
2. **REST API Tests (`internal/api/api_test.go`)**:
   - `GET /api/folders` returns `Replies to Me` at index 0 with `id: -1`, `is_virtual: true`, accurate `unread_count` & `total_count`.
   - `GET /api/messages?folder_id=-1` returns threaded subtree with `is_from_me` and non-nil slices; empty state returns `[]`.
3. **MCP Tests (`internal/mcp/replies_to_me_test.go`, `internal/mcp/mcp_test.go`)**:
   - `tools/list` exposes `list_folders` and documents `Replies to Me` in `folder` schemas.
   - `list_folders`, `list_recent_emails`, `list_threads`, `search_emails`, `list_tags` with `"Replies to Me"` and `"replies-to-me"`.
   - `update_email_tags` rejects `folder: "Replies to Me"` with `InvalidParamsError`.
4. **End-to-End Test (`test/e2e/full_stack_test.go`)**:
   - Daemon HTTP (`GET /api/folders`, `GET /api/messages?folder_id=-1`) + MCP STDIO (`list_folders`, `list_threads(folder="Replies to Me")`) against mock IMAP/SMTP data.
