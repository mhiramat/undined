import * as assert from "assert";
import { parseFilterQuery, matchMessageFilter } from "../../src/filter";
import { MessageSummary } from "../../src/client/types";

describe("VS Code Extension Message Filter", () => {
  const sampleMessages: MessageSummary[] = [
    {
      id: 1,
      message_id: "m1@kernel.org",
      subject: "[PATCH] ftrace: improve probe",
      from_name: "Alice Maintainer",
      from_addr: "alice@kernel.org",
      to_addr: "Kernel Developer <dev@kernel.org>, linux-trace-kernel@vger.kernel.org",
      cc_addr: "Bob Reviewer <bob@example.com>, stable@vger.kernel.org",
      date: "2026-10-18 10:00:00",
      epoch_timestamp: 1792317600,
      is_patch: true,
      is_read: false,
      is_replied: false,
    },
    {
      id: 2,
      message_id: "m2@kernel.org",
      subject: "Re: [PATCH] kprobes: lockless cleanup",
      from_name: "Kernel Developer",
      from_addr: "dev@kernel.org",
      to_addr: "Charlie <charlie@example.com>",
      cc_addr: "dev-alias@example.com, linux-kernel@vger.kernel.org",
      date: "2026-10-19 10:00:00",
      epoch_timestamp: 1792404000,
      is_patch: false,
      is_read: true,
      is_replied: true,
    },
  ];

  it("should filter by to:, cc:, recipient:, and multi-token AND/OR", () => {
    const fTo = parseFilterQuery("to:linux-trace-kernel");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fTo)).map((m) => m.id),
      [1]
    );

    const fCc = parseFilterQuery("cc:stable@vger.kernel.org");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fCc)).map((m) => m.id),
      [1]
    );

    const fAnd = parseFilterQuery("to:dev@kernel.org to:linux-trace-kernel");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fAnd)).map((m) => m.id),
      [1]
    );

    const fOr = parseFilterQuery("recipient:charlie,stable@vger.kernel.org");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fOr)).map((m) => m.id),
      [1, 2]
    );
  });

  it("should expand me/self against userEmails and match free-text against to/cc", () => {
    const userEmails = ["dev@kernel.org", "dev-alias@example.com"];

    const fToMe = parseFilterQuery("to:me");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fToMe, { userEmails })).map((m) => m.id),
      [1]
    );

    const fRecipSelf = parseFilterQuery("recipient:self");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fRecipSelf, { userEmails })).map((m) => m.id),
      [1, 2]
    );

    const fFreeCc = parseFilterQuery("stable@vger.kernel.org");
    assert.deepStrictEqual(
      sampleMessages.filter((m) => matchMessageFilter(m, fFreeCc)).map((m) => m.id),
      [1]
    );
  });
});
