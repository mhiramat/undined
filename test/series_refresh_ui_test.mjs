import test from "node:test";
import assert from "node:assert/strict";

const toasts = [];
const fetchCalls = [];
let mockFetchImpl = null;

globalThis.window = {
  location: { origin: "http://127.0.0.1:8080", hash: "", pathname: "/", search: "" },
  history: { replaceState: () => {} },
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
          toasts.push({ className: el.className, text: el.innerText });
        },
      };
    }
    return null;
  },
  createElement() {
    return {
      className: "",
      innerText: "",
      remove() {},
    };
  },
};
globalThis.fetch = async (url, opts) => {
  fetchCalls.push(String(url));
  if (mockFetchImpl) {
    return mockFetchImpl(String(url), opts);
  }
  return {
    ok: true,
    json: async () => ({}),
  };
};

class MockEventSource {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 2;

  constructor(url) {
    this.url = url;
    this.readyState = MockEventSource.OPEN;
    this.listeners = new Map();
    this.onopen = null;
    this.onerror = null;
    this.closed = false;
    MockEventSource.instances.push(this);
  }

  addEventListener(type, fn) {
    this.listeners.set(type, fn);
  }

  close() {
    this.closed = true;
    this.readyState = MockEventSource.CLOSED;
  }
}
MockEventSource.instances = [];
globalThis.EventSource = MockEventSource;

import { store } from "../frontend/src/store.js";
import { fetchSeriesList } from "../frontend/src/api.js";
import { NotificationChannel } from "../frontend/src/events.js";

function makeJsonResponse(payload) {
  return {
    ok: true,
    json: async () => payload,
  };
}

test("fetchSeriesList deduplicates concurrent in-flight requests", async () => {
  fetchCalls.length = 0;
  let resolveReq;
  const pending = new Promise((r) => {
    resolveReq = r;
  });
  mockFetchImpl = async (url) => {
    assert.equal(url.endsWith("/api/series"), true);
    await pending;
    return makeJsonResponse({
      series: [{ series_id: "ser_dedup", status: "draft", items: [] }],
    });
  };

  const p1 = fetchSeriesList();
  const p2 = fetchSeriesList();
  assert.equal(fetchCalls.length, 1);

  resolveReq();
  const [r1, r2] = await Promise.all([p1, p2]);
  assert.equal(r1.length, 1);
  assert.equal(r1[0].series_id, "ser_dedup");
  assert.deepEqual(r2, r1);
});

test("NotificationChannel refreshes seriesList on Drafts sync and on SSE reconnect", async () => {
  fetchCalls.length = 0;
  MockEventSource.instances.length = 0;

  const stagedSeries = [
    {
      series_id: "ser_mcp_001",
      series_key: "topic/test:v1",
      version: 1,
      status: "draft",
      items: [
        { seq_index: 0, draft_msg_id: "501", subject: "[PATCH 0/1] cover", status: "draft" },
        { seq_index: 1, draft_msg_id: "502", subject: "[PATCH 1/1] change", status: "draft" },
      ],
    },
  ];
  const draftsFolders = [
    { id: 1, name: "INBOX", unread_count: 0, is_imap: true },
    { id: 2, name: "Drafts", unread_count: 0, is_imap: false },
  ];
  const draftMessages = [
    { id: 501, folder_id: 2, subject: "[PATCH 0/1] cover", from_addr: "dev@example.com", date: "2026-12-09T01:00:00Z", is_read: 1 },
    { id: 502, folder_id: 2, subject: "[PATCH 1/1] change", from_addr: "dev@example.com", date: "2026-12-09T01:00:01Z", is_read: 1 },
  ];

  mockFetchImpl = async (url) => {
    if (url.endsWith("/api/folders")) return makeJsonResponse(draftsFolders);
    if (url.endsWith("/api/series")) return makeJsonResponse({ series: stagedSeries });
    if (url.includes("/api/messages?folder_id=2")) return makeJsonResponse(draftMessages);
    return makeJsonResponse({});
  };

  store.setFolders(draftsFolders);
  store.setSeriesList([]);
  store.selectFolder(2);

  const channel = new NotificationChannel(store);
  channel.connect();

  try {
    assert.equal(MockEventSource.instances.length, 1);
    const es = MockEventSource.instances[0];

    // Initial open should NOT trigger a redundant reconnect resync
    es.onopen();
    assert.equal(fetchCalls.length, 0);

    // Simulate SSE interruption followed by auto-reconnect open
    es.onerror();
    es.onopen();

    // Wait for immediate fetchSeriesList + 300ms debouncedSyncFolders
    await new Promise((r) => setTimeout(r, 400));

    assert.equal(fetchCalls.some((u) => u.endsWith("/api/series")), true);
    assert.equal(fetchCalls.some((u) => u.endsWith("/api/folders")), true);
    assert.equal(fetchCalls.some((u) => u.includes("/api/messages?folder_id=2")), true);
    assert.equal(store.getState().seriesList.length, 1);
    assert.equal(store.getState().seriesList[0].series_id, "ser_mcp_001");

    // Verify Drafts-targeted sync refreshes /api/series before /api/messages
    fetchCalls.length = 0;
    store.setSeriesList([]);
    channel.debouncedSyncFolders("Drafts");
    await new Promise((r) => setTimeout(r, 400));

    const seriesIdx = fetchCalls.findIndex((u) => u.endsWith("/api/series"));
    const msgsIdx = fetchCalls.findIndex((u) => u.includes("/api/messages?folder_id=2"));
    assert.notEqual(seriesIdx, -1, "expected /api/series to be fetched during Drafts sync");
    assert.notEqual(msgsIdx, -1, "expected /api/messages to be fetched during Drafts sync");
    assert.equal(seriesIdx < msgsIdx, true, "expected /api/series to be fetched before /api/messages");
    assert.equal(store.getState().seriesList.length, 1);
  } finally {
    channel.disconnect();
    store.setSeriesList([]);
  }
});

test("NotificationChannel schedules reconnect when EventSource enters CLOSED state", () => {
  MockEventSource.instances.length = 0;
  const channel = new NotificationChannel(store);
  channel.connect();

  try {
    const es = MockEventSource.instances[0];
    es.readyState = MockEventSource.CLOSED;
    es.onerror();
    assert.notEqual(channel.reconnectTimer, null, "expected reconnect timer to be scheduled on CLOSED");
  } finally {
    channel.disconnect();
    assert.equal(channel.reconnectTimer, null, "expected disconnect() to clear reconnect timer");
  }
});
