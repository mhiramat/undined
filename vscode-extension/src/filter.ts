/**
 * Filter query parser and matcher for Undine VS Code Thread Hierarchy view.
 * Mirrors the Web UI filter syntax:
 *   from:<addr> / to:<addr> / cc:<addr> / recipient:<addr> (aliases: to_cc:, to-cc:, tocc:)
 *   subject:<text> / before:<date> / after:<date> / tag:<color> / is:patch / is:read / is:unread
 *   Multi-token AND (e.g. to:alice to:bob), comma-separated OR (e.g. to:alice,bob),
 *   me/self expansion against configured user_emails, and free-text matching across
 *   subject, from, to, and cc.
 */

import { MessageSummary } from "./client/types";

const MONTHS = [
  "jan", "feb", "mar", "apr", "may", "jun",
  "jul", "aug", "sep", "oct", "nov", "dec",
];

export interface ParsedMessageFilter {
  raw: string;
  fromGroups: string[][];
  toGroups: string[][];
  ccGroups: string[][];
  recipientGroups: string[][];
  subject: string;
  before: number | null;
  after: number | null;
  beforeStr: string;
  afterStr: string;
  tags: string[];
  isPatch: boolean | null;
  isRead: boolean | null;
  terms: string[];
}

export interface FilterMatchOptions {
  userEmails?: string[];
}

export function parseFilterDate(dateStr: string, isBefore = true): number | null {
  if (!dateStr || typeof dateStr !== "string") return null;
  const s = dateStr.trim();

  const m = s.match(/^(\d{4})[\/\-](\w{3,9}|\d{1,2})(?:[\/\-](\d{1,2}))?$/i);
  if (m) {
    const year = parseInt(m[1], 10);
    const monStr = m[2].toLowerCase();
    const day = m[3] ? parseInt(m[3], 10) : null;

    let monIdx = -1;
    for (let i = 0; i < MONTHS.length; i++) {
      if (monStr.startsWith(MONTHS[i])) {
        monIdx = i;
        break;
      }
    }
    if (monIdx === -1 && /^\d+$/.test(monStr)) {
      monIdx = parseInt(monStr, 10) - 1;
    }

    if (monIdx >= 0 && monIdx <= 11) {
      if (day !== null) {
        const h = isBefore ? 23 : 0;
        const min = isBefore ? 59 : 0;
        const sec = isBefore ? 59 : 0;
        return Date.UTC(year, monIdx, day, h, min, sec);
      }
      return Date.UTC(year, monIdx, 1, 0, 0, 0);
    }
  }

  const d = new Date(s);
  if (!isNaN(d.getTime())) {
    return d.getTime();
  }
  return null;
}

export function tokenizeFilterQuery(queryStr: string): string[] {
  if (!queryStr || typeof queryStr !== "string") return [];
  const tokens: string[] = [];
  let current = "";
  let inQuotes = false;
  let quoteChar = "";

  for (let i = 0; i < queryStr.length; i++) {
    const ch = queryStr[i];
    if ((ch === '"' || ch === "'") && (!inQuotes || quoteChar === ch)) {
      inQuotes = !inQuotes;
      quoteChar = inQuotes ? ch : "";
      current += ch;
    } else if (/\s/.test(ch) && !inQuotes) {
      if (current.length > 0) {
        tokens.push(current);
        current = "";
      }
    } else {
      current += ch;
    }
  }
  if (current.length > 0) {
    tokens.push(current);
  }
  return tokens;
}

export function splitCommaValues(valStr: string): string[] {
  if (!valStr) return [];
  const results: string[] = [];
  let current = "";
  let inQuotes = false;
  let quoteChar = "";

  for (let i = 0; i < valStr.length; i++) {
    const ch = valStr[i];
    if ((ch === '"' || ch === "'") && (!inQuotes || quoteChar === ch)) {
      inQuotes = !inQuotes;
      quoteChar = inQuotes ? ch : "";
    } else if (ch === "," && !inQuotes) {
      const clean = current.trim().replace(/^["']|["']$/g, "").trim();
      if (clean) results.push(clean);
      current = "";
    } else {
      current += ch;
    }
  }
  const clean = current.trim().replace(/^["']|["']$/g, "").trim();
  if (clean) results.push(clean);
  return results;
}

export function parseFilterQuery(queryStr: string): ParsedMessageFilter | null {
  if (!queryStr || !queryStr.trim()) return null;

  const rawTokens = tokenizeFilterQuery(queryStr.trim());
  const filter: ParsedMessageFilter = {
    raw: queryStr.trim(),
    fromGroups: [],
    toGroups: [],
    ccGroups: [],
    recipientGroups: [],
    subject: "",
    before: null,
    after: null,
    beforeStr: "",
    afterStr: "",
    tags: [],
    isPatch: null,
    isRead: null,
    terms: [],
  };

  for (const token of rawTokens) {
    const lower = token.toLowerCase();
    if (lower.startsWith("from:")) {
      const vals = splitCommaValues(token.slice(5).trim());
      if (vals.length > 0) filter.fromGroups.push(vals);
    } else if (lower.startsWith("to:")) {
      const vals = splitCommaValues(token.slice(3).trim());
      if (vals.length > 0) filter.toGroups.push(vals);
    } else if (lower.startsWith("cc:")) {
      const vals = splitCommaValues(token.slice(3).trim());
      if (vals.length > 0) filter.ccGroups.push(vals);
    } else if (
      lower.startsWith("recipient:") ||
      lower.startsWith("to_cc:") ||
      lower.startsWith("to-cc:") ||
      lower.startsWith("tocc:")
    ) {
      const vals = splitCommaValues(token.slice(token.indexOf(":") + 1).trim());
      if (vals.length > 0) filter.recipientGroups.push(vals);
    } else if (lower.startsWith("subject:")) {
      filter.subject = token.slice(8).trim().replace(/^["']|["']$/g, "");
    } else if (lower.startsWith("before:") || lower.startsWith("until:")) {
      const val = token.slice(token.indexOf(":") + 1).trim().replace(/^["']|["']$/g, "");
      filter.beforeStr = val;
      filter.before = parseFilterDate(val, true);
    } else if (lower.startsWith("after:") || lower.startsWith("since:")) {
      const val = token.slice(token.indexOf(":") + 1).trim().replace(/^["']|["']$/g, "");
      filter.afterStr = val;
      filter.after = parseFilterDate(val, false);
    } else if (lower.startsWith("tag:") || lower.startsWith("tags:")) {
      const val = token.slice(token.indexOf(":") + 1).trim();
      for (const t of splitCommaValues(val)) {
        if (t && !filter.tags.includes(t)) filter.tags.push(t);
      }
    } else if (lower === "is:patch") {
      filter.isPatch = true;
    } else if (lower === "is:read") {
      filter.isRead = true;
    } else if (lower === "is:unread") {
      filter.isRead = false;
    } else {
      const cleanTerm = token.replace(/^["']|["']$/g, "");
      if (cleanTerm) filter.terms.push(cleanTerm);
    }
  }

  return filter;
}

function normalizeUserEmails(userEmails?: string[]): string[] {
  if (!Array.isArray(userEmails)) return [];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const e of userEmails) {
    if (typeof e !== "string") continue;
    const clean = e.trim().toLowerCase();
    if (clean && !seen.has(clean)) {
      seen.add(clean);
      out.push(clean);
    }
  }
  return out;
}

function expandAddressCandidate(term: string, userEmails: string[]): string[] {
  const clean = String(term || "").trim().toLowerCase();
  if (!clean) return [];
  if (clean === "me" || clean === "self") {
    return userEmails;
  }
  return [clean];
}

function matchesAddressGroups(haystackLower: string, groups: string[][], userEmails: string[]): boolean {
  if (groups.length === 0) return true;
  for (const orGroup of groups) {
    if (orGroup.length === 0) continue;
    const matched = orGroup.some((term) => {
      const candidates = expandAddressCandidate(term, userEmails);
      if (candidates.length === 0) return false;
      return candidates.some((cand) => haystackLower.includes(cand));
    });
    if (!matched) return false;
  }
  return true;
}

export function matchMessageFilter(
  msg: MessageSummary,
  filter: ParsedMessageFilter | null,
  options?: FilterMatchOptions
): boolean {
  if (!filter) return true;

  const userEmails = normalizeUserEmails(options?.userEmails);

  if (filter.fromGroups.length > 0) {
    const fromText = `${msg.from_name || ""} ${msg.from_addr || ""}`.toLowerCase();
    if (!matchesAddressGroups(fromText, filter.fromGroups, userEmails)) return false;
  }
  if (filter.toGroups.length > 0) {
    const toText = String(msg.to_addr || "").toLowerCase();
    if (!matchesAddressGroups(toText, filter.toGroups, userEmails)) return false;
  }
  if (filter.ccGroups.length > 0) {
    const ccText = String(msg.cc_addr || "").toLowerCase();
    if (!matchesAddressGroups(ccText, filter.ccGroups, userEmails)) return false;
  }
  if (filter.recipientGroups.length > 0) {
    const recipientText = `${msg.to_addr || ""} ${msg.cc_addr || ""}`.toLowerCase();
    if (!matchesAddressGroups(recipientText, filter.recipientGroups, userEmails)) return false;
  }

  if (filter.subject) {
    const subj = String(msg.subject || "").toLowerCase();
    if (!subj.includes(filter.subject.toLowerCase())) return false;
  }

  const msgTime =
    typeof msg.epoch_timestamp === "number" && msg.epoch_timestamp > 0
      ? msg.epoch_timestamp * 1000
      : msg.date
      ? new Date(msg.date).getTime()
      : 0;

  if (filter.before && msgTime && msgTime >= filter.before) return false;
  if (filter.after && msgTime && msgTime <= filter.after) return false;

  if (filter.tags.length > 0) {
    const attachedTags =
      Array.isArray(msg.tags) && msg.tags.length > 0
        ? msg.tags
        : msg.tag_key || msg.tag_name || msg.tag_color || msg.tag
        ? [{ key: msg.tag_key || "", tag: msg.tag_name || msg.tag || "", color: msg.tag_color || "" }]
        : [];

    const hasTagMatch = filter.tags.some((t) => {
      const target = t.trim().toLowerCase();
      if (!target) return false;
      if (target === "none" || target === "untagged") {
        return attachedTags.length === 0;
      }
      const targetBare = target.replace(/^\$/, "");
      return attachedTags.some((at) => {
        const k = String(at.key || "").toLowerCase();
        const n = String(at.tag || "").toLowerCase();
        const c = String(at.color || "").toLowerCase();
        return (
          (k && (k === target || k.replace(/^\$/, "") === targetBare)) ||
          (n && n === target) ||
          (c && c === target)
        );
      });
    });
    if (!hasTagMatch) return false;
  }

  if (filter.isPatch !== null && Boolean(msg.is_patch) !== filter.isPatch) return false;
  if (filter.isRead !== null && Boolean(msg.is_read) !== filter.isRead) return false;

  if (filter.terms.length > 0) {
    const combined = `${msg.subject || ""} ${msg.from_name || ""} ${msg.from_addr || ""} ${msg.to_addr || ""} ${msg.cc_addr || ""}`.toLowerCase();
    for (const term of filter.terms) {
      if (!combined.includes(term.toLowerCase())) return false;
    }
  }

  return true;
}
