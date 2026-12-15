/**
 * Filter parser and matcher for Project UndineD message list.
 *
 * Supports search query syntax:
 *   from:developer (or from:me / from:alice,bob)
 *   to:list@vger.kernel.org (or to:me / to:alice,bob)
 *   cc:reviewer@example.com (or cc:me)
 *   recipient:me (aliases: to_cc:, to-cc:, tocc: — matches To or Cc)
 *   subject:kprobes
 *   before:2026/Sep
 *   after:2026/Jan
 *   tag:Red,Blue
 *   is:patch
 *   is:read / is:unread
 *   general keywords (matches subject, from, to, cc)
 *
 * Multiple tokens of the same prefix are combined with AND (e.g. to:alice to:bob),
 * while comma-separated values inside a token are combined with OR (e.g. to:alice,bob).
 */

const MONTHS = [
  "jan", "feb", "mar", "apr", "may", "jun",
  "jul", "aug", "sep", "oct", "nov", "dec"
];

export function parseFilterDate(dateStr, isBefore = true) {
  if (!dateStr || typeof dateStr !== "string") return null;
  const s = dateStr.trim();

  // 1. Regex for YYYY/Mon, YYYY/MM, YYYY-MM, or with day: YYYY/Mon/DD, YYYY-MM-DD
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
        // Specific day given
        const h = isBefore ? 23 : 0;
        const min = isBefore ? 59 : 0;
        const sec = isBefore ? 59 : 0;
        return Date.UTC(year, monIdx, day, h, min, sec);
      }
      // Month given without day
      if (isBefore) {
        // "before:2026/Sep" -> before Sep 1st 00:00:00 UTC
        return Date.UTC(year, monIdx, 1, 0, 0, 0);
      } else {
        // "after:2026/Sep" -> after Sep 1st 00:00:00 UTC
        return Date.UTC(year, monIdx, 1, 0, 0, 0);
      }
    }
  }

  // 2. Try standard Date parsing
  const d = new Date(s);
  if (!isNaN(d.getTime())) {
    return d.getTime();
  }

  return null;
}

export function tokenizeFilterQuery(queryStr) {
  if (!queryStr || typeof queryStr !== "string") return [];
  const tokens = [];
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

export function splitTagValues(valStr) {
  if (!valStr) return [];
  const results = [];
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

export function parseFilterQuery(queryStr) {
  if (!queryStr || !queryStr.trim()) return null;

  const rawTokens = tokenizeFilterQuery(queryStr.trim());
  const filter = {
    raw: queryStr.trim(),
    from: "",
    to: "",
    cc: "",
    recipient: "",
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
    isPatch: null, // true | false | null
    isRead: null,  // true | false | null
    terms: [],
  };

  for (const token of rawTokens) {
    const lower = token.toLowerCase();
    if (lower.startsWith("from:")) {
      const vals = splitTagValues(token.slice(5).trim());
      if (vals.length > 0) {
        filter.fromGroups.push(vals);
      }
    } else if (lower.startsWith("to:")) {
      const vals = splitTagValues(token.slice(3).trim());
      if (vals.length > 0) {
        filter.toGroups.push(vals);
      }
    } else if (lower.startsWith("cc:")) {
      const vals = splitTagValues(token.slice(3).trim());
      if (vals.length > 0) {
        filter.ccGroups.push(vals);
      }
    } else if (
      lower.startsWith("recipient:") ||
      lower.startsWith("to_cc:") ||
      lower.startsWith("to-cc:") ||
      lower.startsWith("tocc:")
    ) {
      const vals = splitTagValues(token.slice(token.indexOf(":") + 1).trim());
      if (vals.length > 0) {
        filter.recipientGroups.push(vals);
      }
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
      const parsedTags = splitTagValues(val);
      for (const t of parsedTags) {
        if (t && !filter.tags.includes(t)) {
          filter.tags.push(t);
        }
      }
    } else if (lower === "is:patch") {
      filter.isPatch = true;
    } else if (lower === "is:read") {
      filter.isRead = true;
    } else if (lower === "is:unread") {
      filter.isRead = false;
    } else {
      const cleanTerm = token.replace(/^["']|["']$/g, "");
      if (cleanTerm) {
        filter.terms.push(cleanTerm);
      }
    }
  }

  filter.from = formatAddressGroupsForInput(filter.fromGroups);
  filter.to = formatAddressGroupsForInput(filter.toGroups);
  filter.cc = formatAddressGroupsForInput(filter.ccGroups);
  filter.recipient = formatAddressGroupsForInput(filter.recipientGroups);

  return filter;
}

function quoteIfNeeded(val) {
  if (!val) return "";
  if (/[\s,]/.test(val)) {
    return `"${val.replace(/"/g, "")}"`;
  }
  return val;
}

export function formatAddressGroupsForInput(groups) {
  if (!Array.isArray(groups) || groups.length === 0) return "";
  return groups
    .map((group) =>
      group
        .map((item) => (/\s/.test(item) ? `"${item.replace(/"/g, "")}"` : item))
        .join(",")
    )
    .filter(Boolean)
    .join(" ");
}

export function parseStructuredAddressInput(inputStr) {
  if (!inputStr || typeof inputStr !== "string") return [];
  // Normalize spaces around commas outside quotes so "alice, bob" becomes one OR group.
  let normalized = "";
  let inQuotes = false;
  let quoteChar = "";
  for (let i = 0; i < inputStr.length; i++) {
    const ch = inputStr[i];
    if ((ch === '"' || ch === "'") && (!inQuotes || quoteChar === ch)) {
      inQuotes = !inQuotes;
      quoteChar = inQuotes ? ch : "";
      normalized += ch;
    } else if (ch === "," && !inQuotes) {
      normalized = normalized.replace(/\s+$/, "");
      normalized += ",";
      while (i + 1 < inputStr.length && /\s/.test(inputStr[i + 1])) {
        i++;
      }
    } else {
      normalized += ch;
    }
  }

  const tokens = tokenizeFilterQuery(normalized.trim());
  const groups = [];
  for (const tok of tokens) {
    const vals = splitTagValues(tok);
    if (vals.length > 0) {
      groups.push(vals);
    }
  }
  return groups;
}

function normalizeUserEmails(userEmails) {
  if (!Array.isArray(userEmails)) return [];
  const seen = new Set();
  const out = [];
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

function expandAddressCandidate(term, normalizedUserEmails) {
  const clean = String(term || "").trim().toLowerCase();
  if (!clean) return [];
  if (clean === "me" || clean === "self") {
    return normalizedUserEmails;
  }
  return [clean];
}

function matchesAddressGroups(haystackLower, groups, normalizedUserEmails) {
  if (!Array.isArray(groups) || groups.length === 0) return true;
  for (const orGroup of groups) {
    if (!Array.isArray(orGroup) || orGroup.length === 0) continue;
    const groupMatched = orGroup.some((term) => {
      const candidates = expandAddressCandidate(term, normalizedUserEmails);
      if (candidates.length === 0) return false;
      return candidates.some((cand) => haystackLower.includes(cand));
    });
    if (!groupMatched) {
      return false;
    }
  }
  return true;
}

export function matchMessageFilter(msg, filter, options = {}) {
  if (!filter) return true;

  const userEmails = normalizeUserEmails(options?.userEmails);

  const fromGroups = Array.isArray(filter.fromGroups) && filter.fromGroups.length > 0
    ? filter.fromGroups
    : (filter.from ? parseStructuredAddressInput(filter.from) : []);
  if (fromGroups.length > 0) {
    const fromText = `${msg.from_name || ""} ${msg.from_addr || ""}`.toLowerCase();
    if (!matchesAddressGroups(fromText, fromGroups, userEmails)) {
      return false;
    }
  }

  const toGroups = Array.isArray(filter.toGroups) && filter.toGroups.length > 0
    ? filter.toGroups
    : (filter.to ? parseStructuredAddressInput(filter.to) : []);
  if (toGroups.length > 0) {
    const toText = String(msg.to_addr || "").toLowerCase();
    if (!matchesAddressGroups(toText, toGroups, userEmails)) {
      return false;
    }
  }

  const ccGroups = Array.isArray(filter.ccGroups) && filter.ccGroups.length > 0
    ? filter.ccGroups
    : (filter.cc ? parseStructuredAddressInput(filter.cc) : []);
  if (ccGroups.length > 0) {
    const ccText = String(msg.cc_addr || "").toLowerCase();
    if (!matchesAddressGroups(ccText, ccGroups, userEmails)) {
      return false;
    }
  }

  const recipientGroups = Array.isArray(filter.recipientGroups) && filter.recipientGroups.length > 0
    ? filter.recipientGroups
    : (filter.recipient ? parseStructuredAddressInput(filter.recipient) : []);
  if (recipientGroups.length > 0) {
    const recipientText = `${msg.to_addr || ""} ${msg.cc_addr || ""}`.toLowerCase();
    if (!matchesAddressGroups(recipientText, recipientGroups, userEmails)) {
      return false;
    }
  }

  if (filter.subject) {
    const subj = String(msg.subject || "").toLowerCase();
    if (!subj.includes(filter.subject.toLowerCase())) {
      return false;
    }
  }

  const msgTime = (typeof msg.epoch_timestamp === "number" && msg.epoch_timestamp > 0)
    ? msg.epoch_timestamp * 1000
    : (msg.date ? new Date(msg.date).getTime() : 0);

  if (filter.before && msgTime) {
    if (msgTime >= filter.before) {
      return false;
    }
  }

  if (filter.after && msgTime) {
    if (msgTime <= filter.after) {
      return false;
    }
  }

  if (filter.tags && filter.tags.length > 0) {
    const attachedTags = Array.isArray(msg.tags) && msg.tags.length > 0
      ? msg.tags
      : ((msg.tag_key || msg.tag_name || msg.tag_color)
          ? [{ key: msg.tag_key || "", tag: msg.tag_name || "", color: msg.tag_color || "" }]
          : []);

    const hasTagMatch = filter.tags.some((t) => {
      const target = (t || "").trim().toLowerCase();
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

    if (!hasTagMatch) {
      return false;
    }
  }

  if (filter.isPatch !== null && filter.isPatch !== undefined) {
    const isP = Boolean(msg.is_patch);
    if (isP !== filter.isPatch) {
      return false;
    }
  }

  if (filter.isRead !== null && filter.isRead !== undefined) {
    if (Boolean(msg.is_read) !== filter.isRead) {
      return false;
    }
  }

  if (filter.terms && filter.terms.length > 0) {
    const combined = `${msg.subject || ""} ${msg.from_name || ""} ${msg.from_addr || ""} ${msg.to_addr || ""} ${msg.cc_addr || ""}`.toLowerCase();
    for (const term of filter.terms) {
      if (!combined.includes(term.toLowerCase())) {
        return false;
      }
    }
  }

  return true;
}

function appendAddressPrefixTokens(parts, prefix, valueOrGroups) {
  let groups = [];
  if (Array.isArray(valueOrGroups)) {
    groups = valueOrGroups;
  } else if (typeof valueOrGroups === "string" && valueOrGroups.trim()) {
    groups = parseStructuredAddressInput(valueOrGroups);
  }
  for (const group of groups) {
    if (!Array.isArray(group) || group.length === 0) continue;
    const formatted = group
      .map((item) => (typeof item === "string" ? item.trim() : ""))
      .filter(Boolean)
      .map((item) => quoteIfNeeded(item));
    if (formatted.length > 0) {
      parts.push(`${prefix}:${formatted.join(",")}`);
    }
  }
}

export function buildFilterQuery({
  from = "",
  to = "",
  cc = "",
  recipient = "",
  subject = "",
  before = "",
  after = "",
  tags = [],
  isPatch = false,
  isRead = "",
  terms = [],
}) {
  const parts = [];
  appendAddressPrefixTokens(parts, "from", from);
  appendAddressPrefixTokens(parts, "to", to);
  appendAddressPrefixTokens(parts, "cc", cc);
  appendAddressPrefixTokens(parts, "recipient", recipient);
  if (subject && subject.trim()) {
    const s = subject.trim();
    parts.push(`subject:${/\s/.test(s) ? `"${s.replace(/"/g, "")}"` : s}`);
  }
  if (before && before.trim()) {
    parts.push(`before:${before.trim()}`);
  }
  if (after && after.trim()) {
    parts.push(`after:${after.trim()}`);
  }
  if (Array.isArray(tags) && tags.length > 0) {
    const formatted = tags
      .map((t) => (typeof t === "string" ? t.trim() : ""))
      .filter(Boolean)
      .map((t) => (t.includes(" ") ? `"${t}"` : t));
    if (formatted.length > 0) {
      parts.push(`tag:${formatted.join(",")}`);
    }
  }
  if (isPatch) {
    parts.push("is:patch");
  }
  if (isRead === "read") {
    parts.push("is:read");
  } else if (isRead === "unread") {
    parts.push("is:unread");
  }
  if (Array.isArray(terms) && terms.length > 0) {
    for (const t of terms) {
      const clean = typeof t === "string" ? t.trim() : "";
      if (!clean) continue;
      parts.push(/\s/.test(clean) ? `"${clean.replace(/"/g, "")}"` : clean);
    }
  }
  return parts.join(" ");
}
