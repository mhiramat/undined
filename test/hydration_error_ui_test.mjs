import test from "node:test";
import assert from "node:assert/strict";

// Minimal browser globals for frontend ES modules in Node test environment
const toastItems = [];
const mockToastContainer = {
  appendChild(el) {
    toastItems.push(el);
  },
};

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

// Mock EventSource to test mail.sync_error SSE handling
class MockEventSource {
  constructor(url) {
    this.url = url;
    this.readyState = 1;
    this._listeners = new Map();
    MockEventSource.lastInstance = this;
  }
  addEventListener(type, fn) {
    if (!this._listeners.has(type)) this._listeners.set(type, []);
    this._listeners.get(type).push(fn);
  }
  emit(type, payload) {
    const fns = this._listeners.get(type) || [];
    for (const fn of fns) {
      fn({ data: JSON.stringify(payload) });
    }
  }
  close() {
    this.readyState = 2;
  }
}
MockEventSource.CLOSED = 2;
globalThis.EventSource = MockEventSource;

let fetchHandler = async () => ({
  ok: true,
  async json() {
    return {};
  },
});
globalThis.fetch = async (url, opts) => fetchHandler(url, opts);

import { store } from "../frontend/src/store.js";
import {
  fetchMessageDetail,
  getCachedMessageDetail,
  clearMessageDetailCache,
} from "../frontend/src/api.js";
import { renderViewerPane } from "../frontend/src/components/ViewerPane.js";
import { NotificationChannel } from "../frontend/src/events.js";

function createInteractiveViewerContainer() {
  let _innerHTML = "";
  let _bodyEl = null;
  let _retryBtn = null;

  function createBodyEl() {
    let bodyHtml = "";
    return {
      clientWidth: 1000,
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

  function createButtonEl() {
    const listeners = new Map();
    return {
      disabled: false,
      textContent: "🔄 Retry",
      addEventListener(type, fn) {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      async click() {
        for (const fn of listeners.get("click") || []) {
          await fn({ preventDefault() {}, stopPropagation() {} });
        }
      },
    };
  }

  return {
    get innerHTML() {
      return _innerHTML;
    },
    set innerHTML(val) {
      _innerHTML = String(val);
      _bodyEl = _innerHTML.includes('id="viewer-diff-body"') ? createBodyEl() : null;
      _retryBtn = _innerHTML.includes('id="btn-retry-hydrate"') ? createButtonEl() : null;
    },
    querySelectorAll() {
      return [];
    },
    querySelector(sel) {
      if (sel === "#viewer-diff-body") return _bodyEl;
      if (sel === "#btn-retry-hydrate") return _retryBtn;
      return null;
    },
  };
}

test("fetchMessageDetail does not cache responses containing hydration_error", async () => {
  clearMessageDetailCache();
  fetchHandler = async () => ({
    ok: true,
    async json() {
      return {
        message: {
          id: 501,
          message_id: "hydration-cache-test@kernel.org",
          subject: "Uncached on error",
          body_plain: "",
        },
        hydration_error: "IMAP login failed for user dev@example.com: Invalid credentials (Failure)",
      };
    },
  });

  const detail = await fetchMessageDetail(501);
  assert.match(detail.hydration_error, /Invalid credentials/);
  assert.equal(getCachedMessageDetail(501), null);
});

test("ViewerPane shows hydration error banner, toast, skips auto-read, and retries cleanly", async () => {
  clearMessageDetailCache();
  toastItems.length = 0;

  let readCalled = false;
  let shouldFail = true;
  fetchHandler = async (url) => {
    const urlStr = String(url);
    if (urlStr.includes("/api/messages/601/read")) {
      readCalled = true;
      return { ok: true, async json() { return { status: "ok" }; } };
    }
    if (urlStr.includes("/api/messages/601")) {
      if (shouldFail) {
        return {
          ok: true,
          async json() {
            return {
              message: {
                id: 601,
                folder_id: 9,
                message_id: "hydration-ui-test@kernel.org",
                subject: "[PATCH] ftrace: test hydration error",
                from_name: "Kernel Developer",
                from_addr: "dev@kernel.org",
                to_addr: "linux-kernel@vger.kernel.org",
                date: "Tue, 30 Dec 2026 10:00:00 +0000",
                is_read: 0,
                body_plain: "",
              },
              hydration_error: "IMAP login failed for user dev@example.com: Invalid credentials (Failure)",
            };
          },
        };
      }
      return {
        ok: true,
        async json() {
          return {
            message: {
              id: 601,
              folder_id: 9,
              message_id: "hydration-ui-test@kernel.org",
              subject: "[PATCH] ftrace: test hydration error",
              from_name: "Kernel Developer",
              from_addr: "dev@kernel.org",
              to_addr: "linux-kernel@vger.kernel.org",
              date: "Tue, 30 Dec 2026 10:00:00 +0000",
              is_read: 0,
              body_plain: "Recovered patch body text.",
            },
          };
        },
      };
    }
    return { ok: true, async json() { return {}; } };
  };

  const container = createInteractiveViewerContainer();
  renderViewerPane(container);

  const msg = {
    id: 601,
    folder_id: 9,
    message_id: "hydration-ui-test@kernel.org",
    subject: "[PATCH] ftrace: test hydration error",
    is_read: 0,
  };
  store.setMessages([msg]);
  store.selectMessageIndex(0);

  // Wait for async loadDetail microtasks
  await new Promise((r) => setTimeout(r, 20));

  assert.ok(
    container.innerHTML.includes('id="viewer-hydration-error-banner"'),
    "Expected hydration error banner in ViewerPane"
  );
  assert.ok(
    container.innerHTML.includes("Invalid credentials (Failure)"),
    "Expected error reason in hydration error banner"
  );
  assert.equal(readCalled, false, "Should not auto-mark message as read when hydration fails");
  assert.ok(
    toastItems.some((t) => t.className.includes("error") && t.innerText.includes("Invalid credentials")),
    "Expected error toast notification on hydration failure"
  );

  // Recover and click Retry button
  shouldFail = false;
  toastItems.length = 0;
  const retryBtn = container.querySelector("#btn-retry-hydrate");
  assert.ok(retryBtn, "Expected #btn-retry-hydrate button");
  await retryBtn.click();

  assert.ok(
    !container.innerHTML.includes('id="viewer-hydration-error-banner"'),
    "Expected hydration error banner to disappear after successful retry"
  );
  assert.ok(
    container.querySelector("#viewer-diff-body").innerHTML.includes("Recovered patch body text."),
    "Expected recovered body to render after retry"
  );
  assert.ok(
    toastItems.some((t) => t.className.includes("success")),
    "Expected success toast after retry succeeds"
  );
});

test("NotificationChannel displays error toast on mail.sync_error SSE event", () => {
  toastItems.length = 0;
  const client = new NotificationChannel(store);
  client.connect();

  MockEventSource.lastInstance.emit("mail.sync_error", {
    provider: "imap",
    error: "IMAP login failed for user dev@example.com: Invalid credentials (Failure)",
  });

  assert.ok(
    toastItems.some(
      (t) =>
        t.className.includes("error") &&
        t.innerText.includes("IMAP sync failed") &&
        t.innerText.includes("Invalid credentials")
    ),
    "Expected IMAP sync failed error toast from mail.sync_error SSE event"
  );
});
