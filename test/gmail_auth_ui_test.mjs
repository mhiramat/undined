import test from "node:test";
import assert from "node:assert/strict";

const createdToasts = [];
const mockToastContainer = {
  appendChild(el) {
    createdToasts.push(el);
  },
};

// Minimal browser globals for frontend ES modules in Node test environment
globalThis.window = {
  innerWidth: 1280,
  innerHeight: 800,
  location: { origin: "http://127.0.0.1:8080", search: "" },
  addEventListener: () => {},
  removeEventListener: () => {},
  open: () => ({ closed: false }),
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
    if (id === "toast-container") return mockToastContainer;
    return null;
  },
  createElement(tag) {
    return {
      tagName: tag.toUpperCase(),
      className: "",
      innerText: "",
      remove() {},
    };
  },
};

import { store } from "../frontend/src/store.js";
import { startGmailAuth, logoutGmailAuth } from "../frontend/src/api.js";
import { NotificationChannel } from "../frontend/src/events.js";
import { renderFolderPane } from "../frontend/src/components/FolderPane.js";

function createFolderContainer() {
  const listeners = new Map();
  const makeElem = (id) => ({
    id,
    style: {},
    offsetWidth: 240,
    offsetHeight: 160,
    getBoundingClientRect: () => ({ top: 20, bottom: 44, left: 100, right: 124 }),
    addEventListener(type, fn) {
      listeners.set(`${id}:${type}`, fn);
    },
    contains: () => false,
  });

  return {
    innerHTML: "",
    listeners,
    addEventListener: () => {},
    querySelector(sel) {
      if (!sel.startsWith("#")) return null;
      const id = sel.slice(1);
      if (this.innerHTML.includes(`id="${id}"`)) {
        return makeElem(id);
      }
      return null;
    },
    querySelectorAll() {
      return [];
    },
  };
}

class MockEventSource {
  constructor(url) {
    this.url = url;
    this.listeners = new Map();
  }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) {
      this.listeners.set(type, []);
    }
    this.listeners.get(type).push(fn);
  }
  emit(type, payload) {
    const handlers = this.listeners.get(type) || [];
    for (const fn of handlers) {
      fn({ data: JSON.stringify(payload) });
    }
  }
  close() {}
}

test("FolderPane renders distinct provider tooltips for Gmail REST API vs IMAP", () => {
  const origFetch = globalThis.fetch;
  globalThis.fetch = async () => ({ ok: true, json: async () => ({ status: "idle" }) });
  try {
    const container = createFolderContainer();
    renderFolderPane(container);

    store.setConfig({ gmail: { enabled: false, auth_state: "disabled" } });
    store.setFolders([
      { id: 1, name: "INBOX", is_imap: true, sync_provider: "imap", unread_count: 2 },
      { id: 2, name: "Gmail-INBOX", is_imap: false, sync_provider: "gmail", unread_count: 1 },
      { id: 3, name: "TODO", is_imap: false, sync_provider: "", unread_count: 0 },
    ]);

    assert.ok(
      container.innerHTML.includes('title="Synced via Gmail REST API"'),
      "expected Gmail folder tooltip"
    );
    assert.ok(
      container.innerHTML.includes('title="Synced via IMAP"'),
      "expected IMAP folder tooltip"
    );
  } finally {
    globalThis.fetch = origFetch;
  }
});

test("FolderPane shows Gmail auth banner for unauthenticated/needs_reauth and hides when disabled or authenticated", () => {
  const origFetch = globalThis.fetch;
  globalThis.fetch = async () => ({ ok: true, json: async () => ({ status: "idle" }) });
  try {
    const container = createFolderContainer();
    renderFolderPane(container);

    // 1. Disabled -> hidden
    store.setConfig({ gmail: { enabled: false, auth_state: "disabled" } });
    assert.ok(!container.innerHTML.includes('id="gmail-auth-banner"'));

    // 2. Unauthenticated -> banner + Authenticate Gmail button
    store.setConfig({ gmail: { enabled: true, auth_state: "unauthenticated", configured_email: "dev@kernel.org" } });
    assert.ok(container.innerHTML.includes('id="gmail-auth-banner"'));
    assert.ok(container.innerHTML.includes('id="btn-gmail-banner-auth"'));
    assert.ok(container.innerHTML.includes("Authenticate Gmail"));

    // 3. Needs reauth -> banner + Re-authenticate Gmail button + last_error
    store.setConfig({
      gmail: {
        enabled: true,
        auth_state: "needs_reauth",
        last_error: "invalid_grant: expired",
      },
    });
    assert.ok(container.innerHTML.includes('id="gmail-auth-banner"'));
    assert.ok(container.innerHTML.includes("Re-authenticate Gmail"));
    assert.ok(container.innerHTML.includes("invalid_grant: expired"));

    // 4. Authenticated -> banner hidden
    store.setConfig({
      gmail: {
        enabled: true,
        auth_state: "authenticated",
        authenticated_email: "dev@kernel.org",
      },
    });
    assert.ok(!container.innerHTML.includes('id="gmail-auth-banner"'));
  } finally {
    globalThis.fetch = origFetch;
  }
});

test("Gmail auth API POST requests include Content-Type: application/json and FolderPane validates auth_url with sanitizeHttpUrl", async () => {
  const origFetch = globalThis.fetch;
  const origOpen = globalThis.window.open;
  const fetchCalls = [];
  let openedUrls = [];

  globalThis.window.open = (url) => {
    openedUrls.push(url);
    return null; // Simulate popup blocked so fallback link renders
  };

  let mockAuthUrl = "javascript:alert(1)";
  globalThis.fetch = async (url, opts = {}) => {
    fetchCalls.push({ url: String(url), opts });
    if (String(url).includes("/api/auth/gmail/start")) {
      return {
        ok: true,
        json: async () => ({ status: "ok", auth_url: mockAuthUrl, expires_in_sec: 300 }),
      };
    }
    if (String(url).includes("/api/auth/gmail/logout")) {
      return {
        ok: true,
        json: async () => ({ enabled: true, auth_state: "unauthenticated", sync_labels: [] }),
      };
    }
    return { ok: true, json: async () => ({ status: "idle" }) };
  };

  try {
    // 1. Direct API checks for Content-Type: application/json
    await startGmailAuth();
    await logoutGmailAuth(true);

    const startCall = fetchCalls.find((c) => c.url.endsWith("/api/auth/gmail/start"));
    const logoutCall = fetchCalls.find((c) => c.url.endsWith("/api/auth/gmail/logout"));
    assert.equal(startCall.opts.method, "POST");
    assert.equal(startCall.opts.headers["Content-Type"], "application/json");
    assert.equal(logoutCall.opts.method, "POST");
    assert.equal(logoutCall.opts.headers["Content-Type"], "application/json");
    assert.equal(JSON.parse(logoutCall.opts.body).no_revoke, true);

    // 2. FolderPane rejects unsafe javascript: auth_url
    const container = createFolderContainer();
    renderFolderPane(container);
    store.setConfig({ gmail: { enabled: true, auth_state: "unauthenticated" } });

    await container.listeners.get("btn-gmail-banner-auth:click")({ stopPropagation() {} });
    assert.equal(openedUrls.length, 0, "unsafe javascript: URL must not call window.open");
    assert.ok(!container.innerHTML.includes('id="gmail-auth-fallback-link"'), "unsafe URL must not render fallback link");

    // 3. Valid https auth_url renders sanitized fallback link when popup is blocked
    mockAuthUrl = "https://accounts.google.com/o/oauth2/v2/auth?client_id=test&state=abc";
    await container.listeners.get("btn-gmail-banner-auth:click")({ stopPropagation() {} });
    assert.deepEqual(openedUrls, [mockAuthUrl]);
    assert.ok(container.innerHTML.includes('id="gmail-auth-fallback-link"'));
    assert.ok(container.innerHTML.includes('id="btn-gmail-copy-url"'));
    assert.equal(store.getGmailAuthStatus().auth_state, "auth_in_progress");

    // 4. Dropdown menu shows Gmail status, re-auth, and sign-out actions
    await container.listeners.get("mailbox-menu-toggle:click")({ stopPropagation() {} });
    assert.ok(container.innerHTML.includes('id="gmail-auth-status-row"'));
    assert.ok(container.innerHTML.includes('id="btn-gmail-auth-menu"'));
    assert.ok(container.innerHTML.includes('id="btn-gmail-logout-menu"'));

    // 5. Transitioning away from auth_in_progress clears stale gmailAuthUrl and fallback link
    store.setGmailAuthStatus({ enabled: true, auth_state: "needs_reauth", last_error: "Token expired" });
    assert.ok(!container.innerHTML.includes('id="gmail-auth-fallback-link"'), "stale fallback link must be cleared on needs_reauth");
    store.setGmailAuthStatus({ enabled: true, auth_state: "unauthenticated" });
    assert.ok(!container.innerHTML.includes('id="gmail-auth-fallback-link"'), "stale fallback link must be cleared on unauthenticated");
  } finally {
    globalThis.fetch = origFetch;
    globalThis.window.open = origOpen;
  }
});

test("NotificationChannel handles full and partial auth.gmail_updated SSE events", async () => {
  let mockEs = null;
  const origEventSource = globalThis.EventSource;
  const origFetch = globalThis.fetch;
  let folderFetchCount = 0;
  let statusFetchCount = 0;

  globalThis.EventSource = function (url) {
    mockEs = new MockEventSource(url);
    return mockEs;
  };
  globalThis.fetch = async (url) => {
    const u = String(url);
    if (u.includes("/api/auth/gmail/status")) {
      statusFetchCount++;
      return {
        ok: true,
        json: async () => ({
          enabled: true,
          auth_state: "needs_reauth",
          authenticated_email: "dev@kernel.org",
          sync_labels: ["Gmail-INBOX=INBOX"],
          last_error: "Token expired",
        }),
      };
    }
    if (u.includes("/api/folders")) {
      folderFetchCount++;
      return {
        ok: true,
        json: async () => [{ id: 1, name: "Gmail-INBOX", sync_provider: "gmail", unread_count: 1 }],
      };
    }
    return { ok: true, json: async () => ({}) };
  };

  try {
    createdToasts.length = 0;
    const container = createFolderContainer();
    renderFolderPane(container);
    store.setConfig({ gmail: { enabled: true, auth_state: "auth_in_progress" } });

    const channel = new NotificationChannel(store);
    channel.connect();

    // 1. Full auth.gmail_updated -> authenticated
    mockEs.emit("auth.gmail_updated", {
      enabled: true,
      auth_state: "authenticated",
      authenticated_email: "dev@kernel.org",
      sync_labels: ["Gmail-INBOX=INBOX"],
      last_error: "",
    });
    assert.equal(store.getGmailAuthStatus().auth_state, "authenticated");
    assert.ok(!container.innerHTML.includes('id="gmail-auth-banner"'));
    assert.ok(createdToasts.some((t) => t.className.includes("success")));

    // Wait for debouncedSyncFolders
    await new Promise((r) => setTimeout(r, 350));
    assert.ok(folderFetchCount >= 1, "expected debouncedSyncFolders on authenticated transition");

    // 2. Partial auth.gmail_updated from poller (needs_reauth=true) triggers banner + status refresh
    mockEs.emit("auth.gmail_updated", {
      provider: "gmail",
      needs_reauth: true,
      authenticated: false,
    });
    assert.equal(store.getGmailAuthStatus().auth_state, "needs_reauth");
    assert.ok(container.innerHTML.includes('id="gmail-auth-banner"'));
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(statusFetchCount, 1);
  } finally {
    globalThis.EventSource = origEventSource;
    globalThis.fetch = origFetch;
  }
});
