import test from "node:test";
import assert from "node:assert/strict";
import { EditorHistory } from "../frontend/src/editorHistory.js";
import {
  wrapCommentText,
  wrapReplyBodyComments,
  autoWrapEditorLine,
  insertOrReplaceSignature,
  isLineInPatchDiffRegion,
  normalizeInReplyTo,
  syncReferencesWithInReplyTo,
} from "../frontend/src/components/InternalEditor.js";
import { renderEditorToolbarHtml, attachPlainTextEditor } from "../frontend/src/editorCore.js";
import { store } from "../frontend/src/store.js";

test("EditorHistory: initial state has no undo or redo", () => {
  const h = new EditorHistory("hello", 0, 0);
  assert.equal(h.canUndo(), false);
  assert.equal(h.canRedo(), false);
  assert.deepEqual(h.getCurrent(), { value: "hello", selectionStart: 0, selectionEnd: 0 });
  assert.equal(h.undo(), null);
  assert.equal(h.redo(), null);
});

test("EditorHistory: groups continuous typing within timeout", () => {
  const h = new EditorHistory("", 0, 0, { groupTimeout: 500 });

  // Type 'a'
  h.record("a", 1, 1, "input");
  assert.equal(h.canUndo(), true);
  assert.equal(h.canRedo(), false);
  assert.equal(h.stack.length, 2);

  // Type 'b' immediately (< 500ms)
  h.record("ab", 2, 2, "input");
  assert.equal(h.stack.length, 2); // collapsed into group
  assert.equal(h.getCurrent().value, "ab");

  // Type 'c' immediately
  h.record("abc", 3, 3, "input");
  assert.equal(h.stack.length, 2);
  assert.equal(h.getCurrent().value, "abc");

  // Undo should restore initial empty string
  const undone = h.undo();
  assert.deepEqual(undone, { value: "", selectionStart: 0, selectionEnd: 0 });
  assert.equal(h.canUndo(), false);
  assert.equal(h.canRedo(), true);

  // Redo should restore full typing group 'abc'
  const redone = h.redo();
  assert.deepEqual(redone, { value: "abc", selectionStart: 3, selectionEnd: 3 });
  assert.equal(h.canUndo(), true);
  assert.equal(h.canRedo(), false);
});

test("EditorHistory: breaks group after timeout", async () => {
  const h = new EditorHistory("", 0, 0, { groupTimeout: 50 });

  h.record("hello", 5, 5, "input");
  assert.equal(h.stack.length, 2);

  // Wait past groupTimeout
  await new Promise((r) => setTimeout(r, 70));

  h.record("hello world", 11, 11, "input");
  assert.equal(h.stack.length, 3);

  // First undo -> "hello"
  assert.equal(h.undo().value, "hello");
  // Second undo -> ""
  assert.equal(h.undo().value, "");
  assert.equal(h.canUndo(), false);

  // Redo 1 -> "hello"
  assert.equal(h.redo().value, "hello");
  // Redo 2 -> "hello world"
  assert.equal(h.redo().value, "hello world");
  assert.equal(h.canRedo(), false);
});

test("EditorHistory: forceNew creates distinct undo steps (e.g. Tab, tag)", () => {
  const h = new EditorHistory("line1\n", 6, 6);

  // Rapid typing
  h.record("line1\nfoo", 9, 9, "input");

  // Tab pressed (forceNew = true)
  h.record("line1\nfoo\t", 10, 10, "tab", true);
  assert.equal(h.stack.length, 3);

  // Undo tab
  const step1 = h.undo();
  assert.equal(step1.value, "line1\nfoo");

  // Undo typing
  const step2 = h.undo();
  assert.equal(step2.value, "line1\n");
});

test("EditorHistory: breaks group when switching between typing and deletion", () => {
  const h = new EditorHistory("", 0, 0);

  h.record("test", 4, 4, "input");
  // Immediately backspace to "tes"
  h.record("tes", 3, 3, "delete");
  assert.equal(h.stack.length, 3); // input and delete in separate steps

  assert.equal(h.undo().value, "test");
  assert.equal(h.undo().value, "");
});

test("EditorHistory: overwrites future redo branch on new input after undo", () => {
  const h = new EditorHistory("start", 5, 5, { groupTimeout: 50 });

  h.record("start A", 7, 7, "input", true);
  h.record("start B", 7, 7, "input", true);
  assert.equal(h.stack.length, 3);

  // Undo to start A
  h.undo();
  assert.equal(h.getCurrent().value, "start A");
  assert.equal(h.canRedo(), true);

  // Type new branch 'start C'
  h.record("start C", 7, 7, "input", true);
  assert.equal(h.stack.length, 3);
  assert.equal(h.getCurrent().value, "start C");
  assert.equal(h.canRedo(), false); // Redo branch 'start B' cleared!

  assert.equal(h.undo().value, "start A");
  assert.equal(h.undo().value, "start");
});

test("EditorHistory: caps at maxSize", () => {
  const h = new EditorHistory("0", 0, 0, { maxSize: 3 });

  h.record("1", 1, 1, "input", true);
  h.record("2", 1, 1, "input", true);
  h.record("3", 1, 1, "input", true);
  h.record("4", 1, 1, "input", true);

  assert.equal(h.stack.length, 3);
  assert.equal(h.getCurrent().value, "4");
  assert.equal(h.undo().value, "3");
  assert.equal(h.undo().value, "2");
  assert.equal(h.canUndo(), false); // '0' and '1' dropped
});

test("wrapCommentText: wraps long prose and spaceless dummy lines around 75 columns", () => {
  const longProse =
    "This is a dummy long comment on the diff line that exceeds seventy-five columns and should be wrapped automatically when composing the reply mail.";
  const wrapped = wrapCommentText(longProse, 75);
  const lines = wrapped.split("\n");
  assert.ok(lines.length >= 2);
  for (const l of lines) {
    assert.ok(l.length <= 75, `Line exceeded 75 cols: ${l}`);
  }

  const spaceless = "a".repeat(160);
  const wrappedSpaceless = wrapCommentText(spaceless, 75).split("\n");
  assert.equal(wrappedSpaceless.length, 3);
  assert.equal(wrappedSpaceless[0].length, 75);
  assert.equal(wrappedSpaceless[1].length, 75);
  assert.equal(wrappedSpaceless[2].length, 10);
});

test("wrapReplyBodyComments: wraps unquoted comment lines while preserving quotes and signature", () => {
  const longQuote = "> +	if (unlikely(kprobe_running() && !arch_kprobe_allow_reentry(p, regs))) return 0;";
  const longComment =
    "This is a dummy long comment on the diff that should wrap at 75 columns while keeping the quoted diff line above untouched.";
  const body = `On Thu, 05 Nov 2026, Kernel Developer <dev@kernel.org> wrote:\n${longQuote}\n\n${longComment}\n\n-- \nKernel Developer`;
  const wrapped = wrapReplyBodyComments(body, 75);

  assert.ok(wrapped.includes(longQuote), "Quoted line must remain untouched");
  assert.ok(wrapped.includes("-- \nKernel Developer"), "Signature must remain untouched");
  for (const line of wrapped.split("\n")) {
    if (line.startsWith(">") || line.startsWith("On ")) continue;
    assert.ok(line.length <= 75, `Unquoted line exceeded 75 cols: ${line}`);
  }
});

test("autoWrapEditorLine: wraps unquoted line when typing past column 75", () => {
  const prefix72 = "This is a comment line that reaches right up to seventy-two columns here";
  assert.equal(prefix72.length, 72);
  const typed = `${prefix72} and`; // 76 chars
  const res = autoWrapEditorLine(typed, typed.length, 75);
  assert.ok(res !== null);
  assert.equal(res.value, `${prefix72}\nand`);
  assert.equal(res.cursor, typed.length);

  // Quoted lines should never be auto-wrapped
  const quotedLong = `> ${typed}`;
  assert.equal(autoWrapEditorLine(quotedLong, quotedLong.length, 75), null);
});

test("autoWrapEditorLine: does not wrap long kernel/mail trailer tag lines", () => {
  const noWrapTagLines = [
    'Fixes: 1234567890ab ("tracing: Fix a very long commit subject that exceeds seventy-five columns")',
    "Link: https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "Closes: https://bugzilla.kernel.org/show_bug.cgi?id=12345678901234567890123456789",
    "Signed-off-by: Very Long Kernel Developer Name <very.long.developer.address@example.kernel.org>",
    "Reviewed-by: Another Kernel Developer Name <another.developer.address@example.kernel.org>",
    "Acked-by: Subsystem Maintainer Name <subsystem.maintainer.address@example.kernel.org>",
    "Co-developed-by: Collaborating Developer <collaborating.developer@example.kernel.org>",
    "Cc: stable@vger.kernel.org # v6.1+: 1234567890ab: tracing: prerequisite patch subject",
    "Message-ID: <20261104135327.23dbae14572e88b3.very.long.message.id@example.kernel.org>",
    "BugLink: https://bugs.example.org/projects/kernel/issues/very-long-issue-identifier-123456",
    "base-commit: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
    '  fixes: 1234567890ab ("indented lowercase fixes tag exceeding seventy-five columns")',
  ];

  for (const line of noWrapTagLines) {
    assert.ok(line.length > 75, `Test line should exceed 75 cols: ${line}`);
    assert.equal(
      autoWrapEditorLine(line, line.length, 75),
      null,
      `Trailer tag line must not auto-wrap: ${line}`
    );
  }

  // Regular prose starting with a non-trailer colon label must still wrap
  const noteProse =
    "Note: This is a regular prose explanation that exceeds seventy-five columns and should wrap.";
  const wrappedNote = autoWrapEditorLine(noteProse, noteProse.length, 75);
  assert.ok(wrappedNote !== null, "Normal prose starting with 'Note:' should still wrap");
  assert.ok(wrappedNote.value.includes("\n"));
});

test("autoWrapEditorLine: does not wrap URLs or reference URL lines", () => {
  const noWrapUrlLines = [
    "https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "<https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u>",
    "(https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u)",
    "git://git.kernel.org/pub/scm/linux/kernel/git/torvalds/linux.git/tree/kernel/trace/ftrace.c",
    "ftp://ftp.kernel.org/pub/linux/kernel/v6.x/testing/linux-6.12-rc1-very-long-archive-name.tar.xz",
    "<mailto:very.long.developer.address.exceeding.seventy.five.columns@example.kernel.org>",
    "[1] https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "[1]: https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "- https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "1. https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "Please check https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
    "See (https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u)",
    "詳細はこちら：https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u",
  ];

  for (const line of noWrapUrlLines) {
    assert.ok(line.length > 75, `Test line should exceed 75 cols: ${line}`);
    assert.equal(
      autoWrapEditorLine(line, line.length, 75),
      null,
      `URL line must not auto-wrap: ${line}`
    );
  }

  // Typing prose after a long URL should wrap after the URL without breaking it
  const url = "https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u";
  const proseAfterInlineUrl = `Please check ${url} for`;
  const wrappedAfterInline = autoWrapEditorLine(
    proseAfterInlineUrl,
    proseAfterInlineUrl.length,
    75
  );
  assert.ok(wrappedAfterInline !== null);
  assert.equal(wrappedAfterInline.value, `Please check ${url}\nfor`);
  assert.equal(wrappedAfterInline.cursor, proseAfterInlineUrl.length);

  const proseAfterStandaloneUrl = `${url} details`;
  const wrappedAfterStandalone = autoWrapEditorLine(
    proseAfterStandaloneUrl,
    proseAfterStandaloneUrl.length,
    75
  );
  assert.ok(wrappedAfterStandalone !== null);
  assert.equal(wrappedAfterStandalone.value, `${url}\ndetails`);
  assert.equal(wrappedAfterStandalone.cursor, proseAfterStandaloneUrl.length);
});

test("wrapCommentText & wrapReplyBodyComments: preserve tag lines and URLs", () => {
  const fixesLine =
    'Fixes: 1234567890ab ("tracing: Fix a very long commit subject that exceeds seventy-five columns")';
  const linkLine =
    "Link: https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u";
  const closesLine =
    "Closes: https://bugzilla.kernel.org/show_bug.cgi?id=12345678901234567890123456789";
  const refUrlLine =
    "[1] https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u";
  const parenUrl =
    "(https://lore.kernel.org/all/20261104135327.23dbae14572e88b3@example.kernel.org/T/#u)";

  const comment = [
    fixesLine,
    linkLine,
    closesLine,
    refUrlLine,
    `Please inspect the previous discussion ${parenUrl} for full context on this issue.`,
  ].join("\n");

  const wrapped = wrapCommentText(comment, 75);
  assert.ok(wrapped.includes(fixesLine), "Fixes: line must stay unwrapped");
  assert.ok(wrapped.includes(linkLine), "Link: line must stay unwrapped");
  assert.ok(wrapped.includes(closesLine), "Closes: line must stay unwrapped");
  assert.ok(wrapped.includes(refUrlLine), "Reference URL line must stay unwrapped");
  assert.ok(wrapped.includes(`\n${parenUrl}\n`), "Parenthesized URL must stay intact");

  const replyBody = `On Thu, 05 Nov 2026, Kernel Developer <dev@kernel.org> wrote:\n> patch line\n\n${fixesLine}\n${linkLine}\n\n-- \nKernel Developer`;
  const wrappedReply = wrapReplyBodyComments(replyBody, 75);
  assert.ok(wrappedReply.includes(fixesLine));
  assert.ok(wrappedReply.includes(linkLine));
});

test("insertOrReplaceSignature: inserts signature when absent", () => {
  const sig = "Kernel Developer\nhttps://example.com";

  // Empty body matches openNewMessage format
  const emptyRes = insertOrReplaceSignature("", sig);
  assert.deepEqual(emptyRes, {
    value: `\n\n-- \n${sig}\n`,
    replaced: false,
    changed: true,
  });

  // Body without trailing newline
  const plainRes = insertOrReplaceSignature("Hello,\n\nLooks good to me.", sig);
  assert.deepEqual(plainRes, {
    value: `Hello,\n\nLooks good to me.\n\n-- \n${sig}\n`,
    replaced: false,
    changed: true,
  });

  // Body with excess trailing newlines is normalized to a single blank line before "-- "
  const trailingRes = insertOrReplaceSignature("Hello,\n\nThanks!\n\n\n", sig);
  assert.deepEqual(trailingRes, {
    value: `Hello,\n\nThanks!\n\n-- \n${sig}\n`,
    replaced: false,
    changed: true,
  });
});

test("insertOrReplaceSignature: replaces existing trailing signature", () => {
  const newSig = "Kernel Developer\nhttps://example.com";

  // Standard "-- " signature replaced
  const replaced = insertOrReplaceSignature(
    "Hello,\n\nThanks!\n\n-- \nOld Signature\nLine 2\n",
    newSig
  );
  assert.deepEqual(replaced, {
    value: `Hello,\n\nThanks!\n\n-- \n${newSig}\n`,
    replaced: true,
    changed: true,
  });

  // Bare "--" separator or truncated signature below "-- "
  const bare = insertOrReplaceSignature("Hello!\n\n--\n", newSig);
  assert.deepEqual(bare, {
    value: `Hello!\n\n-- \n${newSig}\n`,
    replaced: true,
    changed: true,
  });

  // Already identical signature reports changed: false
  const same = insertOrReplaceSignature(`Hello!\n\n-- \n${newSig}\n`, newSig);
  assert.deepEqual(same, {
    value: `Hello!\n\n-- \n${newSig}\n`,
    replaced: true,
    changed: false,
  });

  // Body starting directly with a signature block
  const sigOnly = insertOrReplaceSignature("-- \nOld Sig\n", newSig);
  assert.deepEqual(sigOnly, {
    value: `\n\n-- \n${newSig}\n`,
    replaced: true,
    changed: true,
  });
});

test("insertOrReplaceSignature: preserves quoted signatures, patch separators, and handles empty sig", () => {
  const sig = "Kernel Developer\r\nhttps://example.com\r\n";
  const normalizedSig = "Kernel Developer\nhttps://example.com";

  // Quoted "> -- " must not be treated as the author's signature
  const quoted = "> Some text\n> \n> -- \n> Original Author\n\nMy reply.";
  const quotedRes = insertOrReplaceSignature(quoted, sig);
  assert.deepEqual(quotedRes, {
    value: `${quoted}\n\n-- \n${normalizedSig}\n`,
    replaced: false,
    changed: true,
  });

  // Patch "---" diff separator must not be treated as a signature delimiter
  const patchBody = "Patch summary\n---\n a.c | 1 +\ndiff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c";
  const patchRes = insertOrReplaceSignature(patchBody, sig);
  assert.deepEqual(patchRes, {
    value: `${patchBody}\n\n-- \n${normalizedSig}\n`,
    replaced: false,
    changed: true,
  });

  // Empty/whitespace configured signature is a no-op
  assert.deepEqual(insertOrReplaceSignature("Hello", "   \n"), {
    value: "Hello",
    replaced: false,
    changed: false,
  });
});

test("autoWrapEditorLine: 72-75 column soft/hard window for English and Japanese", () => {
  const prefix72 = "This is a comment line that reaches right up to seventy-two columns here";
  assert.equal(prefix72.length, 72);

  // Next word fits within 75 cols (72 + 1 + 2 = 75) -> must NOT wrap
  const fits75 = `${prefix72} is`;
  assert.equal(fits75.length, 75);
  assert.equal(autoWrapEditorLine(fits75, fits75.length), null);

  // Next word exceeds 75 cols (72 + 1 + 5 = 78) -> wraps before that word, leaving 72 cols
  const exceeds75 = `${prefix72} hello`;
  const wrappedEn = autoWrapEditorLine(exceeds75, exceeds75.length);
  assert.deepEqual(wrappedEn, {
    value: `${prefix72}\nhello`,
    cursor: exceeds75.length,
  });

  // Japanese text with punctuation ("、") landing at column 74 (within 72..75) breaks right after "、"
  const ja36 = "あ".repeat(36); // 72 cols
  const jaWithPunct = `${ja36}、続き`; // 72 + 2 + 4 = 78 cols
  const wrappedJaPunct = autoWrapEditorLine(jaWithPunct, jaWithPunct.length);
  assert.deepEqual(wrappedJaPunct, {
    value: `${ja36}、\n続き`,
    cursor: jaWithPunct.length + 1,
  });

  // Japanese text without punctuation in 72..75 breaks at soft limit 72 cols (36 wide chars)
  const jaNoPunct = "あ".repeat(39); // 78 cols
  const wrappedJaSoft = autoWrapEditorLine(jaNoPunct, jaNoPunct.length);
  assert.deepEqual(wrappedJaSoft, {
    value: `${"あ".repeat(36)}\n${"あ".repeat(3)}`,
    cursor: jaNoPunct.length + 1,
  });

  // Long IME commit (> 150 cols) wraps across multiple lines in one pass
  const jaLongCommit = "あ".repeat(76); // 152 cols -> 36 + 36 + 4 chars
  const wrappedLong = autoWrapEditorLine(jaLongCommit, jaLongCommit.length);
  assert.deepEqual(wrappedLong, {
    value: `${"あ".repeat(36)}\n${"あ".repeat(36)}\n${"あ".repeat(4)}`,
    cursor: jaLongCommit.length + 2,
  });
});

test("autoWrapEditorLine: joins non-sentence-ending overflow with next line and cascades reflow", () => {
  // Editing middle of line 1 overflows "wrapped" into line 2 with a space, keeping cursor in line 1
  const line1 = "This is a very long first line of a paragraph that was already wrapped";
  const editedLine1 = "This is a very long edited first line of a paragraph that was already wrapped"; // 77 cols
  const line2 = "around seventy columns and continues onto the second line.";
  const input = `${editedLine1}\n${line2}`;
  const cursorInMiddle = "This is a very long edited".length;

  const res = autoWrapEditorLine(input, cursorInMiddle);
  assert.deepEqual(res, {
    value:
      "This is a very long edited first line of a paragraph that was already\n" +
      "wrapped around seventy columns and continues onto the second line.",
    cursor: cursorInMiddle,
  });

  // Cascading reflow across 3 lines when line 2 also exceeds 75 cols after joining
  const l1 = "Alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron"; // 80 cols -> head 72, tail "omicron"
  const l2 = "pi rho sigma tau upsilon phi chi psi omega alpha beta gamma delta epsilon"; // 73 cols -> "omicron " + l2 = 81 cols -> cascades "epsilon" to l3
  const l3 = "final line.";
  const cascadeRes = autoWrapEditorLine(`${l1}\n${l2}\n${l3}`, 10);
  assert.ok(cascadeRes !== null);
  const outLines = cascadeRes.value.split("\n");
  assert.equal(outLines.length, 3);
  assert.equal(outLines[0], "Alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi");
  assert.equal(outLines[1], "omicron pi rho sigma tau upsilon phi chi psi omega alpha beta gamma delta");
  assert.equal(outLines[2], "epsilon final line.");
  assert.equal(cascadeRes.cursor, 10);

  // Japanese reflow joins without inserting a space between wide characters
  const jaLine1 = `${"あ".repeat(36)}かきく`; // 78 cols -> head 36 chars, tail "かきく"
  const jaLine2 = "けこさしすせそ。";
  const jaJoinRes = autoWrapEditorLine(`${jaLine1}\n${jaLine2}`, 5);
  assert.deepEqual(jaJoinRes, {
    value: `${"あ".repeat(36)}\nかきくけこさしすせそ。`,
    cursor: 5,
  });
});

test("autoWrapEditorLine: does not join when wrapped tail ends a sentence", () => {
  const prefix72 = "This is a comment line that reaches right up to seventy-two columns here";
  const sentenceEnds = [
    `${prefix72} done.`,
    `${prefix72} done?`,
    `${prefix72} done!`,
    `${prefix72} "done."`,
    `${"あ".repeat(36)}終了。`,
    `${"あ".repeat(36)}「終了。」`,
    `${"あ".repeat(36)}確認？`,
    `${"あ".repeat(36)}完了！`,
  ];

  for (const l1 of sentenceEnds) {
    const l2 = "Next sentence starts on its own line.";
    const res = autoWrapEditorLine(`${l1}\n${l2}`, 5);
    assert.ok(res !== null, `Expected wrap for: ${l1}`);
    const lines = res.value.split("\n");
    assert.equal(lines.length, 3, `Sentence-ending overflow must not join next line: ${res.value}`);
    assert.equal(lines[2], l2);
  }
});

test("autoWrapEditorLine: does not join into blank or structural next lines", () => {
  const overlong =
    "This is a comment line that reaches right up to seventy-two columns here overflow";
  const nonJoinableNextLines = [
    "",
    "> quoted line from original email",
    "- bullet list item",
    "* another bullet item",
    "1. numbered list item",
    "-- ",
    "---",
    "diff --git a/foo.c b/foo.c",
    "```c",
    "\tindented_code();",
    "Signed-off-by: Kernel Developer <dev@kernel.org>",
    "https://lore.kernel.org/all/example@kernel.org/",
    "  indented differently",
  ];

  for (const nextLine of nonJoinableNextLines) {
    const res = autoWrapEditorLine(`${overlong}\n${nextLine}`, 10);
    assert.ok(res !== null);
    const lines = res.value.split("\n");
    assert.equal(
      lines.length,
      3,
      `Overflow must not join into structural line ${JSON.stringify(nextLine)}: ${res.value}`
    );
    assert.equal(lines[1], "overflow");
    assert.equal(lines[2], nextLine);
  }
});

test("autoWrapEditorLine: preserves patch diff and diffstat regions while wrapping commit prose", () => {
  const commitProse =
    "This commit message explains a tracing probe fix that exceeds seventy-five columns here";
  const diffstatLine =
    " kernel/trace/trace_kprobe_very_long_filename_exceeding_seventy_five_columns.c | 12 ++++++------";
  const diffCodeLine =
    "+\tvery_long_kernel_function_call_inside_unified_diff_hunk(first_arg, second_arg, third_arg);";
  const patchText = [
    commitProse,
    "",
    "Signed-off-by: Kernel Developer <dev@kernel.org>",
    "---",
    diffstatLine,
    " 1 file changed, 6 insertions(+), 6 deletions(-)",
    "",
    "diff --git a/kernel/trace/ftrace.c b/kernel/trace/ftrace.c",
    "--- a/kernel/trace/ftrace.c",
    "+++ b/kernel/trace/ftrace.c",
    "@@ -10,6 +10,6 @@",
    diffCodeLine,
  ].join("\n");

  // Commit prose above "---" wraps cleanly
  const wrappedProse = autoWrapEditorLine(patchText, commitProse.length);
  assert.ok(wrappedProse !== null, "Commit prose above diff must still auto-wrap");
  assert.ok(wrappedProse.value.includes(diffCodeLine), "Diff hunk must stay untouched");

  // Diffstat line must NOT wrap
  const diffstatStart = patchText.indexOf(diffstatLine);
  assert.equal(isLineInPatchDiffRegion(patchText, diffstatStart), true);
  assert.equal(autoWrapEditorLine(patchText, diffstatStart + diffstatLine.length), null);

  // Unified diff code line below "diff --git " must NOT wrap
  const diffCodeStart = patchText.indexOf(diffCodeLine);
  assert.equal(isLineInPatchDiffRegion(patchText, diffCodeStart), true);
  assert.equal(autoWrapEditorLine(patchText, diffCodeStart + diffCodeLine.length), null);
});

test("normalizeInReplyTo & syncReferencesWithInReplyTo: handle inspection, edit, addition, and clear", () => {
  assert.equal(normalizeInReplyTo("  abc@kernel.org  "), "<abc@kernel.org>");
  assert.equal(normalizeInReplyTo("<abc@kernel.org>"), "<abc@kernel.org>");
  assert.equal(normalizeInReplyTo("   "), "");

  // Unchanged In-Reply-To preserves original References
  assert.equal(
    syncReferencesWithInReplyTo("<root@kernel.org> <parent@kernel.org>", "<parent@kernel.org>", "<parent@kernel.org>"),
    "<root@kernel.org> <parent@kernel.org>"
  );

  // Clearing In-Reply-To clears References
  assert.equal(
    syncReferencesWithInReplyTo("<root@kernel.org> <parent@kernel.org>", "<parent@kernel.org>", ""),
    ""
  );

  // Adding In-Reply-To on a new email initializes References
  assert.equal(
    syncReferencesWithInReplyTo("", "", "new-parent@kernel.org"),
    "<new-parent@kernel.org>"
  );

  // Editing In-Reply-To appends new target without duplicating existing tokens
  assert.equal(
    syncReferencesWithInReplyTo("<root@kernel.org>", "<old@kernel.org>", "new@kernel.org"),
    "<root@kernel.org> <new@kernel.org>"
  );
  assert.equal(
    syncReferencesWithInReplyTo("<root@kernel.org> <new@kernel.org>", "<old@kernel.org>", "<new@kernel.org>"),
    "<root@kernel.org> <new@kernel.org>"
  );
});

test("editorCore: Signed-off-by toolbar button and Alt+S shortcut work across editors", () => {
  const fullToolbar = renderEditorToolbarHtml({ showTags: true, showSignedOffBy: true });
  assert.equal(fullToolbar.includes('id="btn-insert-acked"'), true);
  assert.equal(fullToolbar.includes('id="btn-insert-reviewed"'), true);
  assert.equal(fullToolbar.includes('id="btn-insert-signed-off-by"'), true);
  assert.equal(fullToolbar.includes("(Alt+S)"), true);

  const seriesToolbar = renderEditorToolbarHtml({
    ids: { signedOffBy: "btn-series-insert-signed-off-by" },
    showTags: false,
    showSignedOffBy: true,
  });
  assert.equal(seriesToolbar.includes('id="btn-insert-acked"'), false);
  assert.equal(seriesToolbar.includes('id="btn-insert-reviewed"'), false);
  assert.equal(seriesToolbar.includes('id="btn-series-insert-signed-off-by"'), true);

  const rootListeners = new Map();
  const textarea = {
    value: "Patch summary.",
    selectionStart: 14,
    selectionEnd: 14,
    focus() {},
    setSelectionRange(s, e) {
      this.selectionStart = s;
      this.selectionEnd = e;
    },
    addEventListener() {},
  };
  const rootEl = {
    addEventListener(type, fn) {
      rootListeners.set(type, fn);
    },
  };

  store.setConfig({ from_name: "Kernel Developer", from_email: "dev@example.com" });
  try {
    attachPlainTextEditor({
      textarea,
      rootEl,
      enableTags: false,
      enableSignedOffBy: true,
    });

    const keydown = rootListeners.get("keydown");
    assert.equal(typeof keydown, "function");

    // Alt+A must be ignored when enableTags is false
    let prevented = false;
    keydown({
      altKey: true,
      ctrlKey: false,
      metaKey: false,
      shiftKey: false,
      repeat: false,
      key: "a",
      target: textarea,
      preventDefault() { prevented = true; },
      stopPropagation() {},
    });
    assert.equal(prevented, false);
    assert.equal(textarea.value, "Patch summary.");

    // Alt+S must insert Signed-off-by: when enableSignedOffBy is true
    keydown({
      altKey: true,
      ctrlKey: false,
      metaKey: false,
      shiftKey: false,
      repeat: false,
      key: "s",
      target: textarea,
      preventDefault() { prevented = true; },
      stopPropagation() {},
    });
    assert.equal(prevented, true);
    assert.equal(
      textarea.value,
      "Patch summary.\nSigned-off-by: Kernel Developer <dev@example.com>\n"
    );
  } finally {
    store.setConfig(null);
  }
});

