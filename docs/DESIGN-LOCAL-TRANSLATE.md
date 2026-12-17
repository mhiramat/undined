# Design Document: Local Email Reflow & Translation (`local-jp-translate`)

This document describes the architecture, email text reflow algorithm, chunking strategy, error handling, and configuration of UndineD's local message translation subsystem.

---

## 1. Overview & Motivation

Linux kernel mailing list (LKML) discussions and patch descriptions are written in plain-text English and follow strict RFC 5322 / kernel email formatting conventions:
- Lines are hard-wrapped around **72–80 columns**.
- Replies interleave multi-level quoted context prefixed with `>`, `>>`, `>>>`, etc.
- Emails mix natural-language paragraphs with indented code snippets, stack traces, ASCII diagrams, commit trailers (`Signed-off-by:`, `Fixes:`, `Reviewed-by:`), signatures (`-- `), and unified Git diffs (`---`, `diff --git`).

Feeding raw hard-wrapped LKML emails directly into a machine translation model produces poor translations because:
1. **Hard line breaks split grammatical clauses mid-sentence**, causing line-oriented or prompt-sensitive translation models to translate fragments out of context.
2. **Leading `>` quote markers inside wrapped paragraphs** confuse tokenization if not stripped before translation and restored afterward.
3. **Code blocks, commit trailers, and unified diffs** should remain verbatim rather than being translated or mangled.

Furthermore, kernel maintainers and developers often review sensitive or pre-release patches that should not be transmitted to external cloud translation services. UndineD therefore integrates with [**`local-jp-translate`**](https://github.com/marvelousu/local-jp-translate), a local loopback HTTP server backed by `llama.cpp` and `plamo-2-translate` / `plamo-3-translate` GGUF models.

---

## 2. System Architecture

```mermaid
flowchart LR
    subgraph Browser ["Web UI (ViewerPane.js)"]
        Btn["🌐 Translate Button<br>(#btn-translate-message)"]
        Cache["Client Translation Cache<br>(Map keyed by msgId + lang)"]
        Box["Translated View Panel<br>(#viewer-translated-box)"]
    end

    subgraph Daemon ["UndineD Go Daemon"]
        Handler["POST /api/messages/{id}/translate<br>(internal/api/handlers_translate.go)"]
        Formatter["LKML Email Reflow Formatter<br>(internal/translate/formatter.go)"]
        Client["Translation HTTP Client<br>(internal/translate/client.go)"]
    end

    subgraph LocalTranslate ["local-jp-translate Server"]
        Endpoint["POST http://127.0.0.1:8787/translate"]
    end

    Btn --> Cache
    Cache -- "Cache Miss" --> Handler
    Handler --> Formatter
    Formatter --> Client
    Client --> Endpoint
    Handler --> Box
```

### Why UndineD Proxies Requests Server-Side
According to the [`local-jp-translate` REST API specification](https://github.com/marvelousu/local-jp-translate/blob/main/docs/API.md):
- `local-jp-translate` binds to `127.0.0.1:8787` and **rejects browser requests carrying an `Origin` header with `403 origin_denied`** unless started with `--cors-origin` matching the exact web origin.
- When UndineD's Go backend calls `http://127.0.0.1:8787/translate` server-to-server, no browser `Origin` header is sent, eliminating CORS issues entirely.
- Server-side proxying also allows the UndineD Web UI to use local translation transparently when accessed over SSH port forwarding or a remote workstation tunnel.

---

## 3. LKML Email Reflow & Quote-Preserving Algorithm

Implemented in [`internal/translate/formatter.go`](../internal/translate/formatter.go), `ParseEmailSegments(raw string)` transforms a raw plain-text email into an ordered slice of structural `Segment` objects (`SegmentBlank`, `SegmentProse`, `SegmentVerbatim`).

### Step 1: Pre-Cleaning
- Normalizes `\r\n` and `\r` line endings to `\n`.
- Strips invisible email preheader padding characters (`\u2007`, `\u200b`, `\u034f`, `\ufeff`).

### Step 2: Quote-Depth Extraction
Each line is inspected for leading `>` quote markers (`parseQuotePrefix`):
- Counts the quote nesting depth (`0`, `1`, `2`, ...) and produces a normalized prefix (`""`, `"> "`, `">> "`, `">>> "`).
- Preserves any additional spaces after the single space following `>` so indented code blocks inside quotes are still detected accurately.

### Step 3: Verbatim Boundary & Line Classification
Lines are classified into three categories:
1. **Unquoted Patch Diff & Signature Tail (`inDiffOrSig`)**:
   - An unquoted signature delimiter (`-- ` or `--`), a `diff --git ` header, or a `---` line followed by a diffstat / unified diff switches the parser into tail-verbatim mode so the entire patch diff or signature block is kept untouched.
2. **Inline Verbatim Blocks (`SegmentVerbatim`)**:
   - Fenced code blocks delimited by ```` ``` ```` or `~~~`.
   - Indented code, command output, or stack traces (lines starting with `\t` or 2+ spaces after the quote prefix, unless continuing a bullet list item).
   - Standard kernel commit trailers (`Signed-off-by:`, `Reviewed-by:`, `Acked-by:`, `Tested-by:`, `Reported-by:`, `Suggested-by:`, `Co-developed-by:`, `Fixes:`, `Link:`, `Closes:`, `Cc:`).
   - Unified diff headers (`diff --git`, `index ...`, `--- a/...`, `+++ b/...`, `@@ ...`) and ASCII tables (`| ... |`, `+---`).
3. **Prose & Quoted Prose (`SegmentProse`)**:
   - **Attribution Headers** (`On Mon, ... wrote:`): Unwrapped if split across two lines, then flushed immediately as a standalone prose segment so it is never merged into the paragraph that follows.
   - **Bullet & Numbered List Items** (`- `, `* `, `+ `, `1. `, `1) `): Starts a new prose segment; indented continuation lines at the same quote depth unwrap into that list item while preserving its bullet marker.
   - **Standard Prose Paragraphs**: Consecutive prose lines at the same `QuoteDepth` are joined with a single space (`" "`), converting 80-column hard-wrapped lines into natural English sentences.

### Step 4: Double-Newline Batch Translation & Quote-Prefix Restoration
Implemented in [`internal/translate/client.go`](../internal/translate/client.go):
- **Subject Translation**: Leading `[PATCH ...]` and `Re:` prefixes are separated so only the descriptive subject phrase is translated, then re-combined (e.g., `[PATCH v2 1/2] <translated subject>`).
- **Double-Newline (`\n\n`) Multi-Paragraph Batching (`TranslateBatch`) & Preventing `502 backend_truncated`**:
  - `local-jp-translate` (`plamo-2-translate` / `plamo-3-translate`) supports translating multiple paragraphs in a single prompt when separated by double newlines (`\n\n`), while enforcing a maximum `max_tokens` of `2048` (`502 backend_truncated` if exceeded).
  - `TranslateEmail` collects all unwrapped `SegmentProse` segments in the email body and passes them to `TranslateBatch`, which packs consecutive segments joined by `"\n\n"` into batches up to `maxSingleChunkRunes` (`1,200` runes). Any single oversized paragraph (> 1,200 runes) is translated via `TranslateText`, which splits at sentence boundaries (`. `, `? `, `! `).
  - When a batched response returns, `splitTranslatedBatch` splits the translated text on blank-line boundaries (`\n\s*\n+`), or falls back to single-line splits (`\n`) if the backend condensed blank lines. If the returned paragraph count still does not match the number of input segments in the batch, `TranslateBatch` automatically falls back to translating each segment in that batch individually via `TranslateText` so quote prefixes (`>`, `>>`), list bullets (`- `, `1. `), and interleaved `SegmentVerbatim` blocks never drift out of alignment.
- **Style Parameter Guard**: The `style` parameter (`"default"`, `"polite"`, `"plain"`) is only included in the `POST /translate` JSON payload when `target == "ja"`, adhering to the `local-jp-translate` API rule that rejects `style` with `400 style_target_mismatch` for non-Japanese targets.
- **Quote Prefix Re-application**: Once a quoted prose segment is translated, `ApplyPrefixToLines(translatedText, seg.QuotePrefix)` re-prefixes every line of the translated block with `> `, `>> `, etc.
- **FIFO Translation Queue & Message Switching**:
  - `translate.Client` serializes `TranslateEmail` jobs through an internal FIFO waiter queue (`acquireQueueTurn`) so that multi-paragraph emails never interleave `/translate` requests against `local-jp-translate`.
  - On the frontend (`api.js` and `ViewerPane.js`), translation requests are queued in FIFO order with single-flight deduplication (`getInFlightTranslation`). If the user selects another message while a translation is running, the job continues in the background, preserves its `⏳ Translating...` state if the user switches back before completion, and automatically caches and displays the translated view once completed.

---

## 4. Error Handling & Offline Server Detection

When the user clicks **🌐 Translate** in the message viewer:
1. **Server Not Running (`ECONNREFUSED` / Dial Error)** or **Model Still Loading (`503 not_ready`)**:
   - `internal/translate/client.go` wraps the error with `translate.ErrServerUnreachable`.
   - `POST /api/messages/{id}/translate` returns HTTP **`503 Service Unavailable`** with JSON:
     ```json
     {
       "error": "Local translation server is not running at http://127.0.0.1:8787 (...). Please start local-jp-translate and try again.",
       "code": "translate_server_unreachable"
     }
     ```
2. **Frontend Behavior on Error**:
   - `translateMessage()` in `frontend/src/api.js` throws an `Error` with the server's message and **never caches failed responses**.
   - `ViewerPane.js` restores the **🌐 Translate** button from `⏳ Translating...` back to its enabled state, keeps the original message view intact, and displays an error toast notification.
   - Once the user starts `local-jp-translate`, clicking **🌐 Translate** immediately retries and succeeds.

---

## 5. On-Demand Auto-Start & Idle Auto-Stop (`internal/translate/server_manager.go`)

Because local LLM translation servers consume significant GPU VRAM / RAM while resident, UndineD supports starting the translation backend on demand when the user clicks **🌐 Translate** and stopping it automatically after an idle period:

1. **On-Demand Trigger (`start_cmd`)**:
   - When a translation request encounters a connection failure (`ECONNREFUSED` / dial error) and `[translate].start_cmd` is configured, `translate.Client` serializes startup under `startMu`, parses `start_cmd` directly without invoking `/bin/sh` (supporting quotes, backslash escapes, and `~/` path expansion), and spawns the command in its own process group (`Setpgid: true`).
   - **Foreground & Daemonizing Command Support**:
     - *Foreground server commands* (e.g., `local-jp-translate serve`) stay running as a managed child process group while `Client` polls `GET <url>/health` (and retries `POST /translate` on `503 not_ready`) until ready or `startup_timeout_seconds` expires.
     - *Daemonizing commands* (e.g., `systemctl --user start local-jp-translate` or a backgrounding wrapper script) exit with status `0` immediately; UndineD treats `exit 0` as a daemonized launch and continues polling `<url>` until it responds as ready (failing fast only if `start_cmd` exits non-zero and `<url>` is not reachable).
   - If the translation server is already running externally when **🌐 Translate** is clicked, `start_cmd` is never invoked and UndineD will not stop that external server.
2. **Idle Auto-Stop & Graceful Shutdown (`idle_timeout_seconds`, `stop_cmd`)**:
   - Active translation jobs are reference-counted (`beginActivity` / `endActivity`), ensuring the idle timer never fires mid-translation or while queued jobs are pending.
   - When `idle_timeout_seconds > 0` and all active jobs complete for a server started by UndineD, an idle timer is armed (guarded by a monotonic generation counter). When it expires — or when UndineD shuts down (`Client.Close()`) — UndineD executes `[translate].stop_cmd` if configured, or sends `SIGTERM` (escalating to `SIGKILL` after a 5-second grace period) to the managed child process group (`-pgid`).

---

## 6. Configuration (`[translate]` in `config.toml`)

Translation is **disabled by default** (`enabled = false`). When disabled, `GET /api/config` reports `translate.enabled = false`, the Web UI hides `#btn-translate-message` in `ViewerPane.js` (retrieving `/api/config` at session start and reacting to `EVENT_CONFIG_LOADED`), and `POST /api/messages/{id}/translate` / `POST /api/translate` return `403 Forbidden`.

To enable local email translation (with optional on-demand auto-start and idle auto-stop), configure `[translate]` in `config.toml`:

```toml
[translate]
enabled = true
url = "http://127.0.0.1:8787"
# Optional: auto-start command when server is not running (foreground or daemonizing)
# start_cmd = "local-jp-translate serve"
# Optional: stop command for daemonized servers (e.g. systemd); empty stops child PGID
# stop_cmd = ""
startup_timeout_seconds = 60.0
# Optional: stop auto-started server after N idle seconds (0 disables auto-stop)
idle_timeout_seconds = 0
source_lang = "en"
target_lang = "ja"
# Style when target_lang = "ja": "default", "polite", or "plain"
style = "default"
max_tokens = 2048
timeout_seconds = 180.0
```
