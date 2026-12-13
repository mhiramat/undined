import test from "node:test";
import assert from "node:assert/strict";

const toasts = [];
const sseInstances = [];

const origSetTimeout = globalThis.setTimeout;
globalThis.setTimeout = (fn, ms, ...args) => {
  const timer = origSetTimeout(fn, ms, ...args);
  if (timer && typeof timer.unref === "function") {
    timer.unref();
  }
  return timer;
};

globalThis.window = {
  location: { origin: "http://127.0.0.1:8080", hash: "", pathname: "/", search: "" },
  addEventListener: () => {},
  removeEventListener: () => {},
};
globalThis.localStorage = {
  _map: new Map(),
  getItem(k) {
    return this._map.get(k) ?? null;
  },
  setItem(k, v) {
    this._map.set(k, String(v));
  },
};
globalThis.document = {
  addEventListener: () => {},
  getElementById(id) {
    if (id === "toast-container") {
      return {
        appendChild(el) {
          toasts.push({ className: el.className, text: el.innerText || el.textContent || "" });
        },
      };
    }
    return null;
  },
  createElement() {
    return { className: "", innerText: "", textContent: "", remove() {} };
  },
};

class MockEventSource {
  constructor(url) {
    this.url = url;
    this.listeners = new Map();
    sseInstances.push(this);
  }
  addEventListener(type, fn) {
    this.listeners.set(type, fn);
  }
  emit(type, payload) {
    const fn = this.listeners.get(type);
    if (fn) {
      fn({ data: JSON.stringify(payload) });
    }
  }
  close() {}
}
globalThis.EventSource = MockEventSource;

import { store } from "../frontend/src/store.js";
import { EVENT_MESSAGE_SELECTED } from "../frontend/src/constants.js";
import { NotificationChannel } from "../frontend/src/events.js";
import { renderViewerPane } from "../frontend/src/components/ViewerPane.js";
import { renderSeriesWorkspace, renderDiffPreviewHtml } from "../frontend/src/components/SeriesWorkspace.js";
import { getCachedMessageDetail, setCachedMessageDetail, clearMessageDetailCache } from "../frontend/src/api.js";

function createViewerMockContainer() {
  let html = "";
  const idNodes = new Map();
  const patchButtons = new Map();
  const inputValues = new Map();

  const makeNode = (sel) => {
    if (!idNodes.has(sel)) {
      const listeners = new Map();
      idNodes.set(sel, {
        get value() {
          return inputValues.get(sel) ?? "";
        },
        set value(v) {
          inputValues.set(sel, String(v));
        },
        style: {},
        addEventListener(type, fn) {
          listeners.set(type, fn);
        },
        async trigger(type, ev = { stopPropagation() {}, preventDefault() {} }) {
          const fn = listeners.get(type);
          if (fn) return await fn(ev);
        },
        contains() {
          return false;
        },
      });
    }
    return idNodes.get(sel);
  };

  return {
    get innerHTML() {
      return html;
    },
    set innerHTML(val) {
      html = String(val || "");
      idNodes.clear();
      patchButtons.clear();
      const re = /data-seq-index="(\d+)"/g;
      let m;
      while ((m = re.exec(html)) !== null) {
        const idx = m[1];
        const listeners = new Map();
        patchButtons.set(idx, {
          getAttribute(attr) {
            return attr === "data-seq-index" ? idx : null;
          },
          addEventListener(type, fn) {
            listeners.set(type, fn);
          },
          async trigger(type, ev = { stopPropagation() {}, preventDefault() {} }) {
            const fn = listeners.get(type);
            if (fn) return await fn(ev);
          },
        });
      }
    },
    setInputValue(sel, val) {
      inputValues.set(sel, String(val));
    },
    querySelector(sel) {
      if (!sel.startsWith("#")) return null;
      const targetId = sel.slice(1);
      if (!html.includes(`id="${targetId}"`)) return null;
      return makeNode(sel);
    },
    querySelectorAll(sel) {
      if (sel === ".series-patch-item") {
        return Array.from(patchButtons.values());
      }
      return [];
    },
    getPatchButton(seqIndex) {
      return patchButtons.get(String(seqIndex)) || null;
    },
  };
}

test("store.setMessages preserves active series selection and does not emit EVENT_MESSAGE_SELECTED", () => {
  const selectedMessages = [];
  const unsub = store.subscribe((event, payload) => {
    if (event === EVENT_MESSAGE_SELECTED) {
      selectedMessages.push(payload);
    }
  });

  try {
    store.setFolders([
      { id: 1, name: "INBOX", unread_count: 0, is_imap: true },
      { id: 2, name: "Drafts", unread_count: 2, is_imap: false },
    ]);
    store.selectFolder(2);
    store.selectSeries("ser_edit_001");
    selectedMessages.length = 0;

    store.setMessages([
      { id: 101, folder_id: 2, subject: "[PATCH 0/1] cover", from_addr: "dev@example.com", date: "2026-11-29T00:00:00Z", is_read: 1 },
      { id: 102, folder_id: 2, subject: "[PATCH 1/1] change", from_addr: "dev@example.com", date: "2026-11-29T00:00:01Z", is_read: 1 },
    ]);

    assert.equal(store.getState().selectedSeriesId, "ser_edit_001");
    assert.equal(store.getState().selectedMessageId, null);
    assert.equal(store.getState().selectedMessageIndex, -1);
    assert.deepEqual(selectedMessages, []);
  } finally {
    unsub();
    store.selectSeries(null);
  }
});

test("SeriesWorkspace survives Save Item + series_draft_updated SSE refresh and re-enters Edit Plain Text", async () => {
  const origFetch = globalThis.fetch;
  toasts.length = 0;
  sseInstances.length = 0;
  clearMessageDetailCache();

  let currentCoverSubject = "[PATCH 0/1] demo: cover";
  let currentCoverBody = "Initial cover body.\n";

  const buildDetail = () => ({
    series_id: "ser_edit_002",
    series_key: "topic/edit:v1",
    branch: "topic/edit",
    version: 1,
    to_addrs: ["maintainer@example.com"],
    cc_addrs: ["list@example.com"],
    in_reply_to: "",
    status: "draft",
    send_delay_sec: 2,
    from_email: "dev@example.com",
    smtp_host: "smtp.example.com",
    is_sending_now: false,
    sent_count: 0,
    total_count: 2,
    warnings: [],
    items: [
      {
        series_id: "ser_edit_002",
        seq_index: 0,
        is_cover_letter: true,
        draft_msg_id: "301",
        rfc_message_id: "<cover-edit@example.com>",
        subject: currentCoverSubject,
        status: "draft",
        extra_to: [],
        extra_cc: [],
        body: currentCoverBody,
      },
      {
        series_id: "ser_edit_002",
        seq_index: 1,
        is_cover_letter: false,
        draft_msg_id: "302",
        rfc_message_id: "<patch1-edit@example.com>",
        subject: "[PATCH 1/1] demo: patch 1",
        status: "draft",
        extra_to: [],
        extra_cc: [],
        body: "Patch 1 body.\n---\ndiff --git a/a.c b/a.c\n",
      },
    ],
  });

  let channel = null;

  globalThis.fetch = async (url, init = {}) => {
    const urlStr = String(url);
    const method = (init.method || "GET").toUpperCase();

    if (urlStr.endsWith("/api/series/ser_edit_002") && method === "GET") {
      return { ok: true, status: 200, json: async () => buildDetail() };
    }
    if (urlStr.endsWith("/api/series/ser_edit_002/items/0") && method === "PUT") {
      const payload = JSON.parse(init.body || "{}");
      currentCoverSubject = payload.subject || currentCoverSubject;
      currentCoverBody = payload.body ?? currentCoverBody;
      // Simulate server emitting series_draft_updated SSE event on Save Item
      if (sseInstances.length > 0) {
        sseInstances[sseInstances.length - 1].emit("series_draft_updated", {
          series_id: "ser_edit_002",
          series_key: "topic/edit:v1",
          seq_index: 0,
          status: "draft",
        });
      }
      return { ok: true, status: 200, json: async () => ({ warnings: [] }) };
    }
    if (urlStr.endsWith("/api/series") && method === "GET") {
      return { ok: true, status: 200, json: async () => ({ series: [buildDetail()] }) };
    }
    if (urlStr.endsWith("/api/folders") && method === "GET") {
      return {
        ok: true,
        status: 200,
        json: async () => [
          { id: 1, name: "INBOX", unread_count: 0, is_imap: true },
          { id: 2, name: "Drafts", unread_count: 2, is_imap: false },
        ],
      };
    }
    if (urlStr.includes("/api/messages?folder_id=2") && method === "GET") {
      return {
        ok: true,
        status: 200,
        json: async () => [
          { id: 301, folder_id: 2, message_id: "<cover-edit@example.com>", subject: currentCoverSubject, from_addr: "dev@example.com", date: "2026-11-29T00:00:00Z", is_read: 1 },
          { id: 302, folder_id: 2, message_id: "<patch1-edit@example.com>", subject: "[PATCH 1/1] demo: patch 1", from_addr: "dev@example.com", date: "2026-11-29T00:00:01Z", is_read: 1 },
        ],
      };
    }
    if (urlStr.includes("/api/messages/301") && method === "GET") {
      throw new Error("ViewerPane must not fetch single message 301 while ser_edit_002 is selected");
    }
    throw new Error(`Unexpected fetch: ${method} ${urlStr}`);
  };

  try {
    const viewerContainer = createViewerMockContainer();
    renderViewerPane(viewerContainer);

    channel = new NotificationChannel(store);
    channel.connect();

    store.setFolders([
      { id: 1, name: "INBOX", unread_count: 0, is_imap: true },
      { id: 2, name: "Drafts", unread_count: 2, is_imap: false },
    ]);
    store.setSeriesList([buildDetail()]);
    store.selectFolder(2);
    // Pre-populate stale message detail cache for draft 301
    setCachedMessageDetail(301, {
      message: { id: 301, message_id: "<cover-edit@example.com>", subject: currentCoverSubject, body_plain: currentCoverBody },
      comments: [],
    });

    // Open series workspace
    store.selectSeries("ser_edit_002");
    await new Promise((r) => origSetTimeout(r, 30));

    assert.equal(viewerContainer.innerHTML.includes('id="series-workspace"'), true);
    assert.equal(viewerContainer.innerHTML.includes('id="series-diff-preview"'), true);

    // First edit: enter Edit Plain Text, modify, and click Save Item
    await viewerContainer.querySelector("#btn-series-mode-edit").trigger("click");
    assert.equal(viewerContainer.innerHTML.includes('id="series-item-body-textarea"'), true);

    viewerContainer.setInputValue("#series-item-subject-input", "[PATCH 0/1] demo: cover v2");
    viewerContainer.setInputValue("#series-item-body-textarea", "Edited cover body line 1.\n");
    await viewerContainer.querySelector("#btn-series-save-item").trigger("click");

    // Wait past the 300ms debouncedSyncFolders window triggered by series_draft_updated SSE
    await new Promise((r) => origSetTimeout(r, 450));

    // SeriesWorkspace must remain mounted (never clobbered by ViewerPane) and stale draft cache must be invalidated
    assert.equal(store.getState().selectedSeriesId, "ser_edit_002");
    assert.equal(store.getState().selectedMessageId, null);
    assert.equal(viewerContainer.innerHTML.includes('id="series-workspace"'), true);
    assert.equal(viewerContainer.innerHTML.includes('id="btn-edit-draft"'), false);
    assert.equal(getCachedMessageDetail(301), null);

    // Switch to Diff View and verify updated content is shown
    await viewerContainer.querySelector("#btn-series-mode-preview").trigger("click");
    assert.equal(viewerContainer.innerHTML.includes('id="series-diff-preview"'), true);
    assert.equal(viewerContainer.innerHTML.includes("Edited cover body line 1."), true);

    // Click Edit Plain Text a SECOND time and verify it transitions cleanly back into edit mode
    await viewerContainer.querySelector("#btn-series-mode-edit").trigger("click");
    assert.equal(viewerContainer.innerHTML.includes('id="series-item-body-textarea"'), true);
    assert.equal(viewerContainer.innerHTML.includes("Edited cover body line 1."), true);
    assert.equal(viewerContainer.innerHTML.includes('id="btn-series-save-item"'), true);

    // Second Save Item also works cleanly
    viewerContainer.setInputValue("#series-item-subject-input", "[PATCH 0/1] demo: cover v3");
    viewerContainer.setInputValue("#series-item-body-textarea", "Edited cover body line 2.\n");
    await viewerContainer.querySelector("#btn-series-save-item").trigger("click");
    await new Promise((r) => origSetTimeout(r, 450));

    assert.equal(viewerContainer.innerHTML.includes('id="series-workspace"'), true);
    assert.equal(viewerContainer.innerHTML.includes("Edited cover body line 2."), true);
  } finally {
    if (channel) channel.disconnect();
    globalThis.fetch = origFetch;
    store.selectSeries(null);
    store.setSeriesList([]);
    clearMessageDetailCache();
  }
});

test("renderSeriesWorkspace resets editMode and selectedSeqIndex when switching to another series", async () => {
  const origFetch = globalThis.fetch;

  const seriesA = {
    series_id: "ser_a",
    series_key: "topic/a:v1",
    version: 1,
    to_addrs: ["dev@example.com"],
    cc_addrs: [],
    status: "draft",
    send_delay_sec: 2,
    is_sending_now: false,
    items: [
      { series_id: "ser_a", seq_index: 0, is_cover_letter: true, draft_msg_id: "401", subject: "A cover", status: "draft", body: "A0" },
      { series_id: "ser_a", seq_index: 1, is_cover_letter: false, draft_msg_id: "402", subject: "A patch 1", status: "draft", body: "A1" },
    ],
  };
  const seriesB = {
    series_id: "ser_b",
    series_key: "topic/b:v1",
    version: 1,
    to_addrs: ["dev@example.com"],
    cc_addrs: [],
    status: "draft",
    send_delay_sec: 2,
    is_sending_now: false,
    items: [
      { series_id: "ser_b", seq_index: 0, is_cover_letter: true, draft_msg_id: "403", subject: "B cover", status: "draft", body: "B0" },
    ],
  };

  globalThis.fetch = async (url) => {
    const s = String(url);
    if (s.endsWith("/api/series/ser_a")) return { ok: true, status: 200, json: async () => seriesA };
    if (s.endsWith("/api/series/ser_b")) return { ok: true, status: 200, json: async () => seriesB };
    throw new Error(`Unexpected fetch: ${s}`);
  };

  try {
    const container = createViewerMockContainer();
    const stateRef = {};

    store.selectSeries("ser_a");
    await renderSeriesWorkspace(container, "ser_a", stateRef);
    await container.getPatchButton(1).trigger("click");
    await container.querySelector("#btn-series-mode-edit").trigger("click");
    assert.equal(stateRef.editMode, true);
    assert.equal(stateRef.selectedSeqIndex, 1);

    store.selectSeries("ser_b");
    await renderSeriesWorkspace(container, "ser_b", stateRef);
    assert.equal(stateRef.editMode, false);
    assert.equal(stateRef.selectedSeqIndex, 0);
    assert.equal(container.innerHTML.includes('id="series-diff-preview"'), true);
    assert.equal(container.innerHTML.includes('id="series-item-body-textarea"'), false);
  } finally {
    globalThis.fetch = origFetch;
    store.selectSeries(null);
  }
});

test("SeriesWorkspace edit mode uses shared editor toolbar (no Acked/Reviewed), default-ON wrap with diff guard, and unsaved guard", async () => {
  const origFetch = globalThis.fetch;
  const origConfirm = globalThis.confirm;

  const seriesDetail = {
    series_id: "ser_unify",
    series_key: "topic/unify:v1",
    version: 1,
    to_addrs: ["dev@example.com"],
    cc_addrs: [],
    status: "draft",
    send_delay_sec: 2,
    is_sending_now: false,
    items: [
      {
        series_id: "ser_unify",
        seq_index: 0,
        is_cover_letter: true,
        draft_msg_id: "501",
        subject: "[PATCH 0/1] unify editor",
        status: "draft",
        body: "Initial cover text",
      },
      {
        series_id: "ser_unify",
        seq_index: 1,
        is_cover_letter: false,
        draft_msg_id: "502",
        subject: "[PATCH 1/1] patch item",
        status: "draft",
        body: "Short log\n\ndiff --git a/a.c b/a.c\n+line\n",
      },
    ],
  };

  globalThis.fetch = async (url) => {
    if (String(url).endsWith("/api/series/ser_unify")) {
      return { ok: true, status: 200, json: async () => seriesDetail };
    }
    throw new Error(`Unexpected fetch: ${url}`);
  };

  let confirmCalls = 0;
  let confirmResult = false;
  globalThis.confirm = () => {
    confirmCalls++;
    return confirmResult;
  };

  try {
    const container = createViewerMockContainer();
    const stateRef = {};

    store.selectSeries("ser_unify");
    await renderSeriesWorkspace(container, "ser_unify", stateRef);
    await container.querySelector("#btn-series-mode-edit").trigger("click");

    // Shared toolbar without Acked-by/Reviewed-by, with Signed-off-by/Erase/Signature/Wrap:ON/Undo/Redo
    assert.equal(container.innerHTML.includes('id="btn-insert-acked"'), false);
    assert.equal(container.innerHTML.includes('id="btn-insert-reviewed"'), false);
    assert.equal(container.innerHTML.includes('id="btn-series-insert-signed-off-by"'), true);
    assert.equal(container.innerHTML.includes('id="btn-series-erase-after-cursor"'), true);
    assert.equal(container.innerHTML.includes('id="btn-series-insert-signature"'), true);
    assert.equal(container.innerHTML.includes('id="btn-series-wrap-toggle"'), true);
    assert.equal(container.innerHTML.includes("↩ Wrap: ON"), true);
    assert.equal(container.innerHTML.includes('id="btn-series-undo"'), true);
    assert.equal(container.innerHTML.includes('id="btn-series-redo"'), true);
    assert.equal(container.innerHTML.includes('id="series-cursor-pos"'), true);

    // Clicking Signed-off-by button inserts Signed-off-by: trailer at cursor and supports Undo
    store.setConfig({ from_name: "Kernel Developer", from_email: "dev@example.com" });
    const textarea = container.querySelector("#series-item-body-textarea");
    const origBody = "Initial cover text";
    textarea.value = origBody;
    textarea.selectionStart = origBody.length;
    textarea.selectionEnd = origBody.length;
    await container.querySelector("#btn-series-insert-signed-off-by").trigger("click");
    assert.ok(
      textarea.value.includes("Signed-off-by: Kernel Developer <dev@example.com>"),
      `Expected Signed-off-by tag in series editor, got: ${textarea.value}`
    );
    await container.querySelector("#btn-series-undo").trigger("click");
    assert.equal(textarea.value, origBody);

    // Auto-wrap triggers on prose input when Wrap is ON
    const overlongProse =
      "This cover letter prose exceeds seventy-five columns and should wrap neatly here";
    textarea.value = overlongProse;
    textarea.selectionStart = overlongProse.length;
    textarea.selectionEnd = overlongProse.length;
    await textarea.trigger("input", { inputType: "insertText" });
    assert.ok(textarea.value.includes("\n"), `Expected auto-wrap in series editor, got: ${textarea.value}`);

    // Undo restores previous state
    await container.querySelector("#btn-series-undo").trigger("click");
    assert.equal(textarea.value, overlongProse);

    // Toggle Wrap OFF -> typing overlong line does not wrap
    await container.querySelector("#btn-series-wrap-toggle").trigger("click");
    assert.equal(stateRef.autoWrapEnabled, false);
    textarea.value = overlongProse + " extra";
    textarea.selectionStart = textarea.value.length;
    textarea.selectionEnd = textarea.value.length;
    await textarea.trigger("input", { inputType: "insertText" });
    assert.equal(textarea.value.includes("\n"), false);

    // Unsaved edit guard blocks switching patch when confirm returns false
    confirmResult = false;
    await container.getPatchButton(1).trigger("click");
    assert.equal(confirmCalls, 1);
    assert.equal(stateRef.selectedSeqIndex, 0);

    // Allowing discard switches to patch #1
    confirmResult = true;
    await container.getPatchButton(1).trigger("click");
    assert.equal(confirmCalls, 2);
    assert.equal(stateRef.selectedSeqIndex, 1);
  } finally {
    globalThis.fetch = origFetch;
    globalThis.confirm = origConfirm;
    store.selectSeries(null);
  }
});

test("renderDiffPreviewHtml ignores trailing '-- ' signature outside @@ hunks while preserving '--' deletions inside hunks", () => {
  const patchBody = [
    "Fix something important.",
    "",
    "Signed-off-by: Kernel Developer <dev@example.com>",
    "---",
    "diff --git a/README.md b/README.md",
    "--- a/README.md",
    "+++ b/README.md",
    "@@ -1,3 +1,2 @@",
    " Header",
    "-- deleted bullet",
    " Footer",
    "",
    "-- ",
    "Kernel Developer",
    "-sig-phone-or-bullet",
    "+sig-note",
  ].join("\n");

  const html = renderDiffPreviewHtml(patchBody);

  assert.ok(
    html.includes('<div class="series-diff-line diff-del">-- deleted bullet</div>'),
    `Expected deleted bullet inside active hunk to have diff-del, got:\n${html}`
  );
  assert.ok(
    html.includes('<div class="series-diff-line">-- </div>'),
    `Expected trailing signature delimiter '-- ' outside hunk not to have diff-del, got:\n${html}`
  );
  assert.ok(
    html.includes('<div class="series-diff-line">-sig-phone-or-bullet</div>'),
    `Expected '-' line inside trailing signature not to have diff-del, got:\n${html}`
  );
  assert.ok(
    html.includes('<div class="series-diff-line">+sig-note</div>'),
    `Expected '+' line inside trailing signature not to have diff-add, got:\n${html}`
  );

  const sqlHunkAndNoSpaceSig = [
    "diff --git a/query.sql b/query.sql",
    "--- a/query.sql",
    "+++ b/query.sql",
    "@@ -1,1 +1,1 @@",
    "--- old comment",
    "+++ new note",
    "--",
    "Kernel Developer",
    "-sig-phone",
  ].join("\n");
  const sqlHtml = renderDiffPreviewHtml(sqlHunkAndNoSpaceSig);
  assert.ok(
    sqlHtml.includes('<div class="series-diff-line diff-del">--- old comment</div>'),
    `Expected '--- old comment' inside active hunk to keep diff-del, got:\n${sqlHtml}`
  );
  assert.ok(
    sqlHtml.includes('<div class="series-diff-line diff-add">+++ new note</div>'),
    `Expected '+++ new note' inside active hunk to keep diff-add, got:\n${sqlHtml}`
  );
  assert.ok(
    sqlHtml.includes('<div class="series-diff-line">-sig-phone</div>'),
    `Expected signature after standalone '--' not to have diff-del, got:\n${sqlHtml}`
  );
});
