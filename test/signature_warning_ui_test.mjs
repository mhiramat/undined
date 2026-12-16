import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

import {
  attachPlainTextEditor,
  fixSignatureDelimiterLine,
  insertOrReplaceSignature,
  inspectEmailSignature,
} from "../frontend/src/editorCore.js";

const SAMPLE_SIG = "Kernel Developer\nhttps://example.com";

test("inspectEmailSignature accepts valid RFC 3676 signature and ignores quoted/patch lines", () => {
  const valid = inspectEmailSignature(`Hello,\n\nThanks!\n\n-- \n${SAMPLE_SIG}\n`, SAMPLE_SIG);
  assert.equal(valid.valid, true);
  assert.equal(valid.status, "ok");
  assert.equal(valid.warning, "");

  // Valid custom signature (even if different from configuredSignature)
  const customValid = inspectEmailSignature("Hi,\n\n-- \nCustom Team\n", SAMPLE_SIG);
  assert.equal(customValid.valid, true);
  assert.equal(customValid.status, "ok");

  // CRLF line endings
  const crlfValid = inspectEmailSignature("Hi,\r\n\r\n-- \r\nKernel Developer\r\n", SAMPLE_SIG);
  assert.equal(crlfValid.valid, true);
  assert.equal(crlfValid.status, "ok");
});

test("inspectEmailSignature flags missing signature, quoted-only signature, and patch diff separator", () => {
  const missing = inspectEmailSignature("Hello,\n\nPlease review this draft.\n", SAMPLE_SIG);
  assert.equal(missing.valid, false);
  assert.equal(missing.status, "missing");
  assert.match(missing.warning, /no signature/i);

  const empty = inspectEmailSignature("", SAMPLE_SIG);
  assert.equal(empty.valid, false);
  assert.equal(empty.status, "missing");

  // Quoted "> -- " belongs to the parent email, not the draft author
  const quotedOnly = inspectEmailSignature(
    "On Mon, Dev wrote:\n> patch text\n> -- \n> Original Author\n\nLooks good to me.\n",
    SAMPLE_SIG
  );
  assert.equal(quotedOnly.valid, false);
  assert.equal(quotedOnly.status, "missing");

  // Patch "---" diff separator is NOT a signature separator
  const patchOnly = inspectEmailSignature(
    "Commit message\n---\n a.c | 1 +\ndiff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c\n",
    SAMPLE_SIG
  );
  assert.equal(patchOnly.valid, false);
  assert.equal(patchOnly.status, "missing");
});

test("inspectEmailSignature flags incomplete delimiter ('--', '--  ', '--\\t') and empty signature body", () => {
  // Missing trailing space after "--"
  const noSpace = inspectEmailSignature(`Hello,\n\n--\n${SAMPLE_SIG}\n`, SAMPLE_SIG);
  assert.equal(noSpace.valid, false);
  assert.equal(noSpace.status, "incomplete_delimiter");
  assert.equal(noSpace.hasSignatureBody, true);
  assert.match(noSpace.warning, /trailing space/i);

  // Bare "--" with nothing below it
  const bareNoBody = inspectEmailSignature("Hello,\n\n--\n", SAMPLE_SIG);
  assert.equal(bareNoBody.valid, false);
  assert.equal(bareNoBody.status, "incomplete_delimiter");
  assert.equal(bareNoBody.hasSignatureBody, false);

  // Extra spaces or tab after "--"
  const extraSpace = inspectEmailSignature(`Hello,\n\n--  \n${SAMPLE_SIG}\n`, SAMPLE_SIG);
  assert.equal(extraSpace.valid, false);
  assert.equal(extraSpace.status, "incomplete_delimiter");
  assert.equal(extraSpace.hasSignatureBody, true);

  const tabSep = inspectEmailSignature(`Hello,\n\n--\t\n${SAMPLE_SIG}\n`, SAMPLE_SIG);
  assert.equal(tabSep.valid, false);
  assert.equal(tabSep.status, "incomplete_delimiter");

  // Exact "-- " with no signature lines below it
  const emptySig = inspectEmailSignature("Hello,\n\n-- \n   \n", SAMPLE_SIG);
  assert.equal(emptySig.valid, false);
  assert.equal(emptySig.status, "empty_signature");
  assert.equal(emptySig.hasSignatureBody, false);
  assert.match(emptySig.warning, /no signature text/i);
});

test("inspectEmailSignature detects trailing configured signature missing '-- ' line (LF and CRLF)", () => {
  const missingDelimLF = inspectEmailSignature(`Hello,\n\nThanks!\n\n${SAMPLE_SIG}\n`, SAMPLE_SIG);
  assert.equal(missingDelimLF.valid, false);
  assert.equal(missingDelimLF.status, "missing_delimiter");
  assert.equal(missingDelimLF.hasSignatureBody, true);
  assert.match(missingDelimLF.warning, /missing the "-- "/i);

  const missingDelimCRLF = inspectEmailSignature(
    "Hello,\r\n\r\nThanks!\r\n\r\nKernel Developer\r\nhttps://example.com\r\n",
    SAMPLE_SIG
  );
  assert.equal(missingDelimCRLF.valid, false);
  assert.equal(missingDelimCRLF.status, "missing_delimiter");

  // insertOrReplaceSignature adds "-- " without duplicating the trailing configured signature
  const fixedLF = insertOrReplaceSignature(`Hello,\n\nThanks!\n\n${SAMPLE_SIG}\n`, SAMPLE_SIG);
  assert.deepEqual(fixedLF, {
    value: `Hello,\n\nThanks!\n\n-- \n${SAMPLE_SIG}\n`,
    replaced: true,
    changed: true,
  });

  const fixedCRLF = insertOrReplaceSignature(
    "Hello,\r\n\r\nThanks!\r\n\r\nKernel Developer\r\nhttps://example.com\r\n",
    SAMPLE_SIG
  );
  assert.deepEqual(fixedCRLF, {
    value: `Hello,\r\n\r\nThanks!\n\n-- \n${SAMPLE_SIG}\n`,
    replaced: true,
    changed: true,
  });
});

test("fixSignatureDelimiterLine repairs '--' to '-- ' while preserving body, custom sig, and quotes", () => {
  const input = "> --\n> Quoted sig\n\nMy reply.\n\n--\nCustom Signature\nLine 2\n";
  const res = fixSignatureDelimiterLine(input);
  assert.equal(res.changed, true);
  assert.equal(res.value, "> --\n> Quoted sig\n\nMy reply.\n\n-- \nCustom Signature\nLine 2\n");
  assert.equal(inspectEmailSignature(res.value).valid, true);

  // Already valid separator is a no-op
  const noop = fixSignatureDelimiterLine("Reply\n\n-- \nSig\n");
  assert.equal(noop.changed, false);
});

test("attachPlainTextEditor fixSignatureDelimiter triggers onChange and supports Undo/Redo", () => {
  const listeners = new Map();
  const textarea = {
    value: "Hello,\n\n--\nMy Custom Sig\n",
    selectionStart: 0,
    selectionEnd: 0,
    focus() {},
    setSelectionRange(s, e) {
      this.selectionStart = s;
      this.selectionEnd = e;
    },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
  };

  const statuses = [];
  const toasts = [];
  const core = attachPlainTextEditor({
    textarea,
    initialValue: textarea.value,
    onChange: (val) => statuses.push(inspectEmailSignature(val).status),
    showToast: (msg) => toasts.push(msg),
  });

  assert.equal(inspectEmailSignature(textarea.value).status, "incomplete_delimiter");

  const fixed = core.fixSignatureDelimiter();
  assert.equal(fixed, true);
  assert.equal(textarea.value, "Hello,\n\n-- \nMy Custom Sig\n");
  assert.deepEqual(statuses, ["ok"]);
  assert.match(toasts[0], /-- /);

  // Undo restores the broken delimiter and notifies onChange so warning reappears
  core.performUndo();
  assert.equal(textarea.value, "Hello,\n\n--\nMy Custom Sig\n");
  assert.deepEqual(statuses, ["ok", "incomplete_delimiter"]);

  // Redo reapplies the fix
  core.performRedo();
  assert.equal(textarea.value, "Hello,\n\n-- \nMy Custom Sig\n");
  assert.deepEqual(statuses, ["ok", "incomplete_delimiter", "ok"]);
});

test("InternalEditor wires signature warning banner, live onChange, fix button, and config cleanup", () => {
  const src = fs.readFileSync(path.resolve("frontend/src/components/InternalEditor.js"), "utf-8");
  assert.equal(src.includes('id="comp-signature-warning"'), true);
  assert.equal(src.includes('id="btn-comp-fix-signature"'), true);
  assert.equal(src.includes("inspectEmailSignature("), true);
  assert.equal(src.includes("updateSignatureWarning()"), true);
  assert.equal(src.includes("fixSignatureDelimiter()"), true);
  assert.equal(src.includes("EVENT_CONFIG_LOADED"), true);
  assert.equal(src.includes("_unsubConfig"), true);
});
