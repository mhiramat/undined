import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

import {
  parseFilterQuery,
  matchMessageFilter,
  buildFilterQuery,
  parseStructuredAddressInput,
} from "../frontend/src/filter.js";
import { store } from "../frontend/src/store.js";

const SAMPLE_MESSAGES = [
  {
    id: 1,
    message_id: "msg-1@kernel.org",
    subject: "[PATCH] ftrace: improve probe registration",
    from_name: "Alice Maintainer",
    from_addr: "alice@kernel.org",
    to_addr: "Kernel Developer <dev@kernel.org>, linux-trace-kernel@vger.kernel.org",
    cc_addr: "Bob Reviewer <bob@example.com>, stable@vger.kernel.org",
    epoch_timestamp: 1790000000,
    is_patch: true,
    is_read: false,
    tags: [],
  },
  {
    id: 2,
    message_id: "msg-2@kernel.org",
    subject: "Re: [PATCH] kprobes: lockless cleanup",
    from_name: "Kernel Developer",
    from_addr: "dev@kernel.org",
    to_addr: "Charlie <charlie@example.com>",
    cc_addr: "dev-alias@example.com, linux-kernel@vger.kernel.org",
    epoch_timestamp: 1790001000,
    is_patch: false,
    is_read: true,
    tags: [],
  },
  {
    id: 3,
    message_id: "msg-3@kernel.org",
    subject: "Status update",
    from_name: "James Engineer",
    from_addr: "james@example.com",
    to_addr: "team@example.com",
    cc_addr: "manager@example.com",
    epoch_timestamp: 1790002000,
    is_patch: false,
    is_read: true,
    tags: [],
  },
];

test("to:, cc:, and recipient: operators filter messages accurately", () => {
  const fTo = parseFilterQuery("to:linux-trace-kernel");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fTo)).map((m) => m.id),
    [1]
  );

  const fCc = parseFilterQuery("cc:stable@vger.kernel.org");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fCc)).map((m) => m.id),
    [1]
  );

  for (const prefix of ["recipient:", "to_cc:", "to-cc:", "tocc:"]) {
    const fRecip = parseFilterQuery(`${prefix}example.com`);
    assert.deepEqual(
      SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fRecip)).map((m) => m.id),
      [1, 2, 3],
      `${prefix} should match both To and Cc`
    );
  }
});

test("multi-token AND and comma-separated OR semantics for from/to/cc/recipient", () => {
  // Multiple to: tokens -> AND
  const fAnd = parseFilterQuery("to:dev@kernel.org to:linux-trace-kernel");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fAnd)).map((m) => m.id),
    [1]
  );

  const fAndMiss = parseFilterQuery("to:dev@kernel.org to:charlie@example.com");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fAndMiss)).map((m) => m.id),
    []
  );

  // Comma-separated values -> OR
  const fOr = parseFilterQuery("to:charlie,team@example.com");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fOr)).map((m) => m.id),
    [2, 3]
  );

  // Combined AND + OR
  const fCombo = parseFilterQuery("cc:bob,linux-kernel cc:vger.kernel.org");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fCombo)).map((m) => m.id),
    [1, 2]
  );
});

test("me and self shorthand expand to configured userEmails without false substring matches", () => {
  const userEmails = ["dev@kernel.org", "dev-alias@example.com"];

  const fToMe = parseFilterQuery("to:me");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fToMe, { userEmails })).map((m) => m.id),
    [1]
  );

  const fCcSelf = parseFilterQuery("cc:self");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fCcSelf, { userEmails })).map((m) => m.id),
    [2]
  );

  const fRecipientMe = parseFilterQuery("recipient:me");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fRecipientMe, { userEmails })).map((m) => m.id),
    [1, 2]
  );

  const fFromMe = parseFilterQuery("from:me");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fFromMe, { userEmails })).map((m) => m.id),
    [2]
  );

  // Empty userEmails must not match literal "me" inside "James"
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fFromMe, { userEmails: [] })).map((m) => m.id),
    []
  );
});

test("free-text terms match to_addr and cc_addr as well as subject and from", () => {
  const fFreeTo = parseFilterQuery("linux-trace-kernel");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fFreeTo)).map((m) => m.id),
    [1]
  );

  const fFreeCc = parseFilterQuery("manager@example.com");
  assert.deepEqual(
    SAMPLE_MESSAGES.filter((m) => matchMessageFilter(m, fFreeCc)).map((m) => m.id),
    [3]
  );
});

test("parseStructuredAddressInput and buildFilterQuery preserve OR, AND, recipient, and terms", () => {
  assert.deepEqual(parseStructuredAddressInput("alice, bob"), [["alice", "bob"]]);
  assert.deepEqual(parseStructuredAddressInput("alice bob"), [["alice"], ["bob"]]);
  assert.deepEqual(parseStructuredAddressInput('"Kernel Developer"'), [["Kernel Developer"]]);

  const built = buildFilterQuery({
    from: "alice",
    to: "me, list@vger.kernel.org",
    cc: "bob stable",
    recipient: [["dev@kernel.org"]],
    subject: "ftrace probe",
    isPatch: true,
    isRead: "unread",
    terms: ["lockless"],
  });
  assert.equal(
    built,
    'from:alice to:me,list@vger.kernel.org cc:bob cc:stable recipient:dev@kernel.org subject:"ftrace probe" is:patch is:unread lockless'
  );

  const reparsed = parseFilterQuery(built);
  assert.deepEqual(reparsed.toGroups, [["me", "list@vger.kernel.org"]]);
  assert.deepEqual(reparsed.ccGroups, [["bob"], ["stable"]]);
  assert.deepEqual(reparsed.recipientGroups, [["dev@kernel.org"]]);
  assert.equal(reparsed.subject, "ftrace probe");
  assert.deepEqual(reparsed.terms, ["lockless"]);
});

test("store applies user_emails from config when filtering with me/self", () => {
  store.clearFilter();
  store.setConfig({
    from_email: "dev@kernel.org",
    user_emails: ["dev@kernel.org", "dev-alias@example.com"],
  });
  store.setMessages(SAMPLE_MESSAGES);
  store.setFilter("recipient:me");
  assert.deepEqual(
    store.getState().messages.map((m) => m.id).sort((a, b) => a - b),
    [1, 2]
  );
  store.clearFilter();
});

test("FilterDialog exposes To/Cc structured fields and recipient syntax hints", () => {
  const src = fs.readFileSync(path.resolve("frontend/src/components/FilterDialog.js"), "utf-8");
  assert.equal(src.includes('id="field-filter-to"'), true);
  assert.equal(src.includes('id="field-filter-cc"'), true);
  assert.equal(src.includes("recipient:&lt;addr&gt;"), true);
  assert.equal(src.includes("preservedRecipientGroups"), true);
});
