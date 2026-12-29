/**
 * SeriesWorkspace: Human-controlled Patch Series Review & Send Workspace (#series/{series_id}).
 * Enforces explicit human confirmation before any SMTP transmission and drives live progress via SSE.
 */

import {
  cancelSeriesSend,
  deleteSeries,
  fetchFolders,
  fetchMessages,
  fetchSeriesDetail,
  fetchSeriesList,
  getCachedTranslation,
  getInFlightTranslation,
  invalidateMessageDetailCache,
  invalidateTranslationCache,
  openEditor,
  sendSeries,
  testSendSeriesSelf,
  translateMessage,
  updateSeriesHeaders,
  updateSeriesItem,
} from "../api.js";
import { escapeAttr, linkifyUrls } from "../linkify.js";
import { setupAddressAutocomplete } from "../addressAutocomplete.js";
import { attachPlainTextEditor, renderEditorToolbarHtml } from "../editorCore.js";
import { store } from "../store.js";

function showToast(message, type = "info") {
  const container = document.getElementById("toast-container");
  if (!container) return;
  const toast = document.createElement("div");
  toast.className = `toast ${type}`;
  toast.innerText = message;
  container.appendChild(toast);
  setTimeout(() => toast.remove(), 4500);
}

function escapeHtml(str) {
  if (!str) return "";
  return String(str).replace(/[&<>"']/g, (m) => ({
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;",
  }[m]));
}

function parseAddressCSV(raw) {
  if (!raw) return [];
  return String(raw)
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean);
}

function formatStatusPill(status, sentCount, totalCount) {
  switch (status) {
    case "sending":
      return `<span class="series-status-pill sending"><span class="spinner-hourglass" aria-hidden="true">⏳</span> Sending ${sentCount}/${totalCount}</span>`;
    case "test-sending":
      return `<span class="series-status-pill sending"><span class="spinner-hourglass" aria-hidden="true">⏳</span> Sending Test…</span>`;
    case "paused":
      return `<span class="series-status-pill paused">Paused ${sentCount}/${totalCount}</span>`;
    case "failed":
      return `<span class="series-status-pill failed">Failed (${sentCount}/${totalCount})</span>`;
    case "sent":
      return `<span class="series-status-pill sent">Sent ✓</span>`;
    default:
      return `<span class="series-status-pill draft">Draft</span>`;
  }
}

function formatItemBadge(status, isEdited) {
  if (status === "sent") return `<span class="series-item-badge sent">Sent ✓</span>`;
  if (status === "sending") return `<span class="series-item-badge sending"><span class="spinner-hourglass" aria-hidden="true">⏳</span> Sending…</span>`;
  if (status === "failed") return `<span class="series-item-badge failed">Failed ✗</span>`;
  if (isEdited) return `<span class="series-item-badge edited">Edited</span>`;
  return `<span class="series-item-badge draft">Draft</span>`;
}

export function isBlockingWarning(w) {
  return Boolean(w && (w.blocking === true || w.code === "missing_signed_off_by"));
}

function isUnifiedFileHeaderPair(lines, idx, strictPaths) {
  if (idx + 1 >= lines.length) return false;
  const oldHdr = lines[idx];
  const newHdr = lines[idx + 1];
  if (strictPaths) {
    return (
      (oldHdr.startsWith("--- a/") || oldHdr.startsWith("--- /dev/null")) &&
      (newHdr.startsWith("+++ b/") || newHdr.startsWith("+++ /dev/null"))
    );
  }
  return oldHdr.startsWith("--- ") && newHdr.startsWith("+++ ");
}

function hasDiffOrHunkHeaderAfter(lines, idx) {
  for (let j = idx + 1; j < lines.length; j++) {
    const next = lines[j];
    if (next.startsWith("diff --git ") || /^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@/.test(next) || isUnifiedFileHeaderPair(lines, j, true)) {
      return true;
    }
  }
  return false;
}

export function renderDiffPreviewHtml(body) {
  const normalized = String(body || "").replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const lines = normalized.split("\n");
  const hunkRe = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@/;
  let inDiff = false;
  let inHunk = false;
  let inTrailingSignature = false;
  let expectedOld = 0;
  let expectedNew = 0;
  let actualOld = 0;
  let actualNew = 0;
  let expectingPlusFileHdr = false;

  return lines
    .map((line, i) => {
      if (inTrailingSignature) {
        return `<div class="series-diff-line">${escapeHtml(line) || " "}</div>`;
      }
      if (line.startsWith("diff --git ")) {
        inDiff = true;
        inHunk = false;
        expectingPlusFileHdr = false;
        return `<div class="series-diff-line">${escapeHtml(line) || " "}</div>`;
      }
      if (!inDiff && isUnifiedFileHeaderPair(lines, i, false)) {
        inDiff = true;
        inHunk = false;
        expectingPlusFileHdr = true;
        return `<div class="series-diff-line diff-file-hdr">${escapeHtml(line) || " "}</div>`;
      }
      let cls = "series-diff-line";
      if (inDiff) {
        const m = line.match(hunkRe);
        const hunkSatisfied = !inHunk || (actualOld >= expectedOld && actualNew >= expectedNew);
        const isSigStart = line.startsWith("-- ") || (line === "--" && i + 1 < lines.length);
        if (m) {
          expectedOld = m[2] != null ? parseInt(m[2], 10) : 1;
          expectedNew = m[4] != null ? parseInt(m[4], 10) : 1;
          actualOld = 0;
          actualNew = 0;
          inHunk = true;
          expectingPlusFileHdr = false;
          cls += " diff-hunk-hdr";
        } else if (hunkSatisfied && isSigStart && !hasDiffOrHunkHeaderAfter(lines, i)) {
          inHunk = false;
          inDiff = false;
          inTrailingSignature = true;
        } else if (expectingPlusFileHdr && line.startsWith("+++ ")) {
          inHunk = false;
          expectingPlusFileHdr = false;
          cls += " diff-file-hdr";
        } else if (isUnifiedFileHeaderPair(lines, i, inHunk && !hunkSatisfied)) {
          inHunk = false;
          expectingPlusFileHdr = true;
          cls += " diff-file-hdr";
        } else if (inHunk) {
          if (line.startsWith("\\ No newline at end of file")) {
            // marker line, does not advance old/new hunk counts
          } else if (line === "" && actualOld >= expectedOld && actualNew >= expectedNew) {
            inHunk = false;
          } else if (line.startsWith("+")) {
            actualNew++;
            cls += " diff-add";
          } else if (line.startsWith("-")) {
            actualOld++;
            cls += " diff-del";
          } else if (line.startsWith(" ") || line === "") {
            actualOld++;
            actualNew++;
          } else {
            inHunk = false;
          }
        } else if (line.startsWith("+++") || line.startsWith("---")) {
          cls += " diff-file-hdr";
        }
      }
      return `<div class="${cls}">${escapeHtml(line) || " "}</div>`;
    })
    .join("");
}

function renderTranslatedLinesHtml(text) {
  if (!text) return "";
  const lines = String(text).split("\n");
  return lines
    .map((line) => {
      const match = line.match(/^((?:>\s*)+)(.*)$/);
      if (match) {
        const rawPrefix = match[1];
        const depth = (rawPrefix.match(/>/g) || []).length;
        const depthClass = `translated-quote-depth-${Math.min(depth, 4)}`;
        return `<div class="translated-line translated-quote-line ${depthClass}" data-quote-depth="${depth}">${linkifyUrls(line)}</div>`;
      }
      if (line.trim() === "") {
        return `<div class="translated-line translated-blank-line">&nbsp;</div>`;
      }
      return `<div class="translated-line">${linkifyUrls(line)}</div>`;
    })
    .join("");
}

function resolveItemTranslateTarget(item) {
  if (!item) return null;
  if (item.status === "sent" && item.rfc_message_id) {
    return item.rfc_message_id;
  }
  return item.draft_msg_id || item.rfc_message_id || null;
}

function itemHasPatchDiff(item) {
  if (!item || item.is_cover_letter) return false;
  return String(item.body || "").includes("diff --git ");
}

function buildSeriesTranslatedBoxHtml(translationState, isPatchDiff, targetLangLabel) {
  if (!translationState?.isTranslated || !translationState?.data) {
    return "";
  }
  const d = translationState.data;
  const isShowingFormatted = translationState.displayMode === "formatted";
  const langBadge = (d.target_lang || targetLangLabel || "JA").toUpperCase();
  const modelBadge = d.model ? `<span class="translated-model-badge">${escapeHtml(d.model)}</span>` : "";
  const subjectHtml = d.translated_subject && !isShowingFormatted
    ? `<div class="viewer-translated-subject"><strong>Subject:</strong> ${linkifyUrls(d.translated_subject)}</div>`
    : "";

  const bodyTextToUse = isPatchDiff
    ? (isShowingFormatted ? (d.formatted_preamble || d.formatted_body) : (d.translated_preamble || d.translated_body))
    : (isShowingFormatted ? d.formatted_body : d.translated_body);

  const titleLabel = isPatchDiff
    ? (isShowingFormatted ? "📐 Reflowed Patch Description (English)" : `🌐 Translated Patch Description (${escapeHtml(langBadge)})`)
    : (isShowingFormatted ? "📐 Reflowed Email (Unwrapped English)" : `🌐 Translated Email (${escapeHtml(langBadge)})`);

  return `
    <div class="viewer-translated-box" id="series-translated-box">
      <div class="viewer-translated-header">
        <div class="viewer-translated-title">
          <span>${titleLabel}</span>
          ${modelBadge}
        </div>
        <div class="viewer-translated-actions">
          <button type="button" class="action-btn btn-xs" id="btn-series-toggle-translated-source" title="Switch between translated text and unwrapped English sentences">
            ${isShowingFormatted ? `🌐 Show ${escapeHtml(langBadge)} Translation` : "📐 Show Reflowed English"}
          </button>
          <button type="button" class="action-btn btn-xs" id="btn-series-close-translation" title="Hide translation and return to original message">
            ✕ Original
          </button>
        </div>
      </div>
      ${subjectHtml}
      <div class="viewer-translated-body" id="series-translated-body">${renderTranslatedLinesHtml(bodyTextToUse)}</div>
    </div>
  `;
}

export async function renderSeriesWorkspace(container, seriesId, stateRef = {}) {
  if (!container || !seriesId) return;

  const loadSeq = (stateRef.loadSeq || 0) + 1;
  stateRef.loadSeq = loadSeq;

  const isSameSeriesRendered =
    stateRef.currentSeriesId === seriesId &&
    typeof container.innerHTML === "string" &&
    container.innerHTML.includes(`data-series-id="${escapeHtml(seriesId)}"`);

  if (!isSameSeriesRendered) {
    container.innerHTML = `<div style="padding: 24px; color: var(--text-muted);">Loading patch series ${escapeHtml(seriesId)}…</div>`;
  }

  let detail;
  try {
    detail = await fetchSeriesDetail(seriesId);
  } catch (err) {
    if (stateRef.loadSeq !== loadSeq || store.getState().selectedSeriesId !== seriesId) return;
    const progress = store.getState().seriesProgress?.[seriesId];
    if (progress && progress.seq_index == null && progress.status === "sent") {
      store.selectSeries(null);
      return;
    }
    container.innerHTML = `<div style="padding: 24px; color: var(--accent-red);">Failed to load patch series: ${escapeHtml(err.message)}</div>`;
    return;
  }

  if (stateRef.loadSeq !== loadSeq || store.getState().selectedSeriesId !== seriesId) {
    return;
  }
  const isSwitchingSeries = Boolean(stateRef.currentSeriesId && stateRef.currentSeriesId !== seriesId);
  if (isSwitchingSeries) {
    stateRef.selectedSeqIndex = null;
    stateRef.editMode = false;
    stateRef.editedIndices = new Set();
    stateRef.blockerBannerExpanded = false;
    stateRef.patchListScrollTop = 0;
    stateRef.patchListScrollLeft = 0;
  }
  stateRef.currentSeriesId = seriesId;
  if (!detail.is_sending_now && detail.status !== "sending") {
    if (stateRef.pausingSeriesId === seriesId) {
      stateRef.pausingSeriesId = null;
    }
  }
  const serverSending = Boolean(detail.is_sending_now || detail.status === "sending");
  const localBusy =
    stateRef.testSendingSeriesId === seriesId || stateRef.startingSendSeriesId === seriesId;
  store.setSeriesBusy(seriesId, serverSending || localBusy);

  let selectedSeqIndex =
    stateRef.selectedSeqIndex != null && detail.items.some((it) => it.seq_index === stateRef.selectedSeqIndex)
      ? stateRef.selectedSeqIndex
      : (detail.items[0]?.seq_index ?? 0);
  let editMode = Boolean(stateRef.editMode);
  const editedIndices = stateRef.editedIndices || new Set();
  const translationStates = stateRef.translationStates || new Map();
  const attachedFlights = stateRef.attachedFlights || new WeakSet();

  function getItemTranslationKey(item) {
    return item ? `${detail.series_id}:${item.seq_index}` : "";
  }

  function getItemTranslationState(item) {
    const key = getItemTranslationKey(item);
    if (!key) {
      return { isTranslated: false, displayMode: "translated", data: null };
    }
    const targetId = resolveItemTranslateTarget(item);
    const cached = targetId ? getCachedTranslation(targetId) : null;
    if (!translationStates.has(key)) {
      translationStates.set(key, {
        isTranslated: false,
        displayMode: "translated",
        data: cached,
      });
    } else if (cached && !translationStates.get(key).data) {
      translationStates.get(key).data = cached;
    }
    return translationStates.get(key);
  }

  function attachTranslationFlight(flightPromise, item) {
    if (!flightPromise || !item || attachedFlights.has(flightPromise)) return;
    attachedFlights.add(flightPromise);
    const tState = getItemTranslationState(item);
    const itemSeq = item.seq_index;
    flightPromise
      .then((res) => {
        tState.data = res;
        tState.isTranslated = true;
        tState.displayMode = "translated";
        if (store.getState().selectedSeriesId === detail.series_id && selectedSeqIndex === itemSeq) {
          renderWorkspace();
        }
      })
      .catch((err) => {
        tState.isTranslated = false;
        showToast(`Translation failed: ${err.message}`, "error");
        if (store.getState().selectedSeriesId === detail.series_id && selectedSeqIndex === itemSeq) {
          renderWorkspace();
        }
      });
  }

  function renderWorkspace() {
    const isSameSeriesDom =
      typeof container.innerHTML === "string" &&
      container.innerHTML.includes(`data-series-id="${escapeHtml(detail.series_id)}"`);
    const prevPatchList = isSameSeriesDom ? container.querySelector("#series-patch-list") : null;
    if (prevPatchList) {
      if (typeof prevPatchList.scrollTop === "number") {
        stateRef.patchListScrollTop = prevPatchList.scrollTop;
      }
      if (typeof prevPatchList.scrollLeft === "number") {
        stateRef.patchListScrollLeft = prevPatchList.scrollLeft;
      }
    }

    stateRef.selectedSeqIndex = selectedSeqIndex;
    stateRef.editMode = editMode;
    stateRef.editedIndices = editedIndices;
    stateRef.translationStates = translationStates;
    stateRef.attachedFlights = attachedFlights;

    const items = detail.items || [];
    const totalCount = detail.total_count ?? items.length;
    const sentCount = detail.sent_count ?? items.filter((it) => it.status === "sent").length;
    const remainingCount = Math.max(0, totalCount - sentCount);
    const isStartingSend = stateRef.startingSendSeriesId === detail.series_id;
    const isTestSending = stateRef.testSendingSeriesId === detail.series_id;
    const isSending = Boolean(detail.is_sending_now || detail.status === "sending" || isStartingSend);
    const isBusy = isSending || isTestSending;
    const isPausing = stateRef.pausingSeriesId === detail.series_id;
    if (isBusy && editMode) {
      editMode = false;
      stateRef.editMode = false;
    }
    const isSentAll = remainingCount === 0 && totalCount > 0;
    const activeItem = items.find((it) => it.seq_index === selectedSeqIndex) || items[0] || null;
    const warnings = Array.isArray(detail.warnings) ? detail.warnings : [];
    const sentSeqSet = new Set(items.filter((it) => it.status === "sent").map((it) => it.seq_index));
    const seriesBlockers = warnings.filter((w) => isBlockingWarning(w) && !sentSeqSet.has(w.seq_index));
    const hasSeriesBlockers = seriesBlockers.length > 0;
    const activeItemWarnings = activeItem
      ? warnings.filter((w) => w.seq_index === activeItem.seq_index)
      : [];
    const activeItemBlockers = activeItemWarnings.filter((w) => isBlockingWarning(w));
    const activeItemNonBlockingWarnings = activeItemWarnings.filter((w) => !isBlockingWarning(w));
    const displayedBlockers = activeItemBlockers.length > 0 ? activeItemBlockers : seriesBlockers;
    const sendBtnTitle = hasSeriesBlockers
      ? `Blocked until fixed: ${seriesBlockers.map((w) => w.message).join(" ")}`
      : "";

    const primarySendLabel =
      detail.status === "paused" || detail.status === "failed"
        ? `▶ Resume Remaining (${remainingCount}/${totalCount})…`
        : `🚀 Send Series (${remainingCount} emails)…`;

    const effectiveStatus = isTestSending ? "test-sending" : (isSending ? "sending" : detail.status);
    const drawerStatusClass = isBusy ? "sending" : escapeHtml(detail.status);
    const pct = totalCount > 0 ? Math.round((sentCount / totalCount) * 100) : 0;
    const showProgressDrawer = isBusy || detail.status === "paused" || detail.status === "failed" || detail.status === "sent";
    const failedItem = items.find((it) => it.status === "failed");

    const cfg = store.getConfig();
    const hasExternalEditor = Boolean(cfg?.has_external_editor);
    const translateCfg = cfg?.translate;
    const isTranslateEnabled = Boolean(translateCfg && translateCfg.enabled === true);
    const targetLangLabel = ((translateCfg && translateCfg.target_lang) || "ja").toUpperCase();
    const activeTranslateTarget = resolveItemTranslateTarget(activeItem);
    const activeTranslationState = getItemTranslationState(activeItem);
    const activeInFlight = activeTranslateTarget ? getInFlightTranslation(activeTranslateTarget) : null;
    if (activeInFlight) {
      attachTranslationFlight(activeInFlight, activeItem);
    }
    const isTranslatingNow = Boolean(activeInFlight);
    const showTranslated = Boolean(
      isTranslateEnabled && !editMode && activeTranslationState.isTranslated && activeTranslationState.data
    );
    const activeHasPatchDiff = itemHasPatchDiff(activeItem);
    const translateBtnLabel = isTranslatingNow
      ? "⏳ Translating..."
      : (showTranslated ? "🌐 Original" : `🌐 Translate (${escapeHtml(targetLangLabel)})`);
    const translateBtnTitle = showTranslated
      ? "Hide translation and show original email"
      : `Format 80-column wrapped lines and translate message (${targetLangLabel})`;
    const translatedBoxHtml = showTranslated
      ? buildSeriesTranslatedBoxHtml(activeTranslationState, activeHasPatchDiff, targetLangLabel)
      : "";
    const previewBodyHtml = showTranslated
      ? (activeHasPatchDiff
          ? `${translatedBoxHtml}${renderDiffPreviewHtml(activeItem.body || "")}`
          : translatedBoxHtml)
      : renderDiffPreviewHtml(activeItem?.body || "");

    container.innerHTML = `
      <div class="series-workspace" id="series-workspace" data-series-id="${escapeHtml(detail.series_id)}">
        <div class="series-header-bar">
          <div class="series-title-row">
            <div class="series-title-left">
              ${isBusy ? `<span class="series-icon spinner-hourglass" aria-hidden="true">⏳</span>` : `<span class="series-icon">📦</span>`}
              <strong>${escapeHtml(detail.series_key)}</strong>
              <span class="series-version-badge">v${escapeHtml(detail.version || 1)} · ${totalCount} msgs</span>
              ${detail.branch ? `<span class="series-branch-badge">${escapeHtml(detail.branch)}</span>` : ""}
              ${formatStatusPill(effectiveStatus, sentCount, totalCount)}
            </div>
            <div class="series-actions-right">
              <button type="button" class="action-btn" id="btn-series-test-self" ${isBusy ? "disabled" : ""} title="Send test copy only to ${escapeHtml(detail.from_email)}">
                ${isTestSending ? `<span class="spinner-hourglass" aria-hidden="true">⏳</span> Sending Test…` : "🧪 Send Test to Self"}
              </button>
              <button type="button" class="action-btn primary" id="btn-series-send" ${isBusy || isSentAll || hasSeriesBlockers ? "disabled" : ""}${sendBtnTitle ? ` title="${escapeAttr(sendBtnTitle)}"` : ""}>
                ${isSending ? `<span class="spinner-hourglass" aria-hidden="true">⏳</span> Sending (${sentCount}/${totalCount})…` : escapeHtml(primarySendLabel)}
              </button>
              <button type="button" class="action-btn danger" id="btn-series-discard" ${isBusy ? "disabled" : ""}>
                🗑️ Discard Series
              </button>
            </div>
          </div>

          <div class="series-shared-headers">
            <label class="series-field">
              <span>To:</span>
              <div class="composer-input-wrapper">
                <input type="text" id="series-to-input" value="${escapeHtml((detail.to_addrs || []).join(", "))}" autocomplete="off" ${isBusy ? "disabled" : ""} />
                <div class="composer-autocomplete-dropdown" id="series-to-autocomplete" style="display: none;"></div>
              </div>
            </label>
            <label class="series-field">
              <span>Cc:</span>
              <div class="composer-input-wrapper">
                <input type="text" id="series-cc-input" value="${escapeHtml((detail.cc_addrs || []).join(", "))}" autocomplete="off" ${isBusy ? "disabled" : ""} />
                <div class="composer-autocomplete-dropdown" id="series-cc-autocomplete" style="display: none;"></div>
              </div>
            </label>
            <div class="series-field-row">
              <label class="series-field" style="flex: 1;">
                <span>In-Reply-To:</span>
                <input type="text" id="series-in-reply-to-input" value="${escapeHtml(detail.in_reply_to || "")}" placeholder="<optional-parent@kernel.org>" ${isBusy ? "disabled" : ""} />
              </label>
              <label class="series-field series-delay-field">
                <span>Delay:</span>
                <select id="series-delay-select" ${isBusy ? "disabled" : ""}>
                  <option value="1" ${Number(detail.send_delay_sec) === 1 ? "selected" : ""}>1s</option>
                  <option value="2" ${Number(detail.send_delay_sec || 2) === 2 ? "selected" : ""}>2s</option>
                  <option value="5" ${Number(detail.send_delay_sec) === 5 ? "selected" : ""}>5s</option>
                </select>
              </label>
              <button type="button" class="action-btn" id="btn-series-save-headers" ${isBusy ? "disabled" : ""}>
                💾 Save Headers
              </button>
            </div>
          </div>
        </div>

        ${showProgressDrawer ? `
          <div class="series-progress-drawer status-${drawerStatusClass}" id="series-progress-drawer">
            <div class="series-progress-top">
              <div class="series-progress-text">
                <strong>Delivery Status:</strong> ${formatStatusPill(effectiveStatus, sentCount, totalCount)}
                ${isTestSending
                  ? `<span>Sending [TEST] copy of ${totalCount} email(s) to ${escapeHtml(detail.from_email)}…</span>`
                  : `<span>(${sentCount} of ${totalCount} transmitted)</span>`}
                ${!isBusy && failedItem?.error_message ? `<span class="series-error-detail">— ${escapeHtml(failedItem.error_message)}</span>` : ""}
              </div>
              ${isSending ? `
                <button type="button" class="action-btn danger" id="btn-series-pause" ${isPausing ? "disabled" : ""}>
                  ${isPausing ? `<span class="spinner-hourglass" aria-hidden="true">⏳</span> Pausing…` : "⏸ Pause / Cancel"}
                </button>
              ` : ""}
            </div>
            <div class="series-progress-bar-track">
              <div class="series-progress-bar-fill ${isTestSending ? "indeterminate" : ""}" style="width: ${isTestSending ? 100 : pct}%;"></div>
            </div>
          </div>
        ` : ""}

        <div class="series-body-split">
          <div class="series-patch-list" id="series-patch-list">
            ${items.map((it) => {
              const isSelected = activeItem && it.seq_index === activeItem.seq_index;
              const extraRcptCount = (it.extra_to?.length || 0) + (it.extra_cc?.length || 0);
              const itemHasBlocker = !sentSeqSet.has(it.seq_index) && warnings.some((w) => w.seq_index === it.seq_index && isBlockingWarning(w));
              return `
                <button type="button" class="series-patch-item ${isSelected ? "active" : ""} ${itemHasBlocker ? "has-blocker" : ""}" data-seq-index="${it.seq_index}">
                  <div class="series-patch-item-top">
                    <span class="series-patch-seq">${it.is_cover_letter ? "0 (Cover)" : `#${it.seq_index}`}${itemHasBlocker ? ` <span class="series-blocker-badge" title="Blocking issue must be fixed before sending">⛔</span>` : ""}</span>
                    ${formatItemBadge(it.status, editedIndices.has(it.seq_index))}
                  </div>
                  <div class="series-patch-subject">${escapeHtml(it.subject)}</div>
                  ${extraRcptCount > 0 ? `<div class="series-patch-extra">+${extraRcptCount} extra rcpt</div>` : ""}
                </button>
              `;
            }).join("")}
          </div>

          <div class="series-inspector-pane" id="series-inspector-pane">
            ${activeItem ? `
              <div class="series-inspector-toolbar">
                <div class="series-inspector-title">
                  <strong>${escapeHtml(activeItem.subject)}</strong>
                  ${activeItem.commit_sha ? `<span class="series-sha-badge">${escapeHtml(activeItem.commit_sha.slice(0, 12))}</span>` : ""}
                </div>
                <div class="series-inspector-controls">
                  <button type="button" class="action-btn ${!editMode ? "primary" : ""}" id="btn-series-mode-preview" ${isBusy ? "disabled" : ""}>📄 Diff View</button>
                  <button type="button" class="action-btn ${editMode ? "primary" : ""}" id="btn-series-mode-edit" ${activeItem.status === "sent" || isBusy ? "disabled" : ""}>✏️ Edit Plain Text</button>
                  ${isTranslateEnabled ? `
                    <button type="button" class="action-btn ${showTranslated ? "active" : ""}" id="btn-series-translate" ${isTranslatingNow || isBusy ? "disabled" : ""} title="${escapeAttr(translateBtnTitle)}">${translateBtnLabel}</button>
                  ` : ""}
                  ${hasExternalEditor && activeItem.draft_msg_id && activeItem.status !== "sent" ? `
                    <button type="button" class="action-btn" id="btn-series-ext-editor" ${isBusy ? "disabled" : ""} title="Open in external $EDITOR">🖥️ $EDITOR</button>
                  ` : ""}
                </div>
              </div>

              ${displayedBlockers.length > 0 ? `
                <details class="series-blocker-banner" id="series-blocker-banner" role="alert"${stateRef.blockerBannerExpanded ? " open" : ""}>
                  <summary class="series-blocker-summary">
                    <strong>⛔ ${activeItemBlockers.length > 0 ? "Blocker (must fix before sending)" : "Series Blocker (must fix before sending)"} (${displayedBlockers.length})</strong>
                  </summary>
                  <ul>
                    ${displayedBlockers.map((w) => `<li>${escapeHtml(w.message)}</li>`).join("")}
                  </ul>
                </details>
              ` : ""}

              ${activeItemNonBlockingWarnings.length > 0 ? `
                <div class="series-warning-banner" id="series-warning-banner">
                  <strong>⚠️ Diff / Patch Warnings (non-blocking):</strong>
                  <ul>
                    ${activeItemNonBlockingWarnings.map((w) => `<li>${escapeHtml(w.message)}</li>`).join("")}
                  </ul>
                </div>
              ` : ""}

              ${editMode && activeItem.status !== "sent" ? `
                <div class="series-editor-form" id="series-editor-form">
                  <label class="series-field">
                    <span>Subject:</span>
                    <input type="text" id="series-item-subject-input" value="${escapeHtml(activeItem.subject)}" />
                  </label>
                  <div class="series-field-row">
                    <label class="series-field" style="flex: 1;">
                      <span>Extra To:</span>
                      <div class="composer-input-wrapper">
                        <input type="text" id="series-item-extra-to" value="${escapeHtml((activeItem.extra_to || []).join(", "))}" autocomplete="off" />
                        <div class="composer-autocomplete-dropdown" id="series-item-extra-to-autocomplete" style="display: none;"></div>
                      </div>
                    </label>
                    <label class="series-field" style="flex: 1;">
                      <span>Extra Cc:</span>
                      <div class="composer-input-wrapper">
                        <input type="text" id="series-item-extra-cc" value="${escapeHtml((activeItem.extra_cc || []).join(", "))}" autocomplete="off" />
                        <div class="composer-autocomplete-dropdown" id="series-item-extra-cc-autocomplete" style="display: none;"></div>
                      </div>
                    </label>
                  </div>
                  ${renderEditorToolbarHtml({
                    ids: {
                      signedOffBy: "btn-series-insert-signed-off-by",
                      erase: "btn-series-erase-after-cursor",
                      signature: "btn-series-insert-signature",
                      wrapToggle: "btn-series-wrap-toggle",
                      undo: "btn-series-undo",
                      redo: "btn-series-redo",
                    },
                    showTags: false,
                    showSignedOffBy: true,
                    showAttach: false,
                    autoWrapEnabled: stateRef.autoWrapEnabled !== false,
                  })}
                  <textarea id="series-item-body-textarea" class="series-plain-textarea" spellcheck="false">${escapeHtml(activeItem.body || "")}</textarea>
                  <div class="series-editor-footer">
                    <div class="series-editor-status">
                      <span class="composer-pos-indicator" id="series-cursor-pos">Ln 1, Col 1</span>
                      <span class="composer-sep">·</span>
                      <span class="composer-tab-indicator">Tab Size: 8</span>
                      <span class="composer-sep">·</span>
                      <span class="series-editor-hint">Strict 8-bit UTF-8 · Diff hunks preserved · Alt+S: Signed-off-by · Ctrl+Z/Y: Undo/Redo · Ctrl+K: Erase · Ctrl+Enter: Save</span>
                    </div>
                    <button type="button" class="action-btn primary" id="btn-series-save-item">💾 Save Item</button>
                  </div>
                </div>
              ` : `
                <div class="series-diff-preview" id="series-diff-preview">${previewBodyHtml}</div>
              `}
            ` : `<div style="padding: 24px; color: var(--text-muted);">No items in this series.</div>`}
          </div>
        </div>
      </div>
    `;

    function isItemEditDirty() {
      if (!editMode || !activeItem) return false;
      const subjEl = container.querySelector("#series-item-subject-input");
      const extraToEl = container.querySelector("#series-item-extra-to");
      const extraCcEl = container.querySelector("#series-item-extra-cc");
      const bodyEl = container.querySelector("#series-item-body-textarea");
      if (!bodyEl) return false;
      const origSubj = String(activeItem.subject || "");
      const origExtraTo = (activeItem.extra_to || []).join(", ");
      const origExtraCc = (activeItem.extra_cc || []).join(", ");
      const origBody = String(activeItem.body || "");
      return (
        (subjEl ? subjEl.value : origSubj) !== origSubj ||
        (extraToEl ? extraToEl.value : origExtraTo) !== origExtraTo ||
        (extraCcEl ? extraCcEl.value : origExtraCc) !== origExtraCc ||
        bodyEl.value !== origBody
      );
    }

    function confirmDiscardItemEdits() {
      if (!isItemEditDirty()) return true;
      if (typeof confirm !== "function") return true;
      return confirm("You have unsaved changes to this item. Discard changes?");
    }

    // Wire address autocomplete on shared headers
    setupAddressAutocomplete(
      container.querySelector("#series-to-input"),
      container.querySelector("#series-to-autocomplete")
    );
    setupAddressAutocomplete(
      container.querySelector("#series-cc-input"),
      container.querySelector("#series-cc-autocomplete")
    );

    // Restore & track series patch list scroll position across item switches and refreshes
    const patchListEl = container.querySelector("#series-patch-list");
    if (patchListEl) {
      if (typeof stateRef.patchListScrollTop === "number") {
        patchListEl.scrollTop = stateRef.patchListScrollTop;
      }
      if (typeof stateRef.patchListScrollLeft === "number") {
        patchListEl.scrollLeft = stateRef.patchListScrollLeft;
      }
      patchListEl.addEventListener(
        "scroll",
        () => {
          if (typeof patchListEl.scrollTop === "number") {
            stateRef.patchListScrollTop = patchListEl.scrollTop;
          }
          if (typeof patchListEl.scrollLeft === "number") {
            stateRef.patchListScrollLeft = patchListEl.scrollLeft;
          }
        },
        { passive: true }
      );
    }

    // Wire collapsible blocker banner state
    const blockerBanner = container.querySelector("#series-blocker-banner");
    if (blockerBanner) {
      blockerBanner.addEventListener("toggle", () => {
        stateRef.blockerBannerExpanded = Boolean(blockerBanner.open);
      });
    }

    // Wire item selection
    container.querySelectorAll(".series-patch-item").forEach((btn) => {
      btn.addEventListener("click", () => {
        const nextIdx = parseInt(btn.getAttribute("data-seq-index"), 10);
        if (nextIdx === selectedSeqIndex) return;
        if (!confirmDiscardItemEdits()) return;
        selectedSeqIndex = nextIdx;
        renderWorkspace();
      });
    });

    // Wire preview/edit toggles
    container.querySelector("#btn-series-mode-preview")?.addEventListener("click", () => {
      if (isBusy) return;
      if (!confirmDiscardItemEdits()) return;
      editMode = false;
      renderWorkspace();
    });
    container.querySelector("#btn-series-mode-edit")?.addEventListener("click", () => {
      if (!activeItem || activeItem.status === "sent" || isBusy) return;
      editMode = true;
      renderWorkspace();
    });

    // Wire Translate button & translated box actions
    container.querySelector("#btn-series-translate")?.addEventListener("click", async () => {
      if (!activeItem) return;
      const tState = getItemTranslationState(activeItem);
      if (showTranslated) {
        tState.isTranslated = false;
        renderWorkspace();
        return;
      }
      if (editMode) {
        if (!confirmDiscardItemEdits()) return;
        editMode = false;
      }
      if (tState.data) {
        tState.isTranslated = true;
        renderWorkspace();
        return;
      }
      const targetId = resolveItemTranslateTarget(activeItem);
      if (!targetId) {
        showToast("No message ID available to translate.", "error");
        return;
      }
      const flight = translateMessage(targetId);
      attachTranslationFlight(flight, activeItem);
      renderWorkspace();
      try {
        await flight;
      } catch (_) {
        // Handled in attachTranslationFlight
      }
    });

    container.querySelector("#btn-series-toggle-translated-source")?.addEventListener("click", () => {
      if (!activeItem) return;
      const tState = getItemTranslationState(activeItem);
      tState.displayMode = tState.displayMode === "formatted" ? "translated" : "formatted";
      renderWorkspace();
    });

    container.querySelector("#btn-series-close-translation")?.addEventListener("click", () => {
      if (!activeItem) return;
      const tState = getItemTranslationState(activeItem);
      tState.isTranslated = false;
      renderWorkspace();
    });

    // Save individual item edit (reusable by button click and Ctrl+Enter)
    async function saveCurrentItem() {
      if (!activeItem) return;
      const subject = (container.querySelector("#series-item-subject-input")?.value || "").trim();
      const body = container.querySelector("#series-item-body-textarea")?.value || "";
      const extraTo = parseAddressCSV(container.querySelector("#series-item-extra-to")?.value);
      const extraCc = parseAddressCSV(container.querySelector("#series-item-extra-cc")?.value);
      try {
        const res = await updateSeriesItem(detail.series_id, activeItem.seq_index, {
          subject,
          body,
          extra_to: extraTo,
          extra_cc: extraCc,
        });
        editedIndices.add(activeItem.seq_index);
        invalidateMessageDetailCache(activeItem.draft_msg_id);
        invalidateMessageDetailCache(activeItem.rfc_message_id);
        invalidateTranslationCache(activeItem.draft_msg_id);
        invalidateTranslationCache(activeItem.rfc_message_id);
        translationStates.delete(getItemTranslationKey(activeItem));
        detail = await fetchSeriesDetail(detail.series_id);
        const savedWarnings = Array.isArray(res?.warnings) ? res.warnings : [];
        const blockerCount = savedWarnings.filter((w) => isBlockingWarning(w)).length;
        const warnCount = savedWarnings.length - blockerCount;
        if (blockerCount > 0) {
          showToast(`Saved item #${activeItem.seq_index} with ${blockerCount} blocking issue(s) to fix before sending.`, "error");
        } else if (warnCount > 0) {
          showToast(`Saved item #${activeItem.seq_index} with ${warnCount} non-blocking warning(s).`, "info");
        } else {
          showToast(`Saved item #${activeItem.seq_index}.`, "success");
        }
        if (store.getState().selectedSeriesId === detail.series_id && stateRef.loadSeq === loadSeq) {
          renderWorkspace();
        }
      } catch (err) {
        showToast(err.message, "error");
      }
    }

    // Wire shared plain-text editor core & item autocomplete in Edit mode
    const bodyTextarea = container.querySelector("#series-item-body-textarea");
    if (bodyTextarea) {
      const editorForm = container.querySelector("#series-editor-form");
      const itemSubjectInput = container.querySelector("#series-item-subject-input");
      const itemExtraToInput = container.querySelector("#series-item-extra-to");
      const itemExtraCcInput = container.querySelector("#series-item-extra-cc");
      const seriesWrapBtn = container.querySelector("#btn-series-wrap-toggle");

      setupAddressAutocomplete(
        itemExtraToInput,
        container.querySelector("#series-item-extra-to-autocomplete")
      );
      setupAddressAutocomplete(
        itemExtraCcInput,
        container.querySelector("#series-item-extra-cc-autocomplete")
      );

      attachPlainTextEditor({
        textarea: bodyTextarea,
        rootEl: editorForm,
        metaInputs: [itemSubjectInput, itemExtraToInput, itemExtraCcInput].filter(Boolean),
        buttons: {
          signedOffByBtn: container.querySelector("#btn-series-insert-signed-off-by"),
          eraseBtn: container.querySelector("#btn-series-erase-after-cursor"),
          signatureBtn: container.querySelector("#btn-series-insert-signature"),
          wrapToggleBtn: seriesWrapBtn,
          undoBtn: container.querySelector("#btn-series-undo"),
          redoBtn: container.querySelector("#btn-series-redo"),
        },
        posIndicator: container.querySelector("#series-cursor-pos"),
        initialValue: activeItem?.body || "",
        autoWrapEnabled: stateRef.autoWrapEnabled !== false,
        enableTags: false,
        enableSignedOffBy: true,
        onAutoWrapToggle: (enabled) => {
          stateRef.autoWrapEnabled = enabled;
        },
        onCtrlEnter: saveCurrentItem,
        showToast,
      });
    }

    // Save shared headers
    container.querySelector("#btn-series-save-headers")?.addEventListener("click", async () => {
      const toAddrs = parseAddressCSV(container.querySelector("#series-to-input")?.value);
      const ccAddrs = parseAddressCSV(container.querySelector("#series-cc-input")?.value);
      const inReplyTo = (container.querySelector("#series-in-reply-to-input")?.value || "").trim();
      const sendDelaySec = parseInt(container.querySelector("#series-delay-select")?.value || "2", 10);
      if (toAddrs.length === 0) {
        showToast("At least one To recipient is required.", "error");
        return;
      }
      try {
        detail = await updateSeriesHeaders(detail.series_id, {
          to_addrs: toAddrs,
          cc_addrs: ccAddrs,
          in_reply_to: inReplyTo,
          send_delay_sec: sendDelaySec,
        });
        for (const it of detail.items || []) {
          if (it?.draft_msg_id != null) invalidateMessageDetailCache(it.draft_msg_id);
          if (it?.rfc_message_id) invalidateMessageDetailCache(it.rfc_message_id);
        }
        showToast("Shared series headers updated across all unsent drafts.", "success");
        if (store.getState().selectedSeriesId === detail.series_id && stateRef.loadSeq === loadSeq) {
          renderWorkspace();
        }
      } catch (err) {
        showToast(err.message, "error");
      }
    });

    container.querySelector("#btn-series-save-item")?.addEventListener("click", saveCurrentItem);

    // External editor launch
    container.querySelector("#btn-series-ext-editor")?.addEventListener("click", async () => {
      if (!activeItem?.draft_msg_id) return;
      try {
        await openEditor(activeItem.draft_msg_id);
        showToast("Launched external $EDITOR for this draft.", "info");
      } catch (err) {
        showToast(err.message || "Failed to launch external editor", "error");
      }
    });

    // Test Send to Self
    container.querySelector("#btn-series-test-self")?.addEventListener("click", async () => {
      if (isBusy) return;
      if (!confirm(`Send a [TEST] copy of all ${totalCount} messages ONLY to ${detail.from_email}?`)) {
        return;
      }
      stateRef.testSendingSeriesId = detail.series_id;
      editMode = false;
      store.setSeriesBusy(detail.series_id, true);
      renderWorkspace();
      try {
        const res = await testSendSeriesSelf(detail.series_id);
        showToast(`Sent ${res.sent_count} test message(s) to ${detail.from_email}.`, "success");
      } catch (err) {
        showToast(err.message, "error");
      } finally {
        if (stateRef.testSendingSeriesId === detail.series_id) {
          stateRef.testSendingSeriesId = null;
        }
        store.setSeriesBusy(detail.series_id, Boolean(detail.is_sending_now || detail.status === "sending"));
        if (store.getState().selectedSeriesId === detail.series_id) {
          renderWorkspace();
        }
      }
    });

    // Open Human Confirmation Modal before any SMTP transmission
    container.querySelector("#btn-series-send")?.addEventListener("click", () => {
      if (isBusy || isSentAll || hasSeriesBlockers) return;
      openConfirmSendModal(detail, async () => {
        stateRef.startingSendSeriesId = detail.series_id;
        stateRef.pausingSeriesId = null;
        editMode = false;
        store.setSeriesBusy(detail.series_id, true);
        renderWorkspace();
        try {
          await sendSeries(detail.series_id);
          if (stateRef.startingSendSeriesId === detail.series_id) {
            stateRef.startingSendSeriesId = null;
          }
          try {
            detail = await fetchSeriesDetail(detail.series_id);
          } catch (refreshErr) {
            const progress = store.getState().seriesProgress?.[detail.series_id];
            if (
              store.getState().selectedSeriesId !== detail.series_id ||
              (progress && progress.seq_index == null && progress.status === "sent")
            ) {
              store.setSeriesBusy(detail.series_id, false);
              if (store.getState().selectedSeriesId === detail.series_id) {
                store.selectSeries(null);
              }
              return;
            }
            throw refreshErr;
          }
          store.setSeriesBusy(detail.series_id, Boolean(detail.is_sending_now || detail.status === "sending"));
          if (store.getState().selectedSeriesId === detail.series_id) {
            renderWorkspace();
          }
          showToast("Sequential patch series transmission started.", "info");
        } catch (err) {
          if (stateRef.startingSendSeriesId === detail.series_id) {
            stateRef.startingSendSeriesId = null;
          }
          store.setSeriesBusy(detail.series_id, Boolean(detail.is_sending_now || detail.status === "sending"));
          if (store.getState().selectedSeriesId === detail.series_id) {
            renderWorkspace();
          }
          showToast(err.message, "error");
        }
      });
    });

    // Pause / Cancel active transmission
    container.querySelector("#btn-series-pause")?.addEventListener("click", async () => {
      if (isPausing) return;
      stateRef.pausingSeriesId = detail.series_id;
      renderWorkspace();
      try {
        await cancelSeriesSend(detail.series_id);
        showToast("Pause requested; halting after current message completes.", "info");
      } catch (err) {
        if (stateRef.pausingSeriesId === detail.series_id) {
          stateRef.pausingSeriesId = null;
        }
        if (store.getState().selectedSeriesId === detail.series_id) {
          renderWorkspace();
        }
        showToast(err.message, "error");
      }
    });

    // Discard series
    container.querySelector("#btn-series-discard")?.addEventListener("click", async () => {
      if (!confirm(`Discard series "${detail.series_key}" and delete its unsent Maildir Drafts files?`)) {
        return;
      }
      try {
        await deleteSeries(detail.series_id);
        const [list, folders] = await Promise.all([fetchSeriesList(), fetchFolders()]);
        store.setSeriesList(list);
        store.setFolders(folders);
        const curFolderId = store.getState().selectedFolderId;
        if (curFolderId) {
          const msgs = await fetchMessages(curFolderId);
          store.setMessages(msgs);
        }
        store.selectSeries(null);
        if (window.location.hash.startsWith("#series/")) {
          history.replaceState(null, "", window.location.pathname + window.location.search);
        }
        showToast(`Discarded series "${detail.series_key}".`, "success");
      } catch (err) {
        showToast(err.message, "error");
      }
    });
  }

  renderWorkspace();
}

function openConfirmSendModal(detail, onConfirm) {
  const existing = document.getElementById("series-confirm-modal-backdrop");
  if (existing) existing.remove();

  const remainingItems = (detail.items || []).filter((it) => it.status !== "sent");
  const remainingSeqSet = new Set(remainingItems.map((it) => it.seq_index));
  const warnings = Array.isArray(detail.warnings) ? detail.warnings : [];
  const blockers = warnings.filter((w) => isBlockingWarning(w) && remainingSeqSet.has(w.seq_index));
  const nonBlockingWarnings = warnings.filter((w) => !isBlockingWarning(w));

  const backdrop = document.createElement("div");
  backdrop.id = "series-confirm-modal-backdrop";
  backdrop.className = "modal-backdrop series-confirm-backdrop";
  backdrop.innerHTML = `
    <div class="series-confirm-modal" role="dialog" aria-modal="true">
      <div class="series-confirm-header">
        <h3>🚀 Confirm Patch Series SMTP Transmission</h3>
        <button type="button" class="modal-close-btn" id="btn-close-confirm-series">✕</button>
      </div>
      <div class="series-confirm-body">
        <div class="series-confirm-row">
          <strong>SMTP Account:</strong>
          <span>${escapeHtml(detail.from_email)}${detail.smtp_host ? ` via ${escapeHtml(detail.smtp_host)}` : ""}</span>
        </div>
        <div class="series-confirm-row">
          <strong>Messages to Transmit:</strong>
          <span>${remainingItems.length} email(s) (delay: ${escapeHtml(detail.send_delay_sec || 2)}s between patches)</span>
        </div>
        <div class="series-confirm-row">
          <strong>To:</strong>
          <span>${escapeHtml((detail.all_to_addrs || detail.to_addrs || []).join(", "))}</span>
        </div>
        ${(detail.all_cc_addrs || detail.cc_addrs || []).length > 0 ? `
          <div class="series-confirm-row">
            <strong>Cc:</strong>
            <span>${escapeHtml((detail.all_cc_addrs || detail.cc_addrs || []).join(", "))}</span>
          </div>
        ` : ""}
        <div class="series-confirm-list">
          <strong>Ordered Subject List:</strong>
          <ol>
            ${remainingItems.map((it) => `<li>${escapeHtml(it.subject)}</li>`).join("")}
          </ol>
        </div>
        ${blockers.length > 0 ? `
          <div class="series-blocker-banner" role="alert">
            <strong>⛔ Blocking Issues (${blockers.length}):</strong>
            <ul>
              ${blockers.map((w) => `<li>${escapeHtml(w.message)}</li>`).join("")}
            </ul>
          </div>
        ` : ""}
        ${nonBlockingWarnings.length > 0 ? `
          <div class="series-warning-banner">
            <strong>⚠️ Pre-Send Warnings (${nonBlockingWarnings.length}):</strong>
            <ul>
              ${nonBlockingWarnings.map((w) => `<li>${escapeHtml(w.message)}</li>`).join("")}
            </ul>
          </div>
        ` : ""}
      </div>
      <div class="series-confirm-footer">
        <button type="button" class="action-btn" id="btn-cancel-confirm-series">Cancel</button>
        <button type="button" class="action-btn primary" id="btn-confirm-send-series" ${blockers.length > 0 ? "disabled" : ""}>
          ✅ Confirm &amp; Send Series (${remainingItems.length})
        </button>
      </div>
    </div>
  `;

  document.body.appendChild(backdrop);

  const close = () => backdrop.remove();
  backdrop.querySelector("#btn-close-confirm-series")?.addEventListener("click", close);
  backdrop.querySelector("#btn-cancel-confirm-series")?.addEventListener("click", close);
  backdrop.addEventListener("click", (e) => {
    if (e.target === backdrop) close();
  });
  let confirmed = false;
  const confirmBtn = backdrop.querySelector("#btn-confirm-send-series");
  confirmBtn?.addEventListener("click", async () => {
    if (confirmed) return;
    confirmed = true;
    confirmBtn.disabled = true;
    close();
    await onConfirm();
  });
}
