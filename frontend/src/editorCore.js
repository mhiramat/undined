/**
 * Shared plain-text email editor core for UndineD.
 * Used by both InternalEditor (single email modal/window) and SeriesWorkspace (patch series editor).
 *
 * Provides:
 * - 72-75 display-column auto-wrapping & cascading paragraph reflow (with patch diff-region guard)
 * - EditorHistory-backed Undo/Redo (Ctrl+Z / Ctrl+Y / Ctrl+Shift+Z)
 * - Literal Tab insertion (tab-size: 8)
 * - Erase-after-cursor preserving signature (Ctrl+K)
 * - Insert/Replace configured signature ("-- \n<sig>\n")
 * - Optional Acked-by / Reviewed-by / Signed-off-by quick tags (Alt+A / Alt+R / Alt+S)
 * - Live cursor position indicator (Ln X, Col Y)
 * - In-Reply-To / References normalization helpers
 */

import { fetchConfig } from "./api.js";
import { EditorHistory } from "./editorHistory.js";
import { store } from "./store.js";

export const DEFAULT_WRAP_SOFT_COLUMNS = 72;
export const DEFAULT_WRAP_COLUMNS = 75;

function isWideCodePoint(cp) {
  return (
    (cp >= 0x1100 && cp <= 0x115f) ||
    (cp >= 0x2e80 && cp <= 0xa4cf && cp !== 0x303f) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe10 && cp <= 0xfe6f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x1f300 && cp <= 0x1f9ff) ||
    (cp >= 0x20000 && cp <= 0x3fffd)
  );
}

function charWidth(ch, col) {
  if (ch === "\t") {
    return 8 - (col % 8);
  }
  const cp = ch.codePointAt(0);
  return isWideCodePoint(cp) ? 2 : 1;
}

export function visualWidth(str) {
  let col = 0;
  for (const ch of str) {
    col += charWidth(ch, col);
  }
  return col;
}

const URL_SCHEME_PATTERN = `(?:(?:https?|ftps?|git|ssh|ircs?|nntp|news):\\/\\/|mailto:)`;

const NO_WRAP_TAG_LINE_RE =
  /^(?:[A-Za-z][A-Za-z0-9-]*-by|Fixes|Link|Closes|Resolves|BugLink|Bug|Cc|To|From|Subject|Date|Message-Id|In-Reply-To|References|Change-Id|Depends-on|Reverts|See-also|URL|Lore|Commit|Author|CommitDate|AuthorDate|base-commit|prerequisite-patch-id|prerequisite-message-id):(?:\s|$)/i;

const NO_WRAP_URL_LINE_RE = new RegExp(
  `^(?:(?:\\[[^\\]]+\\]:?|[-*•]|\\d+[.)])\\s+)?[<(\\["'（]?${URL_SCHEME_PATTERN}\\S+$`,
  "i"
);

const URL_TOKEN_RE = new RegExp(`(?:^|[^A-Za-z0-9_])${URL_SCHEME_PATTERN}\\S+`, "i");

const SENTENCE_END_RE = /[.。?!？！]["'”’)\]}）」』]*$/;
const LIST_ITEM_LINE_RE = /^(?:[-*+•]\s+|\d+[.)]\s+)/;
const DIFFSTAT_LINE_RE = /^\s+\S.*\|\s+(?:\d+\s*[+-]*|Bin\s+\d+)/;
const DIFFSTAT_SUMMARY_RE = /^\s+\d+\s+files?\s+changed,/;
const CJK_PUNCT_BREAK_CHARS = new Set([
  "、",
  "。",
  "，",
  "．",
  "）",
  "」",
  "』",
  "】",
  "〕",
  "］",
  "！",
  "？",
]);

export function isNoWrapTagLine(trimmed) {
  return Boolean(trimmed) && NO_WRAP_TAG_LINE_RE.test(trimmed);
}

export function isNoWrapUrlLine(trimmed) {
  return Boolean(trimmed) && NO_WRAP_URL_LINE_RE.test(trimmed);
}

function isUrlToken(w) {
  return Boolean(w) && URL_TOKEN_RE.test(w);
}

/**
 * Normalize an In-Reply-To header value to "<message-id>" or "" when empty.
 */
export function normalizeInReplyTo(raw) {
  const trimmed = String(raw || "").trim();
  if (!trimmed) return "";
  const bare = trimmed.replace(/^<+|>+$/g, "").trim();
  if (!bare) return "";
  return `<${bare}>`;
}

/**
 * Keep References aligned when a user inspects, edits, adds, or clears In-Reply-To.
 */
export function syncReferencesWithInReplyTo(originalRefs, originalInReplyTo, nextInReplyTo) {
  const normNext = normalizeInReplyTo(nextInReplyTo);
  const normOrig = normalizeInReplyTo(originalInReplyTo);
  const origRefsTrimmed = String(originalRefs || "").trim();

  if (!normNext) {
    return "";
  }
  if (normNext === normOrig) {
    return origRefsTrimmed;
  }
  if (!origRefsTrimmed) {
    return normNext;
  }
  const existingTokens = origRefsTrimmed.split(/\s+/).filter(Boolean);
  if (existingTokens.includes(normNext)) {
    return origRefsTrimmed;
  }
  return `${origRefsTrimmed} ${normNext}`;
}

/**
 * Wrap lines in a review comment around maxCols columns (default 75).
 * Quoted lines (">"), fenced code blocks ("```"), tab-indented lines,
 * kernel/mail trailer tags (e.g. "Fixes:", "Link:", "Closes:"), and URL lines are preserved.
 */
export function wrapCommentText(text, maxCols = DEFAULT_WRAP_COLUMNS) {
  if (!text || typeof text !== "string") return text || "";
  const limit = maxCols > 0 ? maxCols : DEFAULT_WRAP_COLUMNS;
  const rawLines = text.replace(/\r\n/g, "\n").split("\n");
  const outLines = [];
  let inCodeFence = false;

  for (const line of rawLines) {
    const trimmed = line.trim();
    if (trimmed.startsWith("```")) {
      inCodeFence = !inCodeFence;
      outLines.push(line);
      continue;
    }
    if (inCodeFence || trimmed === "" || visualWidth(line) <= limit) {
      outLines.push(line);
      continue;
    }
    if (
      trimmed.startsWith(">") ||
      line.startsWith("\t") ||
      isNoWrapTagLine(trimmed) ||
      isNoWrapUrlLine(trimmed)
    ) {
      outLines.push(line);
      continue;
    }

    let indentLen = 0;
    while (indentLen < line.length && line[indentLen] === " ") {
      indentLen++;
    }
    const indent = indentLen <= 8 ? line.slice(0, indentLen) : "";
    const indentWidth = visualWidth(indent);

    const words = line.slice(indentLen).trim().split(/\s+/).filter(Boolean);
    if (words.length === 0) {
      outLines.push(line);
      continue;
    }

    let curLine = "";
    let curWidth = 0;

    for (const word of words) {
      const wordWidth = visualWidth(word);
      if (indentWidth + wordWidth <= limit) {
        if (curLine === "") {
          curLine = indent + word;
          curWidth = indentWidth + wordWidth;
        } else if (curWidth + 1 + wordWidth <= limit) {
          curLine += " " + word;
          curWidth += 1 + wordWidth;
        } else {
          outLines.push(curLine);
          curLine = indent + word;
          curWidth = indentWidth + wordWidth;
        }
      } else if (isUrlToken(word)) {
        if (curLine !== "") {
          outLines.push(curLine);
          curLine = "";
          curWidth = 0;
        }
        outLines.push(indent + word);
      } else {
        if (curLine !== "") {
          outLines.push(curLine);
          curLine = "";
          curWidth = 0;
        }
        let chunk = indent;
        let chunkWidth = indentWidth;
        for (const ch of word) {
          let cw = charWidth(ch, chunkWidth);
          if (chunkWidth + cw > limit && chunk !== indent) {
            outLines.push(chunk);
            chunk = indent;
            chunkWidth = indentWidth;
            cw = charWidth(ch, chunkWidth);
          }
          chunk += ch;
          chunkWidth += cw;
        }
        if (chunk !== indent) {
          curLine = chunk;
          curWidth = chunkWidth;
        }
      }
    }

    if (curLine !== "") {
      outLines.push(curLine);
    }
  }

  return outLines.join("\n");
}

/**
 * Wrap unquoted comment blocks inside a composed reply body around maxCols columns,
 * while preserving the attribution line, quoted lines (">"), and signature ("-- ").
 */
export function wrapReplyBodyComments(body, maxCols = DEFAULT_WRAP_COLUMNS) {
  if (!body || typeof body !== "string") return body || "";
  const sigMatch = /(?:^|\n)--[ \t]*(?:\r?\n|$)/g;
  let match;
  let sigStart = -1;
  while ((match = sigMatch.exec(body)) !== null) {
    sigStart = match.index + (match[0].startsWith("\n") ? 1 : 0);
  }

  const mainPart = sigStart !== -1 ? body.slice(0, sigStart) : body;
  const sigPart = sigStart !== -1 ? body.slice(sigStart) : "";

  const lines = mainPart.replace(/\r\n/g, "\n").split("\n");
  const out = [];
  let inCodeFence = false;

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const trimmed = line.trim();
    if (trimmed.startsWith("```")) {
      inCodeFence = !inCodeFence;
      out.push(line);
      continue;
    }
    if (
      inCodeFence ||
      (i === 0 && /^On .+ wrote:$/.test(trimmed)) ||
      trimmed === "" ||
      trimmed.startsWith(">")
    ) {
      out.push(line);
      continue;
    }
    out.push(wrapCommentText(line, maxCols));
  }

  return out.join("\n") + sigPart;
}

function endsWithSentenceTerminator(str) {
  const trimmed = typeof str === "string" ? str.trimEnd() : "";
  return trimmed.length > 0 && SENTENCE_END_RE.test(trimmed);
}

function getLeadingSpaceIndent(line) {
  let indentLen = 0;
  while (indentLen < line.length && line[indentLen] === " ") {
    indentLen++;
  }
  return {
    indentLen,
    indent: indentLen <= 8 ? line.slice(0, indentLen) : "",
  };
}

/**
 * Detect whether the line at lineStart sits inside a unified diff or patch diffstat
 * so live auto-wrapping never corrupts patch diffs.
 */
export function isLineInPatchDiffRegion(value, lineStart) {
  if (!value || typeof value !== "string" || lineStart < 0) return false;
  const before = value.slice(0, lineStart);
  if (/(?:^|\n)(?:diff --git |--- a\/|\+\+\+ b\/|@@ -\d+)/.test(before)) {
    return true;
  }
  const nextNl = value.indexOf("\n", lineStart);
  const line = value.slice(lineStart, nextNl === -1 ? value.length : nextNl);
  return (
    line.startsWith("diff --git ") ||
    line.startsWith("--- a/") ||
    line.startsWith("+++ b/") ||
    /^@@ -\d+/.test(line) ||
    DIFFSTAT_LINE_RE.test(line) ||
    DIFFSTAT_SUMMARY_RE.test(line)
  );
}

function isEditorWrappableLine(line) {
  const trimmed = line.trim();
  return !(
    trimmed === "" ||
    trimmed.startsWith(">") ||
    trimmed.startsWith("```") ||
    line.startsWith("\t") ||
    line.startsWith("-- ") ||
    line === "--" ||
    trimmed === "---" ||
    trimmed.startsWith("--- ") ||
    trimmed.startsWith("+++ ") ||
    trimmed.startsWith("diff --git ") ||
    /^@@ -\d+/.test(trimmed) ||
    DIFFSTAT_LINE_RE.test(line) ||
    DIFFSTAT_SUMMARY_RE.test(line) ||
    /^On .+ wrote:$/.test(trimmed) ||
    isNoWrapTagLine(trimmed) ||
    isNoWrapUrlLine(trimmed)
  );
}

function isJoinableNextLine(nextLine, expectedIndent) {
  if (typeof nextLine !== "string") return false;
  const trimmed = nextLine.trim();
  if (trimmed === "" || !isEditorWrappableLine(nextLine) || LIST_ITEM_LINE_RE.test(trimmed)) {
    return false;
  }
  const { indentLen, indent } = getLeadingSpaceIndent(nextLine);
  if (indentLen > 8 || indent !== expectedIndent) {
    return false;
  }
  return true;
}

function needsSpaceBetween(left, right) {
  if (!left || !right) return false;
  const leftChars = Array.from(left);
  const rightChars = Array.from(right);
  const lastCh = leftChars[leftChars.length - 1];
  const firstCh = rightChars[0];
  if (/\s/.test(lastCh) || /\s/.test(firstCh)) {
    return false;
  }
  if (isWideCodePoint(lastCh.codePointAt(0)) || isWideCodePoint(firstCh.codePointAt(0))) {
    return false;
  }
  return true;
}

function splitOverlongEditorLine(line, softLimit, hardLimit) {
  if (!isEditorWrappableLine(line) || visualWidth(line) <= hardLimit) {
    return null;
  }

  const { indentLen, indent } = getLeadingSpaceIndent(line);

  let col = 0;
  let idx = 0;
  let lastSpaceIdx = -1;
  for (const ch of line) {
    const cw = charWidth(ch, col);
    if (idx >= indentLen && ch === " " && col <= hardLimit) {
      lastSpaceIdx = idx;
    }
    col += cw;
    idx += ch.length;
  }

  if (lastSpaceIdx !== -1 && lastSpaceIdx > indentLen) {
    let tokenStart = lastSpaceIdx + 1;
    while (tokenStart < line.length && line[tokenStart] === " ") {
      tokenStart++;
    }
    const nextSpaceIdx = line.indexOf(" ", tokenStart);
    const crossingToken =
      nextSpaceIdx === -1 ? line.slice(tokenStart) : line.slice(tokenStart, nextSpaceIdx);

    if (isUrlToken(crossingToken)) {
      if (nextSpaceIdx !== -1 && line.slice(nextSpaceIdx + 1).trim() !== "") {
        return {
          head: line.slice(0, nextSpaceIdx),
          tail: line.slice(nextSpaceIdx + 1),
          indent,
          splitAt: nextSpaceIdx,
          consumedSpace: true,
        };
      }
      return null;
    }

    return {
      head: line.slice(0, lastSpaceIdx),
      tail: line.slice(lastSpaceIdx + 1),
      indent,
      splitAt: lastSpaceIdx,
      consumedSpace: true,
    };
  }

  const firstSpaceAfterIndent = line.indexOf(" ", indentLen);
  const firstToken =
    firstSpaceAfterIndent === -1
      ? line.slice(indentLen)
      : line.slice(indentLen, firstSpaceAfterIndent);
  if (isUrlToken(firstToken)) {
    if (firstSpaceAfterIndent !== -1 && line.slice(firstSpaceAfterIndent + 1).trim() !== "") {
      return {
        head: line.slice(0, firstSpaceAfterIndent),
        tail: line.slice(firstSpaceAfterIndent + 1),
        indent,
        splitAt: firstSpaceAfterIndent,
        consumedSpace: true,
      };
    }
    return null;
  }

  // Spaceless text (e.g. Japanese): prefer breaking after punctuation within [softLimit, hardLimit],
  // otherwise break at softLimit (falling back to hardLimit if needed).
  col = 0;
  idx = 0;
  let punctSplitIdx = -1;
  let softSplitIdx = -1;
  let hardSplitIdx = -1;
  for (const ch of line) {
    const cw = charWidth(ch, col);
    const nextCol = col + cw;
    const nextIdx = idx + ch.length;
    if (idx > indentLen) {
      if (softSplitIdx === -1 && nextCol > softLimit) {
        softSplitIdx = idx;
      }
      if (hardSplitIdx === -1 && nextCol > hardLimit) {
        hardSplitIdx = idx;
      }
    }
    if (
      nextIdx > indentLen &&
      CJK_PUNCT_BREAK_CHARS.has(ch) &&
      nextCol >= softLimit &&
      nextCol <= hardLimit
    ) {
      punctSplitIdx = nextIdx;
    }
    col = nextCol;
    idx = nextIdx;
  }

  const splitIdx =
    punctSplitIdx !== -1
      ? punctSplitIdx
      : softSplitIdx !== -1
        ? softSplitIdx
        : hardSplitIdx;
  if (splitIdx === -1 || splitIdx <= indentLen || splitIdx >= line.length) {
    return null;
  }

  return {
    head: line.slice(0, splitIdx),
    tail: line.slice(splitIdx),
    indent,
    splitAt: splitIdx,
    consumedSpace: false,
  };
}

/**
 * Automatically wrap the current line around 72-75 columns while typing in the editor,
 * skipping patch diff/diffstat regions, and cascade-reflow overflow into subsequent
 * joinable paragraph lines when the wrapped line does not end with a sentence terminator.
 * Returns { value, cursor } if the text was modified, or null if no wrap was needed.
 */
export function autoWrapEditorLine(
  value,
  cursorOffset,
  maxCols = DEFAULT_WRAP_COLUMNS,
  softCols = DEFAULT_WRAP_SOFT_COLUMNS
) {
  if (!value || typeof value !== "string" || cursorOffset == null) return null;
  const hardLimit = maxCols > 0 ? maxCols : DEFAULT_WRAP_COLUMNS;
  const softLimit = Math.min(softCols > 0 ? softCols : DEFAULT_WRAP_SOFT_COLUMNS, hardLimit);

  const lineStart = cursorOffset <= 0 ? 0 : value.lastIndexOf("\n", cursorOffset - 1) + 1;
  if (isLineInPatchDiffRegion(value, lineStart)) {
    return null;
  }

  const tailLines = value.slice(lineStart).split("\n");

  let cursorLineIdx = 0;
  let cursorColIdx = cursorOffset - lineStart;
  let changed = false;

  const maxSteps = tailLines.length + 200;
  for (let i = 0, steps = 0; i < tailLines.length && steps < maxSteps; steps++) {
    const split = splitOverlongEditorLine(tailLines[i], softLimit, hardLimit);
    if (!split) {
      break;
    }
    changed = true;

    const { head, tail, indent, splitAt, consumedSpace } = split;
    tailLines[i] = head;

    if (cursorLineIdx === i) {
      if (consumedSpace) {
        if (cursorColIdx > splitAt) {
          cursorLineIdx = i + 1;
          cursorColIdx = indent.length + (cursorColIdx - (splitAt + 1));
        }
      } else if (cursorColIdx >= splitAt) {
        cursorLineIdx = i + 1;
        cursorColIdx = indent.length + (cursorColIdx - splitAt);
      }
    }

    const canJoin =
      tail.trim() !== "" &&
      !endsWithSentenceTerminator(tail) &&
      i + 1 < tailLines.length &&
      isJoinableNextLine(tailLines[i + 1], indent);

    if (canJoin) {
      const nextContent = tailLines[i + 1].slice(indent.length);
      const sep = needsSpaceBetween(tail, nextContent) ? " " : "";
      tailLines[i + 1] = indent + tail + sep + nextContent;
    } else {
      tailLines.splice(i + 1, 0, indent + tail);
    }

    i += 1;
  }

  if (!changed) {
    return null;
  }

  let newCursor = lineStart;
  for (let j = 0; j < cursorLineIdx; j++) {
    newCursor += tailLines[j].length + 1;
  }
  newCursor += cursorColIdx;

  return {
    value: value.slice(0, lineStart) + tailLines.join("\n"),
    cursor: newCursor,
  };
}

/**
 * Calculate the erase range after cursor while preserving the signature ("-- " line).
 * Returns { end: number, sigFound: boolean } or null if nothing to erase.
 */
export function findEraseRange(val, start) {
  if (start >= val.length) return null;

  // Search for signature separator line "-- " (RFC 3676 standard, or "--")
  const regex = /(?:^|\n)--[ \t]*(?:\r?\n|$)/g;
  let match;
  let targetSigIndex = -1;

  while ((match = regex.exec(val)) !== null) {
    const lineStart = match.index + (match[0].startsWith("\n") ? 1 : 0);
    if (lineStart >= start) {
      targetSigIndex = lineStart;
    }
  }

  if (targetSigIndex === -1) {
    return { end: val.length, sigFound: false };
  }

  if (targetSigIndex === start) {
    return { end: start, sigFound: true };
  }

  // Count newlines before signature line
  let newlinesBeforeSig = 0;
  let p = targetSigIndex - 1;
  while (p >= start && (val[p] === "\n" || val[p] === "\r")) {
    if (val[p] === "\n") newlinesBeforeSig++;
    p--;
  }

  // Count newlines before cursor
  let newlinesBeforeCursor = 0;
  p = start - 1;
  while (p >= 0 && (val[p] === "\n" || val[p] === "\r")) {
    if (val[p] === "\n") newlinesBeforeCursor++;
    p--;
  }

  // If start === 0, keep no leading newlines; otherwise preserve up to 2 newlines (one empty line)
  const desiredNewlines = start === 0 ? 0 : Math.min(2, Math.max(1, newlinesBeforeSig));
  const neededFromSig = Math.max(0, desiredNewlines - newlinesBeforeCursor);

  let preservedNewlines = 0;
  let end = targetSigIndex;
  while (end > start && preservedNewlines < neededFromSig) {
    if (val[end - 1] === "\n") {
      preservedNewlines++;
      end--;
    } else if (val[end - 1] === "\r") {
      end--;
    } else {
      break;
    }
  }

  return { end, sigFound: true };
}

function findTrailingUnquotedSignatureIndex(text, sigText) {
  if (!text || !sigText) return -1;
  const normSig = sigText.replace(/\r\n/g, "\n").replace(/^\n+|\n+$/g, "");
  if (!normSig.trim()) return -1;

  const sigLines = normSig.split("\n");
  if (sigLines.some((l) => l.trimStart().startsWith(">"))) {
    return -1;
  }

  // Build line ranges preserving exact byte/char offsets in the original text (LF or CRLF).
  const lineRanges = [];
  let pos = 0;
  while (pos <= text.length) {
    const nlIdx = text.indexOf("\n", pos);
    const end = nlIdx === -1 ? text.length : nlIdx;
    const rawLine = text.slice(pos, end).replace(/\r$/, "");
    lineRanges.push({ start: pos, text: rawLine });
    if (nlIdx === -1) break;
    pos = nlIdx + 1;
  }

  // Drop trailing blank/whitespace-only lines.
  let lastNonEmpty = lineRanges.length - 1;
  while (lastNonEmpty >= 0 && lineRanges[lastNonEmpty].text.trim() === "") {
    lastNonEmpty--;
  }
  const firstSigLineIdx = lastNonEmpty - sigLines.length + 1;
  if (firstSigLineIdx < 0) return -1;

  for (let i = 0; i < sigLines.length; i++) {
    const candidateLine = lineRanges[firstSigLineIdx + i].text;
    const expectedLine = sigLines[i];
    if (i === sigLines.length - 1) {
      if (candidateLine.replace(/[ \t]+$/, "") !== expectedLine.replace(/[ \t]+$/, "")) {
        return -1;
      }
    } else if (candidateLine !== expectedLine) {
      return -1;
    }
  }

  return lineRanges[firstSigLineIdx].start;
}

/**
 * Inspect an email body for a valid RFC 3676 signature ("-- " line followed by
 * non-empty signature text). Quoted "> -- " lines and "---" patch separators
 * are ignored.
 *
 * Returns:
 *   {
 *     status: "ok" | "missing" | "missing_delimiter" | "incomplete_delimiter" | "empty_signature",
 *     valid: boolean,
 *     warning: string,
 *     hasSignatureBody: boolean,
 *   }
 */
export function inspectEmailSignature(val, configuredSignature = "") {
  const text = typeof val === "string" ? val.replace(/\r\n/g, "\n") : "";
  const lines = text.split("\n");

  let lastSepIdx = -1;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (/^--[ \t]*$/.test(line)) {
      lastSepIdx = i;
    }
  }

  if (lastSepIdx !== -1) {
    const sepLine = lines[lastSepIdx];
    const afterText = lines.slice(lastSepIdx + 1).join("\n").trim();
    const hasSignatureBody = afterText.length > 0;

    if (sepLine === "-- ") {
      if (hasSignatureBody) {
        return {
          status: "ok",
          valid: true,
          warning: "",
          hasSignatureBody: true,
        };
      }
      return {
        status: "empty_signature",
        valid: false,
        warning: 'Signature is incomplete: no signature text found below the "-- " line.',
        hasSignatureBody: false,
      };
    }

    if (sepLine === "--") {
      return {
        status: "incomplete_delimiter",
        valid: false,
        warning: hasSignatureBody
          ? 'Signature is incomplete: separator "--" is missing a trailing space (RFC 3676 requires "-- ").'
          : 'Signature is incomplete: separator "--" is missing a trailing space ("-- ") and signature text.',
        hasSignatureBody,
      };
    }

    return {
      status: "incomplete_delimiter",
      valid: false,
      warning: hasSignatureBody
        ? 'Signature is incomplete: separator must be exactly "-- " (two dashes followed by a single space).'
        : 'Signature is incomplete: separator must be exactly "-- " with signature text below it.',
      hasSignatureBody,
    };
  }

  const sigNorm = typeof configuredSignature === "string"
    ? configuredSignature.replace(/\r\n/g, "\n").replace(/^\n+|\n+$/g, "")
    : "";
  if (sigNorm.trim() && findTrailingUnquotedSignatureIndex(text, sigNorm) !== -1) {
    return {
      status: "missing_delimiter",
      valid: false,
      warning: 'Signature is incomplete: missing the "-- " separator line before the signature.',
      hasSignatureBody: true,
    };
  }

  return {
    status: "missing",
    valid: false,
    warning: 'Draft has no signature (missing "-- " separator line and signature).',
    hasSignatureBody: false,
  };
}

/**
 * Fix the last unquoted malformed signature delimiter line (e.g. "--" without
 * trailing space, or "--  " / "--\t") to exact RFC 3676 "-- ", preserving all
 * surrounding body and signature lines.
 */
export function fixSignatureDelimiterLine(val) {
  const text = typeof val === "string" ? val : "";
  const normalized = text.replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");

  let lastMalformedIdx = -1;
  for (let i = 0; i < lines.length; i++) {
    if (/^--[ \t]*$/.test(lines[i]) && lines[i] !== "-- ") {
      lastMalformedIdx = i;
    }
  }

  if (lastMalformedIdx === -1) {
    return { value: text, changed: false };
  }

  lines[lastMalformedIdx] = "-- ";
  const newVal = lines.join("\n");
  return { value: newVal, changed: newVal !== text };
}

/**
 * Insert the configured signature at the end of an email body, or replace an
 * existing trailing signature separated by an unquoted "-- " / "--" line
 * (or a trailing unquoted copy of the configured signature missing "-- ").
 * Returns { value: string, replaced: boolean, changed: boolean }.
 */
export function insertOrReplaceSignature(val, signature) {
  const text = typeof val === "string" ? val : "";
  const sigText = typeof signature === "string"
    ? signature.replace(/\r\n/g, "\n").replace(/\n+$/, "")
    : "";

  if (!sigText.trim()) {
    return { value: text, replaced: false, changed: false };
  }

  // Search for the last unquoted signature separator line ("-- " per RFC 3676, or "--")
  const regex = /(?:^|\n)--[ \t]*(?:\r?\n|$)/g;
  let match;
  let lastSigIndex = -1;

  while ((match = regex.exec(text)) !== null) {
    lastSigIndex = match.index + (match[0].startsWith("\n") ? 1 : 0);
  }

  const formattedSig = `-- \n${sigText}\n`;
  let newVal;
  let replaced = false;

  if (lastSigIndex !== -1) {
    replaced = true;
    const beforeSig = text.slice(0, lastSigIndex).replace(/(?:\r?\n)+$/, "");
    newVal = beforeSig.length > 0 ? `${beforeSig}\n\n${formattedSig}` : `\n\n${formattedSig}`;
  } else {
    const trailingSigIdx = findTrailingUnquotedSignatureIndex(text, sigText);
    if (trailingSigIdx !== -1) {
      replaced = true;
      const beforeSig = text.slice(0, trailingSigIdx).replace(/(?:\r?\n)+$/, "");
      newVal = beforeSig.length > 0 ? `${beforeSig}\n\n${formattedSig}` : `\n\n${formattedSig}`;
    } else {
      const trimmedBody = text.replace(/(?:\r?\n)+$/, "");
      newVal = trimmedBody.length > 0 ? `${trimmedBody}\n\n${formattedSig}` : `\n\n${formattedSig}`;
    }
  }

  return {
    value: newVal,
    replaced,
    changed: newVal !== text,
  };
}

/**
 * Render the shared editor toolbar HTML.
 * Supports optional Acked-by/Reviewed-by tags, Signed-off-by tag, and file attachment controls while
 * keeping Erase, Signature, Auto-Wrap toggle, and Undo/Redo consistent across editors.
 */
export function renderEditorToolbarHtml({
  ids = {},
  showTags = true,
  showSignedOffBy = true,
  showAttach = false,
  autoWrapEnabled = true,
} = {}) {
  const ackedId = ids.acked || "btn-insert-acked";
  const reviewedId = ids.reviewed || "btn-insert-reviewed";
  const signedOffById = ids.signedOffBy || "btn-insert-signed-off-by";
  const eraseId = ids.erase || "btn-erase-after-cursor";
  const sigId = ids.signature || "btn-insert-signature";
  const wrapId = ids.wrapToggle || "btn-comp-wrap-toggle";
  const attachId = ids.attach || "btn-comp-attach";
  const fileInputId = ids.fileInput || "comp-file-input";
  const undoId = ids.undo || "btn-comp-undo";
  const redoId = ids.redo || "btn-comp-redo";
  const hasAnyTag = Boolean(showTags || showSignedOffBy);

  return `
      <div class="composer-toolbar">
        <span class="composer-toolbar-label">${hasAnyTag ? "Insert Tag:" : "Edit:"}</span>
        ${showTags ? `
        <button type="button" class="composer-tag-btn" id="${ackedId}" title="Insert Acked-by: tag at cursor (Alt+A)">
          🏷️ Acked-by
        </button>
        <button type="button" class="composer-tag-btn" id="${reviewedId}" title="Insert Reviewed-by: tag at cursor (Alt+R)">
          🏷️ Reviewed-by
        </button>
        ` : ""}
        ${showSignedOffBy ? `
        <button type="button" class="composer-tag-btn" id="${signedOffById}" title="Insert Signed-off-by: tag at cursor (Alt+S)">
          🏷️ Signed-off-by
        </button>
        ` : ""}
        <button type="button" class="composer-tag-btn" id="${eraseId}" title="Erase text lines after cursor, keeping signature (Ctrl+K)">
          ✂️ Erase after cursor
        </button>
        <button type="button" class="composer-tag-btn" id="${sigId}" title="Insert or replace configured signature at end of message">
          ✍️ Signature
        </button>
        <button type="button" class="composer-tag-btn ${autoWrapEnabled ? "active" : ""}" id="${wrapId}" aria-pressed="${autoWrapEnabled ? "true" : "false"}" title="Toggle 72-75 column auto-wrapping (patch diff hunks are always preserved)">
          ${autoWrapEnabled ? "↩ Wrap: ON" : "↩ Wrap: OFF"}
        </button>
        ${showAttach ? `
        <span class="composer-toolbar-separator"></span>
        <button type="button" class="composer-tag-btn" id="${attachId}" title="Attach MIME-encoded file(s) (or drag & drop files onto editor)">
          📎 Attach File
        </button>
        <input type="file" id="${fileInputId}" multiple style="display: none;" />
        ` : ""}
        <span class="composer-toolbar-separator"></span>
        <button type="button" class="composer-tag-btn" id="${undoId}" title="Undo (Ctrl+Z)" disabled>
          ↩️ Undo
        </button>
        <button type="button" class="composer-tag-btn" id="${redoId}" title="Redo (Ctrl+Y)" disabled>
          ↪️ Redo
        </button>
      </div>
  `;
}

function getUserTagIdentity() {
  const cfg = store.getState().config;
  const name = cfg?.from_name?.trim() || "";
  const email = cfg?.from_email?.trim() || "";
  if (name && email) {
    return `${name} <${email}>`;
  }
  if (email) {
    return `<${email}>`;
  }
  if (name) {
    return name;
  }
  return "";
}

/**
 * Attach shared plain-text editing behavior (Undo/Redo, Tab, 72-75 auto-wrap with
 * diff guard, IME compositionend wrap, Erase-after-cursor, Signature, quick tags,
 * cursor position indicator) to a textarea and its toolbar controls.
 */
export function attachPlainTextEditor({
  textarea,
  rootEl = null,
  metaInputs = [],
  buttons = {},
  posIndicator = null,
  initialValue = null,
  autoWrapEnabled = true,
  enableTags = true,
  enableSignedOffBy = true,
  onAutoWrapToggle = null,
  onCtrlEnter = null,
  onChange = null,
  showToast = () => {},
}) {
  if (!textarea) return null;

  const initVal = initialValue != null ? String(initialValue) : String(textarea.value || "");
  const history = new EditorHistory(initVal, 0, 0);
  let wrapEnabled = Boolean(autoWrapEnabled);
  let isComposing = false;
  let lastTagInsertTime = 0;

  const {
    ackedBtn = null,
    reviewedBtn = null,
    signedOffByBtn = null,
    eraseBtn = null,
    signatureBtn = null,
    wrapToggleBtn = null,
    undoBtn = null,
    redoBtn = null,
  } = buttons;

  function notifyChange() {
    if (typeof onChange === "function") {
      onChange(textarea.value);
    }
  }

  function updateCursorPos() {
    if (!posIndicator) return;
    const pos = textarea.selectionStart ?? 0;
    const text = (textarea.value || "").substring(0, pos);
    const lines = text.split("\n");
    const lineNo = lines.length;
    const colNo = lines[lines.length - 1].length + 1;
    posIndicator.innerText = `Ln ${lineNo}, Col ${colNo}`;
  }

  function updateUndoRedoUI() {
    if (undoBtn) undoBtn.disabled = !history.canUndo();
    if (redoBtn) redoBtn.disabled = !history.canRedo();
  }

  function updateWrapToggleUI() {
    if (!wrapToggleBtn) return;
    wrapToggleBtn.textContent = wrapEnabled ? "↩ Wrap: ON" : "↩ Wrap: OFF";
    if (typeof wrapToggleBtn.setAttribute === "function") {
      wrapToggleBtn.setAttribute("aria-pressed", wrapEnabled ? "true" : "false");
    }
    if (wrapToggleBtn.classList) {
      wrapToggleBtn.classList.toggle("active", wrapEnabled);
    }
  }

  function setSelection(start, end = start) {
    if (typeof textarea.setSelectionRange === "function") {
      textarea.setSelectionRange(start, end);
    } else {
      textarea.selectionStart = start;
      textarea.selectionEnd = end;
    }
  }

  function focusTextarea() {
    if (typeof textarea.focus === "function") {
      textarea.focus();
    }
  }

  function performUndo() {
    const state = history.undo();
    if (!state) return;
    textarea.value = state.value;
    setSelection(state.selectionStart, state.selectionEnd);
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
  }

  function performRedo() {
    const state = history.redo();
    if (!state) return;
    textarea.value = state.value;
    setSelection(state.selectionStart, state.selectionEnd);
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
  }

  function insertTag(tagType) {
    if (tagType === "Signed-off-by") {
      if (!enableTags && !enableSignedOffBy) return;
    } else if (!enableTags) {
      return;
    }
    const now = Date.now();
    if (now - lastTagInsertTime < 300) {
      return;
    }
    lastTagInsertTime = now;

    const identity = getUserTagIdentity();
    const hasIdentity = Boolean(identity);
    const tagText = hasIdentity ? `${tagType}: ${identity}` : `${tagType}: `;

    focusTextarea();

    const start = textarea.selectionStart ?? 0;
    const end = textarea.selectionEnd ?? start;
    const val = textarea.value || "";

    const before = val.substring(0, start);
    const after = val.substring(end);

    const needLeadingNewline = before.length > 0 && !before.endsWith("\n");
    const needTrailingNewline = hasIdentity && (after.length === 0 || !after.startsWith("\n"));

    const textToInsert = (needLeadingNewline ? "\n" : "") + tagText + (needTrailingNewline ? "\n" : "");

    textarea.value = before + textToInsert + after;
    const newPos = start + textToInsert.length;
    setSelection(newPos, newPos);

    history.record(textarea.value, newPos, newPos, "tag", true);
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
    showToast(`Inserted ${tagType}:`, "info");
  }

  function eraseLinesAfterCursor() {
    focusTextarea();
    const val = textarea.value || "";
    const start = textarea.selectionStart ?? 0;
    if (start >= val.length) {
      showToast("Cursor is already at the end of text", "info");
      return;
    }

    const range = findEraseRange(val, start);
    if (!range || range.end <= start) {
      showToast(range?.sigFound ? "Cursor is already before signature" : "Nothing to erase after cursor", "info");
      return;
    }

    const end = range.end;
    const removedText = val.substring(start, end);
    const removedLines = removedText.split("\n").length;

    textarea.value = val.substring(0, start) + val.substring(end);
    setSelection(start, start);

    history.record(textarea.value, start, start, "erase", true);
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();

    if (range.sigFound) {
      showToast(`Erased ${removedLines} line${removedLines > 1 ? "s" : ""} before signature`, "info");
    } else {
      showToast(`Erased ${removedLines} line${removedLines > 1 ? "s" : ""} after cursor`, "info");
    }
  }

  async function insertSignature() {
    let cfg = store.getState().config;
    if (!cfg || !cfg.signature || !String(cfg.signature).trim()) {
      try {
        const freshCfg = await fetchConfig();
        if (freshCfg) {
          store.setConfig(freshCfg);
          cfg = freshCfg;
        }
      } catch (err) {
        console.warn("Could not refresh config for signature:", err);
      }
    }

    const sig = cfg?.signature;
    if (!sig || !String(sig).trim()) {
      showToast("No signature configured (check smtp.signature_file)", "warning");
      focusTextarea();
      return;
    }

    focusTextarea();
    const prevStart = textarea.selectionStart ?? 0;
    const prevEnd = textarea.selectionEnd ?? prevStart;
    const result = insertOrReplaceSignature(textarea.value || "", sig);

    if (!result.changed) {
      showToast("Signature is already up to date", "info");
      return;
    }

    textarea.value = result.value;
    const newStart = Math.min(prevStart, result.value.length);
    const newEnd = Math.min(prevEnd, result.value.length);
    setSelection(newStart, newEnd);

    history.record(textarea.value, newStart, newEnd, "signature", true);
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
    showToast(result.replaced ? "Replaced signature" : "Inserted signature", "info");
  }

  function fixSignatureDelimiter() {
    focusTextarea();
    const prevStart = textarea.selectionStart ?? 0;
    const prevEnd = textarea.selectionEnd ?? prevStart;
    const result = fixSignatureDelimiterLine(textarea.value || "");
    if (!result.changed) {
      return false;
    }

    textarea.value = result.value;
    const newStart = Math.min(prevStart, result.value.length);
    const newEnd = Math.min(prevEnd, result.value.length);
    setSelection(newStart, newEnd);

    history.record(textarea.value, newStart, newEnd, "signature", true);
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
    showToast('Fixed signature separator to "-- "', "info");
    return true;
  }

  function applyAutoWrapIfEnabled() {
    if (!wrapEnabled) return;
    if (textarea.selectionStart !== textarea.selectionEnd) return;
    const wrapped = autoWrapEditorLine(
      textarea.value,
      textarea.selectionStart,
      DEFAULT_WRAP_COLUMNS
    );
    if (wrapped) {
      textarea.value = wrapped.value;
      setSelection(wrapped.cursor, wrapped.cursor);
      history.record(textarea.value, wrapped.cursor, wrapped.cursor, "wrap", true);
    }
  }

  undoBtn?.addEventListener("click", () => {
    focusTextarea();
    performUndo();
  });
  redoBtn?.addEventListener("click", () => {
    focusTextarea();
    performRedo();
  });
  ackedBtn?.addEventListener("click", () => insertTag("Acked-by"));
  reviewedBtn?.addEventListener("click", () => insertTag("Reviewed-by"));
  signedOffByBtn?.addEventListener("click", () => insertTag("Signed-off-by"));
  eraseBtn?.addEventListener("click", eraseLinesAfterCursor);
  signatureBtn?.addEventListener("click", insertSignature);
  wrapToggleBtn?.addEventListener("click", () => {
    wrapEnabled = !wrapEnabled;
    updateWrapToggleUI();
    if (typeof onAutoWrapToggle === "function") {
      onAutoWrapToggle(wrapEnabled);
    }
    showToast(
      wrapEnabled
        ? "Auto-wrap (72-75 cols) enabled"
        : "Auto-wrap disabled",
      "info"
    );
    focusTextarea();
  });

  if (rootEl) {
    rootEl.addEventListener("keydown", (e) => {
      if (e.repeat) return;

      const isEditingMetaInput = metaInputs.includes(e.target);
      if (!isEditingMetaInput) {
        if ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && (e.key === "z" || e.key === "Z")) {
          e.preventDefault();
          e.stopPropagation();
          focusTextarea();
          performUndo();
          return;
        }
        if (
          ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && (e.key === "y" || e.key === "Y")) ||
          ((e.ctrlKey || e.metaKey) && !e.altKey && e.shiftKey && (e.key === "z" || e.key === "Z"))
        ) {
          e.preventDefault();
          e.stopPropagation();
          focusTextarea();
          performRedo();
          return;
        }
      }

      if ((e.ctrlKey || e.metaKey || e.altKey) && (e.key === "k" || e.key === "K")) {
        e.preventDefault();
        e.stopPropagation();
        eraseLinesAfterCursor();
        return;
      }
      if (e.altKey && !e.ctrlKey && !e.metaKey) {
        if (enableTags && (e.key === "a" || e.key === "A")) {
          e.preventDefault();
          e.stopPropagation();
          insertTag("Acked-by");
        } else if (enableTags && (e.key === "r" || e.key === "R")) {
          e.preventDefault();
          e.stopPropagation();
          insertTag("Reviewed-by");
        } else if ((enableTags || enableSignedOffBy) && (e.key === "s" || e.key === "S")) {
          e.preventDefault();
          e.stopPropagation();
          insertTag("Signed-off-by");
        }
      }
    });
  }

  textarea.addEventListener("compositionstart", () => {
    isComposing = true;
  });
  textarea.addEventListener("compositionend", () => {
    isComposing = false;
    history.record(textarea.value, textarea.selectionStart ?? 0, textarea.selectionEnd ?? 0, "input", true);
    applyAutoWrapIfEnabled();
    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
  });

  textarea.addEventListener("paste", () => {
    history.breakGroup();
  });
  textarea.addEventListener("cut", () => {
    history.breakGroup();
  });

  textarea.addEventListener("keydown", (e) => {
    if ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && (e.key === "z" || e.key === "Z")) {
      e.preventDefault();
      e.stopPropagation();
      performUndo();
      return;
    }
    if (
      ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && (e.key === "y" || e.key === "Y")) ||
      ((e.ctrlKey || e.metaKey) && !e.altKey && e.shiftKey && (e.key === "z" || e.key === "Z"))
    ) {
      e.preventDefault();
      e.stopPropagation();
      performRedo();
      return;
    }

    if (e.key === "Tab") {
      e.preventDefault();
      const start = textarea.selectionStart ?? 0;
      const end = textarea.selectionEnd ?? start;
      const val = textarea.value || "";
      textarea.value = val.substring(0, start) + "\t" + val.substring(end);
      const newPos = start + 1;
      setSelection(newPos, newPos);
      history.record(textarea.value, newPos, newPos, "tab", true);
      updateCursorPos();
      updateUndoRedoUI();
      notifyChange();
    } else if (e.key === "Enter") {
      if (e.ctrlKey || e.metaKey) {
        if (typeof onCtrlEnter === "function") {
          e.preventDefault();
          onCtrlEnter();
        }
      } else if (!e.altKey) {
        history.breakGroup();
      }
    } else if ((e.ctrlKey || e.metaKey || e.altKey) && (e.key === "k" || e.key === "K")) {
      e.preventDefault();
      e.stopPropagation();
      eraseLinesAfterCursor();
    }
  });

  textarea.addEventListener("keyup", updateCursorPos);
  textarea.addEventListener("click", updateCursorPos);
  textarea.addEventListener("input", (e) => {
    if (isComposing) {
      updateCursorPos();
      return;
    }
    const isDelete = e?.inputType ? e.inputType.startsWith("delete") : false;
    const isPaste = e?.inputType === "insertFromPaste";
    history.record(
      textarea.value,
      textarea.selectionStart ?? 0,
      textarea.selectionEnd ?? 0,
      isDelete ? "delete" : "input",
      isPaste
    );

    if (
      !isDelete &&
      !isPaste &&
      (!e?.inputType || e.inputType === "insertText") &&
      textarea.selectionStart === textarea.selectionEnd
    ) {
      applyAutoWrapIfEnabled();
    }

    updateCursorPos();
    updateUndoRedoUI();
    notifyChange();
  });

  updateWrapToggleUI();
  updateCursorPos();
  updateUndoRedoUI();

  return {
    history,
    isAutoWrapEnabled: () => wrapEnabled,
    setAutoWrapEnabled: (next) => {
      wrapEnabled = Boolean(next);
      updateWrapToggleUI();
    },
    updateCursorPos,
    updateUndoRedoUI,
    insertTag,
    eraseLinesAfterCursor,
    insertSignature,
    fixSignatureDelimiter,
    performUndo,
    performRedo,
  };
}
