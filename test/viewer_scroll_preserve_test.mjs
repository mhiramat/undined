import test from "node:test";
import assert from "node:assert/strict";

// Minimal browser globals for frontend ES modules in Node test environment
globalThis.window = {
  location: { origin: "http://127.0.0.1:8080" },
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
  getElementById: () => null,
};
globalThis.fetch = async () => ({
  ok: true,
  async json() {
    return { comment: { id: 99 } };
  },
});

import { store } from "../frontend/src/store.js";
import { renderViewerPane } from "../frontend/src/components/ViewerPane.js";
import { renderSideDiff } from "../frontend/src/components/SideDiff.js";

/**
 * Simulates a real DOM container where assigning `innerHTML` destroys
 * previous child elements and creates a fresh `#viewer-diff-body` with
 * scrollTop = 0 and scrollLeft = 0.
 */
function createRealisticViewerContainer(clientWidth = 1200) {
  let _innerHTML = "";
  let _bodyContainer = null;

  function createBodyEl() {
    let bodyHtml = "";
    return {
      clientWidth,
      scrollTop: 0,
      scrollLeft: 0,
      get innerHTML() {
        return bodyHtml;
      },
      set innerHTML(val) {
        bodyHtml = String(val);
      },
      querySelectorAll() {
        return [];
      },
      querySelector() {
        return null;
      },
    };
  }

  return {
    clientWidth,
    get innerHTML() {
      return _innerHTML;
    },
    set innerHTML(val) {
      _innerHTML = String(val);
      // Recreate #viewer-diff-body whenever innerHTML is replaced (just like real DOM)
      _bodyContainer = _innerHTML.includes('id="viewer-diff-body"') ? createBodyEl() : null;
    },
    querySelectorAll() {
      return [];
    },
    querySelector(sel) {
      if (sel === "#viewer-diff-body") {
        return _bodyContainer;
      }
      return null;
    },
  };
}

const patchDetailA = {
  message: {
    id: 20101,
    folder_id: 1,
    message_id: "20261224010000.100-1-dev@example.com",
    subject: "[PATCH 1/2] tracing: Fix buffer handling",
    from_name: "Kernel Developer",
    from_addr: "dev@example.com",
    to_addr: "linux-kernel@vger.kernel.org",
    date: "2026-12-24T01:00:00Z",
    is_read: 1,
    is_patch: 1,
    body_plain: "Fix buffer handling.\n\n---\n",
  },
  parsed_diff: {
    is_patch: true,
    preamble: "Fix buffer handling.\nSigned-off-by: Kernel Developer <dev@example.com>",
    files: [
      {
        old_path: "kernel/trace/trace.c",
        new_path: "kernel/trace/trace.c",
        hunks: [
          {
            header: "@@ -100,4 +100,5 @@",
            section: "static int trace_foo(void)",
            paired_rows: [
              {
                row_idx: 0,
                left: { line_no: 100, type: "ctx", content: "\tint ret = 0;" },
                right: { line_no: 100, type: "ctx", content: "\tint ret = 0;" },
              },
              {
                row_idx: 1,
                left: { line_no: null, type: "empty", content: "" },
                right: { line_no: 101, type: "add", content: "\tret = check_buf();" },
              },
            ],
            unified_lines: [
              { old_no: 100, new_no: 100, type: "ctx", content: "\tint ret = 0;" },
              { old_no: null, new_no: 101, type: "add", content: "\tret = check_buf();" },
            ],
          },
        ],
      },
    ],
  },
  comments: [],
};

const patchDetailB = {
  ...patchDetailA,
  message: {
    ...patchDetailA.message,
    id: 20102,
    message_id: "20261224010000.100-2-dev@example.com",
    subject: "[PATCH 2/2] tracing: Add selftest",
  },
  comments: [],
};

test("ViewerPane preserves scroll position when adding, syncing, or discarding inline comments on the same patch", () => {
  const viewerContainer = createRealisticViewerContainer(1200);
  renderViewerPane(viewerContainer);

  // Render initial patch message A
  store.setActiveMessageDetail({ ...patchDetailA, comments: [] });
  const initialBody = viewerContainer.querySelector("#viewer-diff-body");
  assert.ok(initialBody, "#viewer-diff-body must be mounted");

  // User scrolls down and right inside the patch diff
  initialBody.scrollTop = 640;
  initialBody.scrollLeft = 32;

  // 1. User adds an inline comment -> triggers EVENT_NOTES_UPDATED -> ViewerPane re-renders
  store.setNote("kernel/trace/trace.c", 101, "Should we check for NULL here?", "new");

  const bodyAfterAdd = viewerContainer.querySelector("#viewer-diff-body");
  assert.ok(bodyAfterAdd, "#viewer-diff-body must exist after adding a note");
  assert.notEqual(bodyAfterAdd, initialBody, "DOM should have been re-rendered");
  assert.equal(bodyAfterAdd.scrollTop, 640, "scrollTop must be preserved after adding an inline comment");
  assert.equal(bodyAfterAdd.scrollLeft, 32, "scrollLeft must be preserved after adding an inline comment");
  assert.ok(
    bodyAfterAdd.innerHTML.includes("Should we check for NULL here?"),
    "Inline comment text must be rendered"
  );

  // 2. SSE sync arrives for the same message (setActiveMessageDetail with updated comments)
  store.setActiveMessageDetail({
    ...patchDetailA,
    comments: [
      {
        id: 99,
        message_id: patchDetailA.message.message_id,
        file_path: "kernel/trace/trace.c",
        line_no: 101,
        side: "new",
        state: "draft",
        author: "user",
        text: "Should we check for NULL here?",
      },
    ],
  });

  const bodyAfterSse = viewerContainer.querySelector("#viewer-diff-body");
  assert.equal(bodyAfterSse.scrollTop, 640, "scrollTop must be preserved after SSE comment sync");
  assert.equal(bodyAfterSse.scrollLeft, 32, "scrollLeft must be preserved after SSE comment sync");

  // 3. User discards the inline comment -> triggers EVENT_NOTES_UPDATED
  store.setNote("kernel/trace/trace.c", 101, "", "new");

  const bodyAfterDiscard = viewerContainer.querySelector("#viewer-diff-body");
  assert.equal(bodyAfterDiscard.scrollTop, 640, "scrollTop must be preserved after discarding an inline comment");
  assert.equal(bodyAfterDiscard.scrollLeft, 32, "scrollLeft must be preserved after discarding an inline comment");

  // 4. User switches to a different patch message B -> scroll position must reset to top (0, 0)
  store.setActiveMessageDetail({ ...patchDetailB, comments: [] });

  const bodyAfterSwitch = viewerContainer.querySelector("#viewer-diff-body");
  assert.equal(bodyAfterSwitch.scrollTop, 0, "scrollTop must reset to 0 when switching to a different message");
  assert.equal(bodyAfterSwitch.scrollLeft, 0, "scrollLeft must reset to 0 when switching to a different message");
});

test("SideDiff preserves scroll position on ResizeObserver re-render", () => {
  let resizeCallback = null;
  class MockResizeObserver {
    constructor(cb) {
      resizeCallback = cb;
    }
    observe() {}
    disconnect() {}
  }
  globalThis.ResizeObserver = MockResizeObserver;
  globalThis.window.ResizeObserver = MockResizeObserver;

  let html = "";
  const diffContainer = {
    clientWidth: 1200,
    scrollTop: 0,
    scrollLeft: 0,
    get innerHTML() {
      return html;
    },
    set innerHTML(val) {
      html = String(val);
      // Simulate browser resetting scroll position when innerHTML is cleared/replaced
      this.scrollTop = 0;
      this.scrollLeft = 0;
    },
    querySelectorAll() {
      return [];
    },
  };

  renderSideDiff(diffContainer, patchDetailA.parsed_diff);
  diffContainer.scrollTop = 480;
  diffContainer.scrollLeft = 20;

  // Trigger responsive switch from Side-by-Side (1200px) to Unified (800px)
  diffContainer.clientWidth = 800;
  resizeCallback([{ contentRect: { width: 800 } }]);

  assert.equal(diffContainer.scrollTop, 480, "SideDiff must preserve scrollTop across responsive re-render");
  assert.equal(diffContainer.scrollLeft, 20, "SideDiff must preserve scrollLeft across responsive re-render");

  delete globalThis.ResizeObserver;
  delete globalThis.window.ResizeObserver;
});
