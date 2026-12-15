/**
 * GoToMessageDialog: Quick-jump modal dialog allowing users to locate and focus
 * a specific message by internal database ID (1234 / #1234 / id:1234),
 * RFC Message-ID (<msg@host> / msg@host / msgid:...), or Lore/public-inbox URL.
 *
 * Unlike FilterDialog, jumping keeps the full folder/thread context intact,
 * switching folders automatically when needed (or presenting a folder picker
 * when the same Message-ID exists in multiple folders), uncollapsing parent
 * threads, and auto-clearing an active filter only when it hides the target.
 */

import { store } from "../store.js";
import { locateMessages } from "../api.js";
import { cleanMsgId } from "../threading.js";
import { closeFilterDialog } from "./FilterDialog.js";

let activeModal = null;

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

function showToast(message, type = "info") {
  const container = document.getElementById("toast-container");
  if (!container) return;
  const toast = document.createElement("div");
  toast.className = `toast ${type}`;
  toast.innerText = message;
  container.appendChild(toast);
  setTimeout(() => toast.remove(), 4000);
}

/**
 * Find whether any located match already exists in the currently loaded folder
 * (including virtual folders such as Replies to Me).
 */
export function findMatchInCurrentFolder(matches, rawMessages) {
  if (!Array.isArray(matches) || matches.length === 0) return null;
  if (!Array.isArray(rawMessages) || rawMessages.length === 0) return null;

  // Prefer exact DB ID match first.
  for (const m of matches) {
    if (m?.id == null) continue;
    const hit = rawMessages.find((r) => r && (r.id === m.id || String(r.id) === String(m.id)));
    if (hit) return hit;
  }

  // Fallback to cleaned RFC Message-ID match (covers virtual folders or cross-copy matches).
  for (const m of matches) {
    const targetMid = cleanMsgId(m?.message_id);
    if (!targetMid) continue;
    const hit = rawMessages.find((r) => r && r.message_id && cleanMsgId(r.message_id) === targetMid);
    if (hit) return hit;
  }

  return null;
}

/**
 * Execute a locate query and either focus immediately or return multiple folder candidates.
 */
export async function resolveAndFocusMessage(
  rawQuery,
  {
    locateFn = locateMessages,
    storeInstance = store,
    onToast = showToast,
  } = {}
) {
  const q = String(rawQuery || "").trim();
  if (!q) {
    return { status: "empty", matches: [] };
  }

  const res = await locateFn(q);
  const matches = Array.isArray(res?.matches) ? res.matches : [];
  if (matches.length === 0) {
    return { status: "not_found", query: q, normalizedQuery: res?.normalized_query || "", matches: [] };
  }

  const state = storeInstance.getState();
  const localHit = findMatchInCurrentFolder(matches, state.rawMessages);
  if (localHit) {
    const focusRes = storeInstance.focusMessage(localHit, {
      folderId: state.selectedFolderId,
      autoClearFilter: true,
    });
    if (focusRes.clearedFilter) {
      onToast(`Cleared active filter to focus #${localHit.id}.`, "info");
    } else {
      onToast(`Focused #${localHit.id}: ${localHit.subject || "(No subject)"}`, "info");
    }
    return { status: "focused", match: localHit, clearedFilter: focusRes.clearedFilter, matches };
  }

  if (matches.length === 1) {
    const target = matches[0];
    const focusRes = storeInstance.focusMessage(target, {
      folderId: target.folder_id,
      autoClearFilter: true,
    });
    const folderLabel = target.folder_name || `folder #${target.folder_id}`;
    if (focusRes.clearedFilter) {
      onToast(`Cleared active filter and jumped to ${folderLabel} (#${target.id}).`, "info");
    } else {
      onToast(`Jumped to ${folderLabel} (#${target.id}).`, "info");
    }
    return { status: "switched_folder", match: target, clearedFilter: focusRes.clearedFilter, matches };
  }

  return { status: "choose_folder", query: q, normalizedQuery: res?.normalized_query || "", matches };
}

export function jumpToLocatedMatch(target, { storeInstance = store, onToast = showToast } = {}) {
  if (!target) return null;
  const focusRes = storeInstance.focusMessage(target, {
    folderId: target.folder_id,
    autoClearFilter: true,
  });
  const folderLabel = target.folder_name || `folder #${target.folder_id}`;
  if (focusRes.clearedFilter) {
    onToast(`Cleared active filter and jumped to ${folderLabel} (#${target.id}).`, "info");
  } else if (focusRes.status === "switching_folder") {
    onToast(`Jumped to ${folderLabel} (#${target.id}).`, "info");
  } else {
    onToast(`Focused #${target.id}: ${target.subject || "(No subject)"}`, "info");
  }
  return focusRes;
}

export function openGoToMessageDialog(initialQuery = "") {
  closeFilterDialog();
  closeGoToMessageDialog();

  const backdrop = document.createElement("div");
  backdrop.className = "filter-modal-backdrop goto-modal-backdrop";

  backdrop.innerHTML = `
    <div class="filter-modal goto-modal" role="dialog" aria-modal="true" aria-labelledby="goto-dialog-title">
      <div class="filter-modal-header">
        <div class="filter-title-group">
          <span class="filter-modal-icon">🎯</span>
          <span class="filter-modal-title" id="goto-dialog-title">Go to Message</span>
        </div>
        <button type="button" class="filter-modal-close" id="btn-close-goto-dialog" title="Close (Esc)">✕</button>
      </div>

      <form id="goto-message-form" class="filter-modal-body">
        <div class="filter-form-group">
          <label class="filter-label" for="goto-message-input">
            Message-ID, Internal ID, or Lore URL:
          </label>
          <input
            type="text"
            class="filter-input query-main"
            id="goto-message-input"
            value="${escapeHtml(initialQuery)}"
            placeholder="e.g. #1234, <20260401.abc@kernel.org>, or https://lore.kernel.org/r/..."
            autocomplete="off"
            autofocus
          />
          <div class="filter-syntax-hint">
            <span>Supports:</span>
            <code>1234</code>
            <code>#1234</code>
            <code>id:1234</code>
            <code>&lt;msg@host&gt;</code>
            <code>msgid:...</code>
            <code>https://lore.kernel.org/r/...</code>
          </div>
        </div>

        <div id="goto-message-status" class="goto-status-area" style="display: none;" role="alert"></div>
        <div id="goto-message-candidates" class="goto-candidates-area" style="display: none;"></div>

        <div class="filter-modal-footer">
          <div class="footer-left">
            <span class="goto-shortcut-hint">Shortcut: <code>g</code> or <code>Ctrl+G</code></span>
          </div>
          <div class="footer-right">
            <button type="button" class="filter-btn secondary" id="btn-goto-cancel">
              Cancel
            </button>
            <button type="submit" class="filter-btn primary" id="btn-goto-submit">
              🎯 Go to Message
            </button>
          </div>
        </div>
      </form>
    </div>
  `;

  document.body.appendChild(backdrop);
  activeModal = backdrop;

  const form = backdrop.querySelector("#goto-message-form");
  const input = backdrop.querySelector("#goto-message-input");
  const submitBtn = backdrop.querySelector("#btn-goto-submit");
  const statusArea = backdrop.querySelector("#goto-message-status");
  const candidatesArea = backdrop.querySelector("#goto-message-candidates");

  let currentCandidates = [];
  let highlightedIndex = -1;

  function showStatus(msg, isError = true) {
    statusArea.style.display = "block";
    statusArea.className = `goto-status-area ${isError ? "goto-status-error" : "goto-status-info"}`;
    statusArea.textContent = msg;
  }

  function clearFeedback() {
    statusArea.style.display = "none";
    statusArea.textContent = "";
    candidatesArea.style.display = "none";
    candidatesArea.innerHTML = "";
    currentCandidates = [];
    highlightedIndex = -1;
  }

  function updateCandidateHighlight() {
    const items = candidatesArea.querySelectorAll(".goto-candidate-item");
    items.forEach((el, idx) => {
      if (idx === highlightedIndex) {
        el.classList.add("active");
        if (typeof el.scrollIntoView === "function") {
          el.scrollIntoView({ block: "nearest" });
        }
      } else {
        el.classList.remove("active");
      }
    });
  }

  function selectCandidate(index) {
    const target = currentCandidates[index];
    if (!target) return;
    jumpToLocatedMatch(target);
    closeGoToMessageDialog();
  }

  function renderCandidates(matches) {
    currentCandidates = matches;
    highlightedIndex = 0;

    let itemsHtml = `
      <div class="goto-candidates-header">
        Found in ${matches.length} folders — choose a folder to jump to (↑/↓ &amp; Enter):
      </div>
      <div class="goto-candidates-list" role="listbox">
    `;
    matches.forEach((m, idx) => {
      const folderName = m.folder_name || `Folder #${m.folder_id}`;
      const fromText = m.from_name || m.from_addr || "(Unknown sender)";
      const dateText = m.date || "";
      const subjText = m.subject || "(No subject)";
      itemsHtml += `
        <button
          type="button"
          class="goto-candidate-item ${idx === 0 ? "active" : ""}"
          data-candidate-index="${idx}"
          role="option"
        >
          <div class="goto-candidate-top">
            <span class="goto-candidate-folder">📁 ${escapeHtml(folderName)}</span>
            <span class="goto-candidate-id">#${escapeHtml(String(m.id))}</span>
            <span class="goto-candidate-date">${escapeHtml(dateText)}</span>
          </div>
          <div class="goto-candidate-subject">${escapeHtml(subjText)}</div>
          <div class="goto-candidate-from">${escapeHtml(fromText)}</div>
        </button>
      `;
    });
    itemsHtml += `</div>`;

    candidatesArea.innerHTML = itemsHtml;
    candidatesArea.style.display = "block";

    candidatesArea.querySelectorAll(".goto-candidate-item").forEach((btn) => {
      btn.addEventListener("click", () => {
        const idx = parseInt(btn.getAttribute("data-candidate-index"), 10);
        selectCandidate(idx);
      });
    });
  }

  input.addEventListener("input", () => {
    clearFeedback();
  });

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (currentCandidates.length > 0 && highlightedIndex >= 0) {
      selectCandidate(highlightedIndex);
      return;
    }

    const q = input.value.trim();
    if (!q) {
      showStatus("Enter an internal message ID, RFC Message-ID, or Lore URL.", true);
      input.focus();
      return;
    }

    submitBtn.disabled = true;
    clearFeedback();
    try {
      const result = await resolveAndFocusMessage(q);
      if (result.status === "focused" || result.status === "switched_folder") {
        closeGoToMessageDialog();
        return;
      }
      if (result.status === "choose_folder") {
        renderCandidates(result.matches);
        return;
      }
      showStatus(`No message found matching "${q}".`, true);
      input.focus();
      input.select();
    } catch (err) {
      showStatus(err?.message || "Failed to locate message.", true);
      input.focus();
    } finally {
      submitBtn.disabled = false;
    }
  });

  backdrop.querySelector("#btn-close-goto-dialog")?.addEventListener("click", closeGoToMessageDialog);
  backdrop.querySelector("#btn-goto-cancel")?.addEventListener("click", closeGoToMessageDialog);

  backdrop.addEventListener("click", (e) => {
    if (e.target === backdrop) {
      closeGoToMessageDialog();
    }
  });

  function handleKeyDown(e) {
    if (e.key === "Escape") {
      e.preventDefault();
      closeGoToMessageDialog();
      return;
    }
    if (currentCandidates.length > 0) {
      if (e.key === "ArrowDown") {
        e.preventDefault();
        highlightedIndex = (highlightedIndex + 1) % currentCandidates.length;
        updateCandidateHighlight();
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        highlightedIndex = (highlightedIndex - 1 + currentCandidates.length) % currentCandidates.length;
        updateCandidateHighlight();
      }
    }
  }
  window.addEventListener("keydown", handleKeyDown);
  backdrop._escHandler = handleKeyDown;

  setTimeout(() => {
    input?.focus();
    if (initialQuery) input?.select();
  }, 50);
}

export function closeGoToMessageDialog() {
  if (activeModal) {
    if (activeModal._escHandler) {
      window.removeEventListener("keydown", activeModal._escHandler);
    }
    activeModal.remove();
    activeModal = null;
  }
}
