import test from "node:test";
import assert from "node:assert/strict";

const toasts = [];
let appendedModal = null;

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

function createElementMock() {
  let inner = "";
  const listeners = new Map();
  const childMocks = new Map();
  const el = {
    id: "",
    className: "",
    innerText: "",
    textContent: "",
    disabled: false,
    get innerHTML() {
      return inner;
    },
    set innerHTML(val) {
      inner = String(val || "");
      childMocks.clear();
    },
    addEventListener(type, fn) {
      listeners.set(type, fn);
    },
    async trigger(type, ev = { stopPropagation() {}, preventDefault() {} }) {
      const fn = listeners.get(type);
      if (fn) return await fn(ev);
    },
    querySelector(sel) {
      if (!sel.startsWith("#")) return null;
      const targetId = sel.slice(1);
      if (!inner.includes(`id="${targetId}"`)) return null;
      if (!childMocks.has(sel)) {
        const child = createElementMock();
        child.id = targetId;
        childMocks.set(sel, child);
      }
      return childMocks.get(sel);
    },
    querySelectorAll() {
      return [];
    },
    remove() {
      if (appendedModal === el) {
        appendedModal = null;
      }
    },
  };
  return el;
}

globalThis.document = {
  addEventListener: () => {},
  body: {
    appendChild(el) {
      appendedModal = el;
    },
  },
  getElementById(id) {
    if (id === "toast-container") {
      return {
        appendChild(el) {
          toasts.push({ className: el.className, text: el.innerText || el.textContent || "" });
        },
      };
    }
    if (id === "series-confirm-modal-backdrop") {
      return appendedModal;
    }
    return null;
  },
  createElement() {
    return createElementMock();
  },
};
globalThis.confirm = () => true;

import { store } from "../frontend/src/store.js";
import { renderSeriesWorkspace } from "../frontend/src/components/SeriesWorkspace.js";
import { renderSummaryPane } from "../frontend/src/components/SummaryPane.js";

function createWorkspaceContainer() {
  let html = "";
  const idListeners = new Map();
  const makeBtn = (sel) => {
    if (!idListeners.has(sel)) {
      const listeners = new Map();
      idListeners.set(sel, {
        disabled: false,
        addEventListener(type, fn) {
          listeners.set(type, fn);
        },
        async trigger(type, ev = { stopPropagation() {}, preventDefault() {} }) {
          const fn = listeners.get(type);
          if (fn) return await fn(ev);
        },
      });
    }
    return idListeners.get(sel);
  };
  return {
    get innerHTML() {
      return html;
    },
    set innerHTML(val) {
      html = String(val || "");
      idListeners.clear();
    },
    querySelector(sel) {
      if (!sel.startsWith("#")) return null;
      const targetId = sel.slice(1);
      if (!html.includes(`id="${targetId}"`)) return null;
      return makeBtn(sel);
    },
    querySelectorAll() {
      return [];
    },
  };
}

function isButtonDisabledInHtml(html, id) {
  const re = new RegExp(`<button[^>]*id="${id}"[^>]*>`);
  const match = html.match(re);
  if (!match) return null;
  return /\bdisabled\b/.test(match[0]);
}

const baseSeriesDetail = {
  series_id: "ser_send_001",
  series_key: "topic/send-anim:v1",
  branch: "topic/send-anim",
  version: 1,
  from_email: "dev@example.com",
  to_addrs: ["dev@kernel.org"],
  cc_addrs: [],
  in_reply_to: "",
  status: "draft",
  send_delay_sec: 2,
  total_count: 2,
  sent_count: 0,
  is_sending_now: false,
  warnings: [],
  items: [
    {
      series_id: "ser_send_001",
      seq_index: 0,
      is_cover_letter: true,
      draft_msg_id: "6001",
      rfc_message_id: "<cover-6001@example.com>",
      subject: "[PATCH 0/1] demo cover",
      body: "Cover body",
      status: "draft",
      extra_to: [],
      extra_cc: [],
    },
    {
      series_id: "ser_send_001",
      seq_index: 1,
      is_cover_letter: false,
      draft_msg_id: "6002",
      rfc_message_id: "<patch-6002@example.com>",
      subject: "[PATCH 1/1] demo patch",
      body: "Patch body",
      status: "draft",
      extra_to: [],
      extra_cc: [],
    },
  ],
};

test("SeriesWorkspace shows spinning hourglass and disables controls while sending series", async () => {
  toasts.length = 0;
  appendedModal = null;

  let currentServerDetail = structuredClone(baseSeriesDetail);
  let resolveSendCall;
  const sendCallPromise = new Promise((resolve) => {
    resolveSendCall = resolve;
  });

  const origFetch = globalThis.fetch;
  globalThis.fetch = async (url, opts = {}) => {
    const urlStr = String(url);
    if (urlStr.endsWith("/api/series/ser_send_001") && (!opts.method || opts.method === "GET")) {
      return {
        ok: true,
        status: 200,
        json: async () => structuredClone(currentServerDetail),
      };
    }
    if (urlStr.endsWith("/api/series/ser_send_001/send") && opts.method === "POST") {
      await sendCallPromise;
      currentServerDetail = {
        ...structuredClone(baseSeriesDetail),
        status: "sending",
        is_sending_now: true,
        items: [
          { ...baseSeriesDetail.items[0], status: "sending" },
          { ...baseSeriesDetail.items[1], status: "draft" },
        ],
      };
      return {
        ok: true,
        status: 202,
        json: async () => ({ success: true, series_id: "ser_send_001", status: "sending" }),
      };
    }
    if (urlStr.endsWith("/api/series/ser_send_001/cancel") && opts.method === "POST") {
      return {
        ok: true,
        status: 200,
        json: async () => ({ success: true, series_id: "ser_send_001", cancelled: true }),
      };
    }
    throw new Error(`Unexpected fetch: ${urlStr}`);
  };

  try {
    store.setConfig({ has_external_editor: true, translate: { enabled: true, target_lang: "ja" } });
    store.setFolders([{ id: 2, name: "Drafts", unread_count: 0, is_imap: false }]);
    store.setSeriesList([structuredClone(baseSeriesDetail)]);
    store.selectFolder(2);
    store.selectSeries("ser_send_001");

    const summarySlots = new Map();
    const summaryContainer = {
      innerHTML: "",
      querySelector(sel) {
        if (!summarySlots.has(sel)) {
          summarySlots.set(sel, {
            innerHTML: "",
            addEventListener() {},
            querySelector() {
              return null;
            },
            querySelectorAll() {
              return [];
            },
          });
        }
        return summarySlots.get(sel);
      },
    };
    renderSummaryPane(summaryContainer);

    const container = createWorkspaceContainer();
    const stateRef = {};
    await renderSeriesWorkspace(container, "ser_send_001", stateRef);

    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-send"), false);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-test-self"), false);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-discard"), false);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-ext-editor"), false);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-translate"), false);
    assert.equal(container.innerHTML.includes("spinner-hourglass"), false);

    // Click Send Series -> Confirm in modal
    await container.querySelector("#btn-series-send").trigger("click");
    assert.notEqual(appendedModal, null);
    const confirmPromise = appendedModal.querySelector("#btn-confirm-send-series").trigger("click");

    // Immediately while POST /send is in-flight, hourglass spinner appears and buttons are disabled
    assert.equal(container.innerHTML.includes("spinner-hourglass"), true);
    assert.equal(container.innerHTML.includes("⏳"), true);
    assert.equal(store.isAnySeriesSending(), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-send"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-test-self"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-discard"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-save-headers"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-mode-preview"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-mode-edit"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-translate"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-ext-editor"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-pause"), false);

    // Finish POST /send
    resolveSendCall();
    await confirmPromise;

    assert.equal(container.innerHTML.includes("series-item-badge sending"), true);
    assert.equal(container.innerHTML.includes("spinner-hourglass"), true);

    // Per-item sent SSE progress must keep series status as "sending" (not prematurely "sent")
    store.updateSeriesProgress({
      series_id: "ser_send_001",
      seq_index: 0,
      status: "sent",
      sent_count: 1,
      total_count: 2,
    });
    assert.equal(store.getState().seriesList[0].status, "sending");
    assert.equal(store.isAnySeriesSending(), true);

    // Clicking Pause disables the Pause button with hourglass animation
    await container.querySelector("#btn-series-pause").trigger("click");
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-pause"), true);
    assert.equal(container.innerHTML.includes("Pausing…"), true);

    // Final series-level sent event removes completed series from Drafts and clears busy/selection state
    store.updateSeriesProgress({
      series_id: "ser_send_001",
      status: "sent",
      sent_count: 2,
      total_count: 2,
    });
    assert.equal(store.getState().seriesList.length, 0);
    assert.equal(store.getState().selectedSeriesId, null);
    assert.equal(store.isAnySeriesSending(), false);
    assert.equal(summaryContainer.querySelector(".summary-table-container").innerHTML.includes("ser_send_001"), false);

    // Defensive: setSeriesList must exclude any sent series from Drafts
    store.setSeriesList([
      {
        series_id: "ser_sent_hidden",
        series_key: "topic/done:v1",
        version: 1,
        to_addrs: ["dev@example.com"],
        status: "sent",
        items: [{ seq_index: 0, draft_msg_id: "999", subject: "[PATCH 0/1] done", status: "sent" }],
      },
    ]);
    assert.equal(store.getState().seriesList.length, 0);
    assert.equal(summaryContainer.querySelector(".summary-table-container").innerHTML.includes("ser_sent_hidden"), false);
  } finally {
    globalThis.fetch = origFetch;
    store.setSeriesBusy("ser_send_001", false);
    store.selectSeries(null);
    store.setSeriesList([]);
    store.setConfig(null);
  }
});

test("SeriesWorkspace locks buttons and shows spinning hourglass during Test Send to Self", async () => {
  toasts.length = 0;

  let resolveTestSend;
  const testSendPromise = new Promise((resolve) => {
    resolveTestSend = resolve;
  });

  const origFetch = globalThis.fetch;
  globalThis.fetch = async (url, opts = {}) => {
    const urlStr = String(url);
    if (urlStr.endsWith("/api/series/ser_send_001") && (!opts.method || opts.method === "GET")) {
      return {
        ok: true,
        status: 200,
        json: async () => structuredClone(baseSeriesDetail),
      };
    }
    if (urlStr.endsWith("/api/series/ser_send_001/test-send-self") && opts.method === "POST") {
      await testSendPromise;
      return {
        ok: true,
        status: 200,
        json: async () => ({ success: true, sent_count: 2 }),
      };
    }
    throw new Error(`Unexpected fetch: ${urlStr}`);
  };

  try {
    store.setConfig({ has_external_editor: true, translate: { enabled: true, target_lang: "ja" } });
    store.setFolders([{ id: 2, name: "Drafts", unread_count: 0, is_imap: false }]);
    store.setSeriesList([structuredClone(baseSeriesDetail)]);
    store.selectFolder(2);
    store.selectSeries("ser_send_001");

    const summarySlots = new Map();
    const summaryContainer = {
      innerHTML: "",
      querySelector(sel) {
        if (!summarySlots.has(sel)) {
          summarySlots.set(sel, {
            innerHTML: "",
            addEventListener() {},
            querySelector() {
              return null;
            },
            querySelectorAll() {
              return [];
            },
          });
        }
        return summarySlots.get(sel);
      },
    };
    renderSummaryPane(summaryContainer);

    const container = createWorkspaceContainer();
    const stateRef = {};
    await renderSeriesWorkspace(container, "ser_send_001", stateRef);

    const clickPromise = container.querySelector("#btn-series-test-self").trigger("click");

    // While test-send-self is running: buttons locked, hourglass spinning in workspace & SummaryPane
    assert.equal(container.innerHTML.includes("spinner-hourglass"), true);
    assert.equal(container.innerHTML.includes("Sending Test…"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-test-self"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-send"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-discard"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-save-headers"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-mode-edit"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-ext-editor"), true);
    assert.equal(
      summaryContainer.querySelector(".summary-table-container").innerHTML.includes("spinner-hourglass"),
      true
    );

    resolveTestSend();
    await clickPromise;

    // After test-send-self completes: buttons re-enabled and hourglass cleared
    assert.equal(container.innerHTML.includes("spinner-hourglass"), false);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-test-self"), false);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-send"), false);
    assert.equal(store.isAnySeriesSending(), false);
  } finally {
    globalThis.fetch = origFetch;
    store.setSeriesBusy("ser_send_001", false);
    store.selectSeries(null);
    store.setSeriesList([]);
    store.setConfig(null);
  }
});

test("SeriesWorkspace renders missing Signed-off-by as red blocker and prevents series send", async () => {
  toasts.length = 0;
  appendedModal = null;

  const detailWithBlocker = {
    ...structuredClone(baseSeriesDetail),
    warnings: [
      {
        seq_index: 1,
        code: "missing_signed_off_by",
        message: "Patch 1 is missing a Signed-off-by: trailer.",
        blocking: true,
      },
      {
        seq_index: 1,
        code: "spaces_instead_of_tabs",
        message: "Patch 1 has leading spaces instead of tabs.",
        blocking: false,
      },
    ],
  };

  const origFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    const u = String(url);
    if (u.endsWith("/api/series/ser_send_001")) {
      return { ok: true, json: async () => detailWithBlocker };
    }
    throw new Error(`Unexpected fetch: ${u}`);
  };

  try {
    store.setFolders([
      { id: 1, name: "INBOX", unread_count: 0, is_imap: true },
      { id: 2, name: "Drafts", unread_count: 0, is_imap: false },
    ]);
    store.setSeriesList([detailWithBlocker]);
    store.selectSeries("ser_send_001");

    const container = createWorkspaceContainer();
    const stateRef = { selectedSeqIndex: 1 };
    await renderSeriesWorkspace(container, "ser_send_001", stateRef);

    // Red blocker banner is rendered collapsed by default (<details> without open), non-blocking warning banner is separate, and send button is disabled
    assert.equal(container.innerHTML.includes('<details class="series-blocker-banner" id="series-blocker-banner" role="alert">'), true);
    assert.equal(container.innerHTML.includes('<details class="series-blocker-banner" id="series-blocker-banner" role="alert" open>'), false);
    assert.equal(container.innerHTML.includes("Patch 1 is missing a Signed-off-by: trailer."), true);
    assert.equal(container.innerHTML.includes('class="series-warning-banner"'), true);
    assert.equal(container.innerHTML.includes("Patch 1 has leading spaces instead of tabs."), true);
    assert.equal(container.innerHTML.includes("has-blocker"), true);
    assert.equal(isButtonDisabledInHtml(container.innerHTML, "btn-series-send"), true);

    // Explicitly expanded state renders <details ... open>
    stateRef.blockerBannerExpanded = true;
    await renderSeriesWorkspace(container, "ser_send_001", stateRef);
    assert.equal(container.innerHTML.includes('<details class="series-blocker-banner" id="series-blocker-banner" role="alert" open>'), true);

    // Clicking disabled send button must not open confirmation modal
    await container.querySelector("#btn-series-send").trigger("click");
    assert.equal(appendedModal, null);
  } finally {
    globalThis.fetch = origFetch;
    store.selectSeries(null);
    store.setSeriesList([]);
  }
});

test("SeriesWorkspace preserves #series-patch-list scroll position when switching patches in the same series", async () => {
  const seriesA = structuredClone(baseSeriesDetail);
  const seriesB = {
    ...structuredClone(baseSeriesDetail),
    series_id: "ser_send_002",
    series_key: "other-series",
  };

  const origFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    const u = String(url);
    if (u.endsWith("/api/series/ser_send_001")) {
      return { ok: true, json: async () => seriesA };
    }
    if (u.endsWith("/api/series/ser_send_002")) {
      return { ok: true, json: async () => seriesB };
    }
    throw new Error(`Unexpected fetch: ${u}`);
  };

  function createScrollableSeriesContainer() {
    let html = "";
    const idEls = new Map();
    let patchItemBtns = [];

    const makeEl = (sel) => {
      if (!idEls.has(sel)) {
        const listeners = new Map();
        idEls.set(sel, {
          disabled: false,
          scrollTop: 0,
          scrollLeft: 0,
          addEventListener(type, fn) {
            listeners.set(type, fn);
          },
          async trigger(type, ev = { stopPropagation() {}, preventDefault() {} }) {
            const fn = listeners.get(type);
            if (fn) return await fn(ev);
          },
        });
      }
      return idEls.get(sel);
    };

    return {
      get innerHTML() {
        return html;
      },
      set innerHTML(val) {
        html = String(val || "");
        idEls.clear();
        patchItemBtns = [];
        const re = /class="series-patch-item[^"]*"\s+data-seq-index="(\d+)"/g;
        let m;
        while ((m = re.exec(html)) !== null) {
          const seq = m[1];
          const listeners = new Map();
          patchItemBtns.push({
            getAttribute(attr) {
              return attr === "data-seq-index" ? seq : null;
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
      querySelector(sel) {
        if (!sel.startsWith("#")) return null;
        const targetId = sel.slice(1);
        if (!html.includes(`id="${targetId}"`)) return null;
        return makeEl(sel);
      },
      querySelectorAll(sel) {
        if (sel === ".series-patch-item") return patchItemBtns;
        return [];
      },
    };
  }

  try {
    store.setSeriesList([seriesA, seriesB]);
    store.selectSeries("ser_send_001");

    const container = createScrollableSeriesContainer();
    const stateRef = {};
    await renderSeriesWorkspace(container, "ser_send_001", stateRef);

    const listBefore = container.querySelector("#series-patch-list");
    assert.ok(listBefore, "#series-patch-list must exist");
    listBefore.scrollTop = 340;
    listBefore.scrollLeft = 12;

    // Click patch #1 in the series list
    const patch1Btn = container.querySelectorAll(".series-patch-item").find((b) => b.getAttribute("data-seq-index") === "1");
    assert.ok(patch1Btn, "patch #1 button must exist");
    await patch1Btn.trigger("click");

    const listAfterClick = container.querySelector("#series-patch-list");
    assert.notEqual(listAfterClick, listBefore, "DOM should have re-rendered");
    assert.equal(listAfterClick.scrollTop, 340, "scrollTop must be preserved when selecting another patch in the same series");
    assert.equal(listAfterClick.scrollLeft, 12, "scrollLeft must be preserved when selecting another patch in the same series");

    // Switching to a different series must reset scroll position to 0
    store.selectSeries("ser_send_002");
    await renderSeriesWorkspace(container, "ser_send_002", stateRef);
    const listAfterSwitch = container.querySelector("#series-patch-list");
    assert.equal(listAfterSwitch.scrollTop, 0, "scrollTop must reset to 0 when switching to a different series");
    assert.equal(listAfterSwitch.scrollLeft, 0, "scrollLeft must reset to 0 when switching to a different series");
  } finally {
    globalThis.fetch = origFetch;
    store.selectSeries(null);
    store.setSeriesList([]);
  }
});
