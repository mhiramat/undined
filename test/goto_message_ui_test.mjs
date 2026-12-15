import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

import { store } from "../frontend/src/store.js";
import { EVENT_MESSAGE_FOCUSED, VIRTUAL_FOLDER_ID_REPLIES_TO_ME } from "../frontend/src/constants.js";
import {
  resolveAndFocusMessage,
  jumpToLocatedMatch,
  findMatchInCurrentFolder,
} from "../frontend/src/components/GoToMessageDialog.js";

function resetStoreForFolder(folderId, messages) {
  store.clearFilter();
  store.state.collapsedThreadIds = new Set();
  store.state.selectedFolderId = folderId;
  store.state.pendingTargetMessageId = null;
  store.state.pendingFocusMessageId = null;
  store.setFolders([
    { id: 1, name: "INBOX" },
    { id: 2, name: "Sent" },
    { id: 3, name: "linux-trace" },
  ]);
  store.setMessages(messages);
}

test("resolveAndFocusMessage focuses message in current folder and preserves non-hiding filter", async () => {
  const msgs = [
    {
      id: 101,
      folder_id: 1,
      folder_name: "INBOX",
      message_id: "root-1@kernel.org",
      subject: "[PATCH] ftrace: root",
      from_addr: "alice@kernel.org",
      to_addr: "dev@kernel.org",
      epoch_timestamp: 1790000100,
      is_patch: true,
    },
    {
      id: 102,
      folder_id: 1,
      folder_name: "INBOX",
      message_id: "other-2@kernel.org",
      subject: "Re: kprobes",
      from_addr: "bob@example.com",
      to_addr: "dev@kernel.org",
      epoch_timestamp: 1790000200,
      is_patch: false,
    },
  ];
  resetStoreForFolder(1, msgs);
  store.setFilter("is:patch");

  const focusedEvents = [];
  const toasts = [];
  const unsub = store.subscribe((ev, payload) => {
    if (ev === EVENT_MESSAGE_FOCUSED) focusedEvents.push(payload);
  });

  try {
    const res = await resolveAndFocusMessage("#101", {
      locateFn: async () => ({ kind: "id", normalized_query: "101", matches: [msgs[0]] }),
      storeInstance: store,
      onToast: (m) => toasts.push(m),
    });

    assert.equal(res.status, "focused");
    assert.equal(res.clearedFilter, false);
    assert.equal(store.getState().filterQuery, "is:patch");
    assert.equal(store.getState().selectedMessageId, 101);
    assert.equal(focusedEvents.length, 1);
    assert.equal(focusedEvents[0].id, 101);
    assert.equal(toasts.length, 1);
  } finally {
    unsub();
  }
});

test("resolveAndFocusMessage auto-clears active filter and uncollapses thread when target is hidden", async () => {
  const root = {
    id: 201,
    folder_id: 1,
    folder_name: "INBOX",
    message_id: "thread-root@kernel.org",
    subject: "[PATCH] thread root",
    from_addr: "alice@kernel.org",
    epoch_timestamp: 1790000100,
    is_patch: true,
  };
  const child = {
    id: 202,
    folder_id: 1,
    folder_name: "INBOX",
    message_id: "thread-child@kernel.org",
    in_reply_to: "thread-root@kernel.org",
    subject: "Re: [PATCH] thread root",
    from_addr: "bob@example.com",
    epoch_timestamp: 1790000200,
    is_patch: false,
  };
  resetStoreForFolder(1, [root, child]);
  store.toggleThreadCollapse(201);
  store.setFilter("is:patch"); // hides child (is_patch=false)

  assert.equal(store.getState().messages.some((m) => m.id === 202), false);

  const toasts = [];
  const res = await resolveAndFocusMessage("<thread-child@kernel.org>", {
    locateFn: async () => ({ kind: "message_id", normalized_query: "thread-child@kernel.org", matches: [child] }),
    storeInstance: store,
    onToast: (m) => toasts.push(m),
  });

  assert.equal(res.status, "focused");
  assert.equal(res.clearedFilter, true);
  assert.equal(store.getState().filterQuery, "");
  assert.equal(store.getState().selectedMessageId, 202);
  assert.equal(store.getState().messages.some((m) => m.id === 202), true);
  assert.match(toasts[0], /Cleared active filter/);
});

test("resolveAndFocusMessage stays in Replies to Me virtual folder when match is already present", async () => {
  const virtualMsg = {
    id: 305,
    folder_id: 1,
    folder_name: "INBOX",
    message_id: "reply-305@kernel.org",
    subject: "Re: my patch",
    from_addr: "reviewer@example.com",
    epoch_timestamp: 1790000300,
  };
  resetStoreForFolder(VIRTUAL_FOLDER_ID_REPLIES_TO_ME, [virtualMsg]);

  assert.equal(findMatchInCurrentFolder([virtualMsg], store.getState().rawMessages)?.id, 305);

  const res = await resolveAndFocusMessage("reply-305@kernel.org", {
    locateFn: async () => ({ kind: "message_id", normalized_query: "reply-305@kernel.org", matches: [virtualMsg] }),
    storeInstance: store,
    onToast: () => {},
  });

  assert.equal(res.status, "focused");
  assert.equal(store.getState().selectedFolderId, VIRTUAL_FOLDER_ID_REPLIES_TO_ME);
  assert.equal(store.getState().selectedMessageId, 305);
});

test("resolveAndFocusMessage auto-switches folder on single remote match and emits EVENT_MESSAGE_FOCUSED on load", async () => {
  const inboxMsg = {
    id: 401,
    folder_id: 1,
    folder_name: "INBOX",
    message_id: "inbox-401@kernel.org",
    subject: "Inbox mail",
    from_addr: "alice@kernel.org",
    epoch_timestamp: 1790000100,
  };
  const sentMsg = {
    id: 402,
    folder_id: 2,
    folder_name: "Sent",
    message_id: "sent-402@kernel.org",
    subject: "Sent mail",
    from_addr: "dev@kernel.org",
    epoch_timestamp: 1790000200,
    is_patch: false,
  };
  resetStoreForFolder(1, [inboxMsg]);
  store.setFilter("is:patch"); // hides sentMsg

  const focusedEvents = [];
  const unsub = store.subscribe((ev, payload) => {
    if (ev === EVENT_MESSAGE_FOCUSED) focusedEvents.push(payload);
  });

  try {
    const res = await resolveAndFocusMessage("#402", {
      locateFn: async () => ({ kind: "id", normalized_query: "402", matches: [sentMsg] }),
      storeInstance: store,
      onToast: () => {},
    });

    assert.equal(res.status, "switched_folder");
    assert.equal(res.clearedFilter, true);
    assert.equal(store.getState().selectedFolderId, 2);
    assert.equal(store.getState().filterQuery, "");

    // Simulate folder fetch completing after EVENT_FOLDER_SELECTED
    store.setMessages([sentMsg]);
    assert.equal(store.getState().selectedMessageId, 402);
    assert.equal(focusedEvents.length, 1);
    assert.equal(focusedEvents[0].id, 402);
  } finally {
    unsub();
  }
});

test("resolveAndFocusMessage returns choose_folder for multi-folder Message-ID copies and jumpToLocatedMatch switches", async () => {
  const inboxMsg = {
    id: 501,
    folder_id: 1,
    folder_name: "INBOX",
    message_id: "inbox-501@kernel.org",
    subject: "Current inbox mail",
    from_addr: "alice@kernel.org",
    epoch_timestamp: 1790000100,
  };
  const copies = [
    {
      id: 502,
      folder_id: 3,
      folder_name: "linux-trace",
      message_id: "shared-502@kernel.org",
      subject: "[PATCH] shared across folders",
      from_addr: "dev@kernel.org",
      epoch_timestamp: 1790000200,
    },
    {
      id: 503,
      folder_id: 2,
      folder_name: "Sent",
      message_id: "shared-502@kernel.org",
      subject: "[PATCH] shared across folders",
      from_addr: "dev@kernel.org",
      epoch_timestamp: 1790000200,
    },
  ];
  resetStoreForFolder(1, [inboxMsg]);

  const res = await resolveAndFocusMessage("https://lore.kernel.org/r/shared-502@kernel.org", {
    locateFn: async () => ({ kind: "message_id", normalized_query: "shared-502@kernel.org", matches: copies }),
    storeInstance: store,
    onToast: () => {},
  });

  assert.equal(res.status, "choose_folder");
  assert.equal(res.matches.length, 2);
  assert.equal(store.getState().selectedFolderId, 1);

  const jumpRes = jumpToLocatedMatch(copies[1], { storeInstance: store, onToast: () => {} });
  assert.equal(jumpRes.status, "switching_folder");
  assert.equal(store.getState().selectedFolderId, 2);
});

test("main.js and SummaryPane.js wire g/Ctrl+G shortcuts, menu entry, and EVENT_MESSAGE_FOCUSED", () => {
  const mainSrc = fs.readFileSync(path.resolve("frontend/src/main.js"), "utf-8");
  const summarySrc = fs.readFileSync(path.resolve("frontend/src/components/SummaryPane.js"), "utf-8");
  assert.equal(mainSrc.includes("openGoToMessageDialog"), true);
  assert.equal(summarySrc.includes('id="menu-open-goto"'), true);
  assert.equal(summarySrc.includes("EVENT_MESSAGE_FOCUSED"), true);
  assert.equal(summarySrc.includes("summary-row-focus-pulse"), true);
});
