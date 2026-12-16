/**
 * InternalEditor: In-browser plaintext email composer and review response editor
 * with strict 8-bit plain-text formatting, Tab-key preservation (tab-size: 8),
 * and direct SMTP dispatch / Drafts saving.
 */

import { fetchFolders, fetchMessages, openEditor, previewQuote, saveDraft, sendEmail } from "../api.js";
import { setupAddressAutocomplete } from "../addressAutocomplete.js";
import {
  attachPlainTextEditor,
  autoWrapEditorLine,
  DEFAULT_WRAP_COLUMNS,
  DEFAULT_WRAP_SOFT_COLUMNS,
  findEraseRange,
  fixSignatureDelimiterLine,
  insertOrReplaceSignature,
  inspectEmailSignature,
  isLineInPatchDiffRegion,
  isNoWrapTagLine,
  isNoWrapUrlLine,
  normalizeInReplyTo,
  renderEditorToolbarHtml,
  syncReferencesWithInReplyTo,
  visualWidth,
  wrapCommentText,
  wrapReplyBodyComments,
} from "../editorCore.js";
import { EVENT_CONFIG_LOADED } from "../constants.js";
import { store } from "../store.js";

export {
  autoWrapEditorLine,
  DEFAULT_WRAP_COLUMNS,
  DEFAULT_WRAP_SOFT_COLUMNS,
  findEraseRange,
  fixSignatureDelimiterLine,
  insertOrReplaceSignature,
  inspectEmailSignature,
  isLineInPatchDiffRegion,
  isNoWrapTagLine,
  isNoWrapUrlLine,
  normalizeInReplyTo,
  syncReferencesWithInReplyTo,
  visualWidth,
  wrapCommentText,
  wrapReplyBodyComments,
};

let activeModal = null;

export function openEditorInNewWindow(params = {}) {
  const sessionId = "comp_" + Date.now() + "_" + Math.random().toString(36).slice(2, 9);
  try {
    localStorage.setItem(sessionId, JSON.stringify(params));
  } catch (e) {
    console.error("Failed to store composer draft state in localStorage:", e);
  }

  const url = new URL(window.location.origin + window.location.pathname);
  url.searchParams.set("composer", sessionId);

  const w = window.open(
    url.toString(),
    sessionId,
    "width=1000,height=820,menubar=no,toolbar=no,location=no,status=no,resizable=yes,scrollbars=yes"
  );

  if (!w || w.closed || typeof w.closed === "undefined") {
    try {
      localStorage.removeItem(sessionId);
    } catch (_) {
      // Ignore storage cleanup errors
    }
    showToast("Pop-up window was blocked. Please allow pop-ups for UndineD.", "warning");
    return false;
  }
  if (w.focus) {
    w.focus();
  }
  return true;
}

const MAX_ATTACHMENT_TOTAL_BYTES = 25 * 1024 * 1024;

function formatAttachmentBytes(bytes) {
  const n = Number(bytes) || 0;
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

function getComposerAttachmentIcon(filename, contentType) {
  const name = (filename || "").toLowerCase();
  const ct = (contentType || "").toLowerCase();
  if (name.endsWith(".patch") || name.endsWith(".diff") || ct.includes("patch") || ct.includes("diff")) return "🩹";
  if (ct.startsWith("image/") || /\.(png|jpe?g|gif|webp|svg)$/.test(name)) return "🖼️";
  if (ct === "application/pdf" || name.endsWith(".pdf")) return "📕";
  if (/\.(tar\.gz|tgz|zip|gz|xz|bz2|zst)$/.test(name)) return "🗜️";
  if (/\.(md|txt|log|c|h|py|go|js|ts|json|yaml|yml|csv)$/.test(name) || ct.startsWith("text/")) return "📄";
  return "📎";
}

function readFileAsBase64(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => {
      const result = typeof reader.result === "string" ? reader.result : "";
      const commaIdx = result.indexOf(",");
      resolve(commaIdx !== -1 ? result.slice(commaIdx + 1) : result);
    };
    reader.onerror = () => reject(new Error(`Failed to read file: ${file.name}`));
    reader.readAsDataURL(file);
  });
}

function serializeAttachmentsForApi(attList) {
  return (attList || []).map((att) => {
    if (att.content_base64) {
      return {
        filename: att.filename,
        content_type: att.content_type || "",
        content_base64: att.content_base64,
      };
    }
    return {
      filename: att.filename,
      content_type: att.content_type || "",
      source_message_id: att.source_message_id,
      source_attachment_index: att.source_attachment_index,
    };
  });
}

export function openInternalEditor({
  to = "",
  cc = "",
  subject = "",
  body = "",
  inReplyTo = "",
  references = "",
  origMsgId = "",
  draftId = null,
  notes = [],
  attachments = [],
  title = "Compose / Reply (Internal Editor)",
  titleIcon = "📝",
  isStandalone = false,
}) {
  const configuredMode = store.getState().config?.composer_window_mode || localStorage.getItem("undine_composer_window_mode");
  if (!isStandalone && configuredMode === "window") {
    const opened = openEditorInNewWindow({
      to,
      cc,
      subject,
      body,
      inReplyTo,
      references,
      origMsgId,
      draftId,
      notes,
      attachments,
      title,
      titleIcon,
    });
    if (opened) {
      return;
    }
  }

  // If already open, close previous
  closeInternalEditor();

  let sessionDraftId = draftId != null ? Number(draftId) : null;
  let sessionAttachments = Array.isArray(attachments)
    ? attachments.map((a) => ({
        filename: a.filename || "attachment",
        content_type: a.content_type || "",
        size: Number(a.size) || 0,
        content_base64: a.content_base64 || "",
        source_message_id: a.source_message_id != null ? Number(a.source_message_id) : null,
        source_attachment_index: a.source_attachment_index != null ? Number(a.source_attachment_index) : null,
      }))
    : [];

  const container = document.getElementById("composer-container") || document.body;
  const modalEl = document.createElement("div");
  modalEl.className = isStandalone ? "composer-backdrop standalone" : "composer-backdrop";

  modalEl.innerHTML = `
    <div class="composer-modal" role="dialog" aria-modal="true">
      <!-- Modal Header -->
      <div class="composer-header">
        <div class="composer-title-group">
          <span class="composer-icon">${escapeHtml(titleIcon)}</span>
          <span class="composer-title">${escapeHtml(title)}</span>
          <span class="composer-badge" id="comp-mime-badge">8-bit plain-text (UTF-8)</span>
        </div>
        <div class="composer-header-actions">
          ${!isStandalone ? `
          <button type="button" class="composer-btn secondary" id="btn-comp-popout" title="Open composer in new window">
            ⧉ Pop Out
          </button>` : ""}
          <button type="button" class="composer-btn secondary" id="btn-comp-external" title="Hand off current draft to external $EDITOR">
            🖥️ Open External Editor
          </button>
          <button type="button" class="composer-btn-close" id="btn-comp-close" title="Close editor (Esc)">✕</button>
        </div>
      </div>

      <!-- Address / Subject Form -->
      <div class="composer-meta-form">
        <div class="composer-field-row">
          <label class="composer-field-label">To:</label>
          <div class="composer-input-wrapper">
            <input type="text" class="composer-input" id="comp-to" value="${escapeAttr(to)}" placeholder="developer@kernel.org" autocomplete="off" />
            <div class="composer-autocomplete-dropdown" id="comp-to-autocomplete" style="display: none;"></div>
          </div>
        </div>
        <div class="composer-field-row">
          <label class="composer-field-label">Cc:</label>
          <div class="composer-input-wrapper">
            <input type="text" class="composer-input" id="comp-cc" value="${escapeAttr(cc)}" placeholder="linux-kernel@vger.kernel.org" autocomplete="off" />
            <div class="composer-autocomplete-dropdown" id="comp-cc-autocomplete" style="display: none;"></div>
          </div>
        </div>
        <div class="composer-field-row">
          <label class="composer-field-label">Subject:</label>
          <input type="text" class="composer-input" id="comp-subject" value="${escapeAttr(subject)}" placeholder="Re: [PATCH] ..." />
        </div>
        <div class="composer-field-row">
          <label class="composer-field-label">In-Reply-To:</label>
          <input type="text" class="composer-input" id="comp-in-reply-to" value="${escapeAttr(inReplyTo)}" placeholder="<optional-parent@kernel.org>" />
        </div>
      </div>

      <!-- Shared Quick Action Toolbar -->
      ${renderEditorToolbarHtml({ showTags: true, showAttach: true, autoWrapEnabled: true })}

      <!-- Attachments Bar (visible when files are attached) -->
      <div class="composer-attachments-bar" id="comp-attachments-bar" style="display: none;">
        <div class="composer-attachments-header">
          <span class="composer-attachments-title" id="comp-attachments-title">📎 Attachments (0)</span>
        </div>
        <div class="composer-attachments-chips" id="comp-attachments-chips"></div>
      </div>

      <!-- Signature Warning Banner (visible when signature is missing or incomplete) -->
      <div class="composer-signature-warning" id="comp-signature-warning" role="status" aria-live="polite" style="display: none;">
        <div class="composer-signature-warning-content">
          <span class="composer-signature-warning-icon">⚠️</span>
          <span class="composer-signature-warning-text" id="comp-signature-warning-text"></span>
        </div>
        <button type="button" class="composer-tag-btn composer-signature-fix-btn" id="btn-comp-fix-signature" style="display: none;">
          ✍️ Insert Signature
        </button>
      </div>

      <!-- Main Monospace Editor -->
      <div class="composer-body-container">
        <textarea
          id="comp-body"
          class="composer-textarea"
          spellcheck="false"
          placeholder="Write your plaintext response or review comments here..."
        >${escapeHtml(body)}</textarea>
      </div>

      <!-- Modal Footer -->
      <div class="composer-footer">
        <div class="composer-footer-left">
          <span class="composer-pos-indicator" id="comp-cursor-pos">Ln 1, Col 1</span>
          <span class="composer-sep">·</span>
          <span class="composer-tab-indicator">Tab Size: 8</span>
          <span class="composer-sep">·</span>
          <span class="composer-hint">Ctrl+Z: Undo · Ctrl+Y: Redo · Alt+A: Acked-by · Alt+R: Reviewed-by · Alt+S: Signed-off-by · Ctrl+K: Erase after cursor · Ctrl+Enter: Send</span>
        </div>
        <div class="composer-footer-right">
          <button type="button" class="composer-btn secondary" id="btn-comp-save-draft">
            💾 Save Draft
          </button>
          <button type="button" class="composer-btn primary" id="btn-comp-send">
            📤 Send Email (Ctrl+Enter)
          </button>
        </div>
      </div>
    </div>
  `;

  container.appendChild(modalEl);
  activeModal = modalEl;

  // DOM Elements
  const toInput = modalEl.querySelector("#comp-to");
  const ccInput = modalEl.querySelector("#comp-cc");
  const subjectInput = modalEl.querySelector("#comp-subject");
  const inReplyToInput = modalEl.querySelector("#comp-in-reply-to");
  const bodyTextarea = modalEl.querySelector("#comp-body");
  const posIndicator = modalEl.querySelector("#comp-cursor-pos");
  const sendBtn = modalEl.querySelector("#btn-comp-send");
  const saveDraftBtn = modalEl.querySelector("#btn-comp-save-draft");
  const externalBtn = modalEl.querySelector("#btn-comp-external");
  const popoutBtn = modalEl.querySelector("#btn-comp-popout");
  const closeBtn = modalEl.querySelector("#btn-comp-close");
  const insertAckedBtn = modalEl.querySelector("#btn-insert-acked");
  const insertReviewedBtn = modalEl.querySelector("#btn-insert-reviewed");
  const insertSignedOffByBtn = modalEl.querySelector("#btn-insert-signed-off-by");
  const eraseAfterCursorBtn = modalEl.querySelector("#btn-erase-after-cursor");
  const insertSignatureBtn = modalEl.querySelector("#btn-insert-signature");
  const wrapToggleBtn = modalEl.querySelector("#btn-comp-wrap-toggle");
  const undoBtn = modalEl.querySelector("#btn-comp-undo");
  const redoBtn = modalEl.querySelector("#btn-comp-redo");
  const attachBtn = modalEl.querySelector("#btn-comp-attach");
  const fileInput = modalEl.querySelector("#comp-file-input");
  const attachmentsBar = modalEl.querySelector("#comp-attachments-bar");
  const attachmentsTitle = modalEl.querySelector("#comp-attachments-title");
  const attachmentsChips = modalEl.querySelector("#comp-attachments-chips");
  const mimeBadge = modalEl.querySelector("#comp-mime-badge");
  const signatureWarningBanner = modalEl.querySelector("#comp-signature-warning");
  const signatureWarningText = modalEl.querySelector("#comp-signature-warning-text");
  const fixSignatureBtn = modalEl.querySelector("#btn-comp-fix-signature");
  const modalDialog = modalEl.querySelector(".composer-modal");

  function getThreadingHeaders() {
    const effectiveInReplyTo = normalizeInReplyTo(inReplyToInput ? inReplyToInput.value : inReplyTo);
    const effectiveReferences = syncReferencesWithInReplyTo(references, inReplyTo, effectiveInReplyTo);
    const bareParent = effectiveInReplyTo ? effectiveInReplyTo.replace(/^<+|>+$/g, "").trim() : "";
    const effectiveOrigMsgId =
      effectiveInReplyTo === normalizeInReplyTo(inReplyTo)
        ? (origMsgId || bareParent)
        : bareParent;
    return { effectiveInReplyTo, effectiveReferences, effectiveOrigMsgId };
  }

  function renderAttachmentsUI() {
    if (!attachmentsBar || !attachmentsChips || !attachmentsTitle) return;
    if (sessionAttachments.length === 0) {
      attachmentsBar.style.display = "none";
      attachmentsChips.innerHTML = "";
      if (mimeBadge) {
        mimeBadge.textContent = "8-bit plain-text (UTF-8)";
      }
      return;
    }

    const totalSize = sessionAttachments.reduce((acc, a) => acc + (Number(a.size) || 0), 0);
    attachmentsTitle.textContent = `📎 Attachments (${sessionAttachments.length} · ${formatAttachmentBytes(totalSize)})`;
    if (mimeBadge) {
      mimeBadge.textContent = `MIME multipart/mixed (${sessionAttachments.length} file${sessionAttachments.length === 1 ? "" : "s"})`;
    }

    attachmentsChips.innerHTML = sessionAttachments
      .map((att, idx) => {
        const icon = getComposerAttachmentIcon(att.filename, att.content_type);
        const sizeLabel = formatAttachmentBytes(att.size);
        const hasDownload = att.source_message_id != null && att.source_attachment_index != null;
        const nameHtml = hasDownload
          ? `<a class="composer-attachment-link" href="/api/messages/${att.source_message_id}/attachments/${att.source_attachment_index}/${encodeURIComponent(att.filename)}" download="${escapeAttr(att.filename)}" title="Download ${escapeAttr(att.filename)}">${escapeHtml(att.filename)}</a>`
          : `<span class="composer-attachment-name">${escapeHtml(att.filename)}</span>`;
        return `
          <div class="composer-attachment-chip" data-att-idx="${idx}" title="${escapeAttr(att.filename)} (${escapeAttr(att.content_type || "application/octet-stream")}, ${sizeLabel})">
            <span class="composer-attachment-icon">${icon}</span>
            ${nameHtml}
            <span class="composer-attachment-size">${sizeLabel}</span>
            <button type="button" class="composer-attachment-remove" data-remove-idx="${idx}" title="Remove attachment">✕</button>
          </div>
        `;
      })
      .join("");

    attachmentsChips.querySelectorAll(".composer-attachment-remove").forEach((btn) => {
      btn.addEventListener("click", (e) => {
        e.preventDefault();
        e.stopPropagation();
        const idx = parseInt(btn.getAttribute("data-remove-idx"), 10);
        if (!Number.isNaN(idx) && idx >= 0 && idx < sessionAttachments.length) {
          const removed = sessionAttachments.splice(idx, 1)[0];
          renderAttachmentsUI();
          showToast(`Removed attachment: ${removed.filename}`, "info");
        }
      });
    });

    attachmentsBar.style.display = "block";
  }

  async function addFilesAsAttachments(fileList) {
    const files = Array.from(fileList || []);
    if (files.length === 0) return;

    let runningTotal = sessionAttachments.reduce((acc, a) => acc + (Number(a.size) || 0), 0);
    let addedCount = 0;

    for (const file of files) {
      if (runningTotal + file.size > MAX_ATTACHMENT_TOTAL_BYTES) {
        showToast(
          `Cannot attach "${file.name}": total attachment size exceeds ${formatAttachmentBytes(MAX_ATTACHMENT_TOTAL_BYTES)} limit`,
          "error"
        );
        continue;
      }
      try {
        const b64 = await readFileAsBase64(file);
        sessionAttachments.push({
          filename: file.name || "attachment.bin",
          content_type: file.type || "",
          size: file.size || 0,
          content_base64: b64,
          source_message_id: null,
          source_attachment_index: null,
        });
        runningTotal += file.size || 0;
        addedCount++;
      } catch (err) {
        showToast(err.message || `Failed to read ${file.name}`, "error");
      }
    }

    if (addedCount > 0) {
      renderAttachmentsUI();
      showToast(`Attached ${addedCount} file${addedCount === 1 ? "" : "s"}`, "success");
    }
  }

  attachBtn?.addEventListener("click", () => {
    fileInput?.click();
  });

  fileInput?.addEventListener("change", async () => {
    if (fileInput.files && fileInput.files.length > 0) {
      await addFilesAsAttachments(fileInput.files);
      fileInput.value = "";
    }
  });

  if (modalDialog) {
    let dragDepth = 0;
    modalDialog.addEventListener("dragenter", (e) => {
      if (e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files")) {
        e.preventDefault();
        dragDepth++;
        modalDialog.classList.add("composer-drag-over");
      }
    });
    modalDialog.addEventListener("dragover", (e) => {
      if (e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files")) {
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      }
    });
    modalDialog.addEventListener("dragleave", (e) => {
      if (dragDepth > 0) {
        dragDepth--;
        if (dragDepth === 0) {
          modalDialog.classList.remove("composer-drag-over");
        }
      }
    });
    modalDialog.addEventListener("drop", async (e) => {
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length > 0) {
        e.preventDefault();
        e.stopPropagation();
        dragDepth = 0;
        modalDialog.classList.remove("composer-drag-over");
        await addFilesAsAttachments(e.dataTransfer.files);
      }
    });
  }

  renderAttachmentsUI();

  if (popoutBtn) {
    popoutBtn.addEventListener("click", () => {
      const { effectiveInReplyTo, effectiveReferences, effectiveOrigMsgId } = getThreadingHeaders();
      const currentParams = {
        to: toInput.value,
        cc: ccInput.value,
        subject: subjectInput.value,
        body: bodyTextarea.value,
        inReplyTo: effectiveInReplyTo,
        references: effectiveReferences,
        origMsgId: effectiveOrigMsgId,
        draftId: sessionDraftId,
        notes,
        attachments: sessionAttachments,
        title,
        titleIcon,
      };
      closeInternalEditor();
      openEditorInNewWindow(currentParams);
    });
  }

  const toAutocomplete = modalEl.querySelector("#comp-to-autocomplete");
  const ccAutocomplete = modalEl.querySelector("#comp-cc-autocomplete");
  if (toInput && toAutocomplete) {
    setupAddressAutocomplete(toInput, toAutocomplete);
  }
  if (ccInput && ccAutocomplete) {
    setupAddressAutocomplete(ccInput, ccAutocomplete);
  }

  let lastSignatureCheck = null;

  function updateSignatureWarning() {
    if (!signatureWarningBanner || !signatureWarningText) return;
    const configuredSig = store.getState().config?.signature || "";
    const hasConfiguredSig = Boolean(String(configuredSig).trim());
    const result = inspectEmailSignature(bodyTextarea.value, configuredSig);
    lastSignatureCheck = result;

    if (result.valid) {
      signatureWarningBanner.style.display = "none";
      signatureWarningBanner.removeAttribute("data-sig-status");
      return;
    }

    signatureWarningBanner.style.display = "flex";
    signatureWarningBanner.setAttribute("data-sig-status", result.status);
    signatureWarningText.textContent = result.warning;

    if (fixSignatureBtn) {
      if (result.status === "incomplete_delimiter" && result.hasSignatureBody) {
        fixSignatureBtn.style.display = "inline-flex";
        fixSignatureBtn.textContent = '🔧 Fix "-- "';
        fixSignatureBtn.title = 'Fix signature separator line to "-- "';
      } else if (result.status === "missing_delimiter" && hasConfiguredSig) {
        fixSignatureBtn.style.display = "inline-flex";
        fixSignatureBtn.textContent = '🔧 Add "-- "';
        fixSignatureBtn.title = 'Add "-- " separator line before signature';
      } else if (hasConfiguredSig) {
        fixSignatureBtn.style.display = "inline-flex";
        fixSignatureBtn.textContent = "✍️ Insert Signature";
        fixSignatureBtn.title = "Insert configured signature at end of message";
      } else {
        fixSignatureBtn.style.display = "none";
      }
    }
  }

  const editorCore = attachPlainTextEditor({
    textarea: bodyTextarea,
    rootEl: modalEl,
    metaInputs: [toInput, ccInput, subjectInput, inReplyToInput].filter(Boolean),
    buttons: {
      ackedBtn: insertAckedBtn,
      reviewedBtn: insertReviewedBtn,
      signedOffByBtn: insertSignedOffByBtn,
      eraseBtn: eraseAfterCursorBtn,
      signatureBtn: insertSignatureBtn,
      wrapToggleBtn,
      undoBtn,
      redoBtn,
    },
    posIndicator,
    initialValue: body,
    autoWrapEnabled: true,
    enableTags: true,
    onChange: () => updateSignatureWarning(),
    onCtrlEnter: () => triggerSend(),
    showToast,
  });

  fixSignatureBtn?.addEventListener("click", () => {
    if (lastSignatureCheck?.status === "incomplete_delimiter" && lastSignatureCheck.hasSignatureBody) {
      editorCore?.fixSignatureDelimiter();
    } else {
      editorCore?.insertSignature();
    }
  });

  const unsubConfig = store.subscribe((ev) => {
    if (ev === EVENT_CONFIG_LOADED) {
      updateSignatureWarning();
    }
  });
  modalEl._unsubConfig = unsubConfig;

  updateSignatureWarning();

  // Focus textarea
  setTimeout(() => {
    bodyTextarea.focus();
    // Position cursor at top or bottom depending on content
    bodyTextarea.setSelectionRange(0, 0);
    editorCore?.updateCursorPos();
  }, 50);

  // Event: Send Email
  async function triggerSend() {
    const toVal = toInput.value.trim();
    const subjectVal = subjectInput.value.trim();
    const bodyVal = bodyTextarea.value;
    const ccVal = ccInput.value.trim() || null;
    const { effectiveInReplyTo, effectiveReferences, effectiveOrigMsgId } = getThreadingHeaders();

    if (!toVal) {
      showToast("Please specify at least one recipient in 'To:'", "error");
      toInput.focus();
      return;
    }
    if (!subjectVal) {
      showToast("Please enter an email Subject", "error");
      subjectInput.focus();
      return;
    }
    if (!bodyVal.trim() && sessionAttachments.length === 0) {
      showToast("Email body cannot be empty", "error");
      bodyTextarea.focus();
      return;
    }

    sendBtn.disabled = true;
    sendBtn.innerText = "⏳ Sending...";

    try {
      await sendEmail({
        to_addr: toVal,
        cc_addr: ccVal,
        subject: subjectVal,
        body_text: bodyVal,
        in_reply_to: effectiveInReplyTo || null,
        references: effectiveReferences || null,
        orig_msg_id: effectiveOrigMsgId || null,
        draft_id: sessionDraftId,
        attachments: serializeAttachmentsForApi(sessionAttachments),
      });

      const replyTargetId = effectiveOrigMsgId;
      if (replyTargetId) {
        store.updateMessageReplied(replyTargetId, true);
      }
      if (sessionDraftId) {
        store.removeMessage(sessionDraftId);
      }

      showToast(`Email sent successfully to ${toVal}!`, "success");

      if (window.opener && !window.opener.closed) {
        try {
          window.opener.postMessage(
            {
              type: "UNDINE_MAIL_SENT",
              draftId: sessionDraftId,
              origMsgId: replyTargetId || null,
            },
            window.location.origin !== "null" ? window.location.origin : "*"
          );
        } catch {
          // ignore
        }
      }

      if (isStandalone) {
        savedSnapshot = getDraftSnapshot();
        setTimeout(() => {
          window.close();
        }, 500);
      } else {
        savedSnapshot = getDraftSnapshot();
        closeInternalEditor();

        // Refresh folder counts and message list
        try {
          const folders = await fetchFolders();
          store.setFolders(folders);
          const currentFolderId = store.getState().selectedFolderId;
          if (currentFolderId) {
            const msgs = await fetchMessages(currentFolderId);
            store.setMessages(msgs);
          }
        } catch {
          // ignore
        }
      }
    } catch (err) {
      showToast(`Send failed: ${err.message}`, "error");
      sendBtn.disabled = false;
      sendBtn.innerText = "📤 Send Email (Ctrl+Enter)";
    }
  }

  sendBtn.addEventListener("click", triggerSend);

  function getDraftSnapshot() {
    return JSON.stringify({
      to: toInput.value,
      cc: ccInput.value,
      subject: subjectInput.value,
      inReplyTo: inReplyToInput ? inReplyToInput.value : "",
      body: bodyTextarea.value,
      attachments: sessionAttachments.map((att) => ({
        filename: att.filename || "",
        content_type: att.content_type || "",
        size: Number(att.size) || 0,
        content_base64: att.content_base64 || "",
        source_message_id: att.source_message_id ?? null,
        source_attachment_index: att.source_attachment_index ?? null,
      })),
    });
  }

  let savedSnapshot = getDraftSnapshot();
  let isUnsavedPromptOpen = false;

  function isDraftDirty() {
    return getDraftSnapshot() !== savedSnapshot;
  }

  // Event: Save Draft (reusable by Save Draft button and Save & Close confirmation)
  async function performSaveDraft() {
    saveDraftBtn.disabled = true;
    saveDraftBtn.innerText = "⏳ Saving...";

    try {
      const { effectiveInReplyTo, effectiveReferences } = getThreadingHeaders();
      const res = await saveDraft({
        to_addr: toInput.value.trim(),
        cc_addr: ccInput.value.trim() || null,
        subject: subjectInput.value.trim(),
        body_text: bodyTextarea.value,
        in_reply_to: effectiveInReplyTo || null,
        references: effectiveReferences || null,
        draft_id: sessionDraftId,
        attachments: serializeAttachmentsForApi(sessionAttachments),
      });

      if (res && res.db_id) {
        sessionDraftId = res.db_id;
        if (Array.isArray(res.attachments)) {
          sessionAttachments = res.attachments.map((att, idx) => ({
            filename: att.filename || `attachment-${idx + 1}`,
            content_type: att.content_type || "",
            size: Number(att.size) || 0,
            content_base64: "",
            source_message_id: res.db_id,
            source_attachment_index: att.index != null ? att.index : idx,
          }));
          renderAttachmentsUI();
        }
      }

      savedSnapshot = getDraftSnapshot();
      showToast("Draft saved to 'Drafts' folder!", "success");
      saveDraftBtn.disabled = false;
      saveDraftBtn.innerText = "💾 Save Draft";

      if (window.opener && !window.opener.closed) {
        try {
          window.opener.postMessage(
            {
              type: "UNDINE_DRAFT_SAVED",
              draftId: sessionDraftId,
            },
            window.location.origin !== "null" ? window.location.origin : "*"
          );
        } catch {
          // ignore
        }
      }

      // Refresh folders and message list in this window
      try {
        const folders = await fetchFolders();
        store.setFolders(folders);
        const currentFolderId = store.getState().selectedFolderId;
        if (currentFolderId) {
          const msgs = await fetchMessages(currentFolderId);
          store.setMessages(msgs);
        }
      } catch {
        // Ignored if folders/store not loaded in standalone window
      }
      return true;
    } catch (err) {
      showToast(`Save draft failed: ${err.message}`, "error");
      saveDraftBtn.disabled = false;
      saveDraftBtn.innerText = "💾 Save Draft";
      return false;
    }
  }

  saveDraftBtn.addEventListener("click", performSaveDraft);

  // Event: Hand off to External Editor
  externalBtn.addEventListener("click", async () => {
    try {
      showToast("Launching external editor...", "info");
      await openEditor(
        origMsgId || "",
        notes,
        "",
        bodyTextarea.value,
        toInput.value.trim(),
        ccInput.value.trim() || null,
        subjectInput.value.trim()
      );
      savedSnapshot = getDraftSnapshot();
      if (isStandalone) {
        window.close();
      } else {
        closeInternalEditor();
      }
      showToast("Launched external editor", "success");
    } catch (err) {
      showToast(`External editor failed: ${err.message}`, "error");
    }
  });

  function forceCloseEditor() {
    savedSnapshot = getDraftSnapshot();
    if (isStandalone) {
      window.close();
    } else {
      closeInternalEditor();
    }
  }

  function showUnsavedClosePrompt() {
    if (isUnsavedPromptOpen) return;
    isUnsavedPromptOpen = true;

    const promptBackdrop = document.createElement("div");
    promptBackdrop.className = "composer-unsaved-backdrop";
    promptBackdrop.id = "composer-unsaved-backdrop";
    promptBackdrop.innerHTML = `
      <div class="composer-unsaved-dialog" role="dialog" aria-modal="true" aria-labelledby="composer-unsaved-title">
        <div class="composer-unsaved-header">
          <h4 id="composer-unsaved-title">Unsaved Draft Changes</h4>
        </div>
        <div class="composer-unsaved-body">
          This draft has unsaved modifications. Would you like to save it to Drafts before closing?
        </div>
        <div class="composer-unsaved-actions">
          <button type="button" class="composer-btn secondary" id="btn-unsaved-cancel">Cancel</button>
          <button type="button" class="composer-btn danger" id="btn-unsaved-discard">🗑️ Discard &amp; Close</button>
          <button type="button" class="composer-btn primary" id="btn-unsaved-save">💾 Save &amp; Close</button>
        </div>
      </div>
    `;

    modalEl.appendChild(promptBackdrop);

    const saveCloseBtn = promptBackdrop.querySelector("#btn-unsaved-save");
    const discardBtn = promptBackdrop.querySelector("#btn-unsaved-discard");
    const cancelBtn = promptBackdrop.querySelector("#btn-unsaved-cancel");

    const dismissPrompt = () => {
      isUnsavedPromptOpen = false;
      window.removeEventListener("keydown", promptKeyHandler, true);
      promptBackdrop.remove();
      bodyTextarea.focus();
    };

    const promptKeyHandler = (ev) => {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        dismissPrompt();
      }
    };
    window.addEventListener("keydown", promptKeyHandler, true);

    cancelBtn?.addEventListener("click", dismissPrompt);
    promptBackdrop.addEventListener("click", (ev) => {
      if (ev.target === promptBackdrop) {
        dismissPrompt();
      }
    });

    discardBtn?.addEventListener("click", () => {
      isUnsavedPromptOpen = false;
      window.removeEventListener("keydown", promptKeyHandler, true);
      promptBackdrop.remove();
      forceCloseEditor();
    });

    saveCloseBtn?.addEventListener("click", async () => {
      saveCloseBtn.disabled = true;
      discardBtn.disabled = true;
      cancelBtn.disabled = true;
      saveCloseBtn.innerText = "⏳ Saving...";
      const ok = await performSaveDraft();
      isUnsavedPromptOpen = false;
      window.removeEventListener("keydown", promptKeyHandler, true);
      promptBackdrop.remove();
      if (ok) {
        forceCloseEditor();
      } else {
        bodyTextarea.focus();
      }
    });

    saveCloseBtn?.focus();
  }

  // Close handlers (guard against losing unsaved changes on Esc or Close click)
  const handleEditorClose = () => {
    if (isDraftDirty()) {
      showUnsavedClosePrompt();
      return;
    }
    forceCloseEditor();
  };

  closeBtn.addEventListener("click", handleEditorClose);

  // Global key listener for Esc inside modal/standalone
  const escHandler = (e) => {
    if (e.key === "Escape") {
      if (isUnsavedPromptOpen) {
        return;
      }
      e.preventDefault();
      handleEditorClose();
    }
  };
  window.addEventListener("keydown", escHandler);
  modalEl._escHandler = escHandler;

  if (isStandalone) {
    const beforeUnloadHandler = (e) => {
      if (isDraftDirty()) {
        e.preventDefault();
        e.returnValue = "";
      }
    };
    window.addEventListener("beforeunload", beforeUnloadHandler);
    modalEl._beforeUnloadHandler = beforeUnloadHandler;
  }
}

export function closeInternalEditor() {
  if (activeModal) {
    if (activeModal._escHandler) {
      window.removeEventListener("keydown", activeModal._escHandler);
    }
    if (activeModal._beforeUnloadHandler) {
      window.removeEventListener("beforeunload", activeModal._beforeUnloadHandler);
    }
    if (typeof activeModal._unsubConfig === "function") {
      activeModal._unsubConfig();
    }
    activeModal.remove();
    activeModal = null;
  }
}

/**
 * Parse a comma-separated email recipient list, respecting quoted strings and angle brackets.
 */
export function parseRecipients(headerStr) {
  if (!headerStr || typeof headerStr !== "string") return [];
  const entries = [];
  let current = "";
  let inQuotes = false;
  let inAngle = false;

  for (let i = 0; i < headerStr.length; i++) {
    const char = headerStr[i];
    if (char === '"' && !inAngle) {
      inQuotes = !inQuotes;
      current += char;
    } else if (char === "<" && !inQuotes) {
      inAngle = true;
      current += char;
    } else if (char === ">" && !inQuotes) {
      inAngle = false;
      current += char;
    } else if (char === "," && !inQuotes && !inAngle) {
      const trimmed = current.trim();
      if (trimmed) entries.push(trimmed);
      current = "";
    } else {
      current += char;
    }
  }
  const lastTrimmed = current.trim();
  if (lastTrimmed) entries.push(lastTrimmed);
  return entries;
}

/**
 * Extract bare email address from an RFC822 address token (e.g. "Name <addr@dom.com>" -> "addr@dom.com").
 */
export function extractEmailAddress(entry) {
  if (!entry || typeof entry !== "string") return "";
  const match = entry.match(/<([^>]+)>/);
  if (match) {
    return match[1].trim().toLowerCase();
  }
  return entry.trim().toLowerCase();
}

/**
 * Build To and Cc recipient strings for replying to an LKML message.
 *
 * - To: The author of the original message (from_name <from_addr> or from_addr).
 * - Cc: All other recipients from To and Cc headers, excluding the author,
 *       current user email, and stable@vger.kernel.org / stable@kernel.org.
 */
export function buildReplyRecipients(msg, userEmail = "") {
  if (!msg) return { to: "", cc: "" };

  const fromName = (msg.from_name || "").trim();
  const fromAddr = (msg.from_addr || "").trim();
  const cleanSender = extractEmailAddress(fromAddr);

  let toAddr = "";
  if (fromName && fromAddr) {
    toAddr = `${fromName} <${fromAddr}>`;
  } else {
    toAddr = fromAddr || fromName;
  }

  const cleanUser = extractEmailAddress(userEmail);
  const excluded = new Set([
    cleanSender,
    cleanUser,
    "stable@vger.kernel.org",
    "stable@kernel.org",
  ]);
  excluded.delete("");

  const headerTo = msg.to_addr || "";
  const headerCc = msg.cc_addr || "";

  const allEntries = [
    ...parseRecipients(headerTo),
    ...parseRecipients(headerCc),
  ];

  const seen = new Set();
  const ccParts = [];

  for (const entry of allEntries) {
    const email = extractEmailAddress(entry);
    if (!email || excluded.has(email) || seen.has(email)) {
      continue;
    }
    seen.add(email);
    ccParts.push(entry);
  }

  return {
    to: toAddr,
    cc: ccParts.join(", "),
  };
}

/**
 * Open the internal editor pre-populated with quote from the active message.
 */
export async function openReplyForMessage(msg, notes = []) {
  if (!msg) return;

  const rawNotesList = notes && notes.length > 0 ? notes : store.getNotesList();
  const notesList = rawNotesList.map((n) => ({
    ...n,
    text: wrapCommentText(n.text, DEFAULT_WRAP_COLUMNS),
  }));

  // Determine recipients from mail headers
  const cfg = store.getState().config;
  const userEmail = cfg?.from_email || cfg?.smtp?.from_email || "";
  const { to: toAddr, cc: ccAddr } = buildReplyRecipients(msg, userEmail);

  // Determine subject
  const cleanSubj = (msg.subject || "").trim();
  const subject = cleanSubj.toLowerCase().startsWith("re:") ? cleanSubj : `Re: ${cleanSubj}`;

  // Build In-Reply-To and References
  const inReplyTo = msg.message_id ? `<${msg.message_id}>` : "";
  const refs = [msg.references_header, msg.message_id ? `<${msg.message_id}>` : ""]
    .filter(Boolean)
    .join(" ");

  // Default body with review quote
  let quoteBody = "";
  try {
    const targetId = msg.id != null ? String(msg.id) : msg.message_id;
    const quoteRes = await previewQuote(targetId, notesList, "");
    if (quoteRes && quoteRes.quote_text) {
      quoteBody = wrapReplyBodyComments(quoteRes.quote_text, DEFAULT_WRAP_COLUMNS);
    }
  } catch (e) {
    console.warn("Could not preview quote:", e);
  }

  // Fallback quote if preview was empty or failed
  if (!quoteBody || !quoteBody.trim()) {
    const author = msg.from_name ? `${msg.from_name} <${msg.from_addr}>` : (msg.from_addr || "");
    const dateStr = msg.date || "recently";
    const quoted = (msg.body_plain || "").split("\n").map((l) => (l ? `> ${l}` : ">")).join("\n");
    quoteBody = `On ${dateStr}, ${author} wrote:\n${quoted}\n\n`;
  }

  openInternalEditor({
    to: toAddr,
    cc: ccAddr,
    subject: subject,
    body: quoteBody,
    inReplyTo: inReplyTo,
    references: refs,
    origMsgId: msg.message_id,
    notes: notesList,
  });
}

/**
 * Open the internal editor pre-populated with forward template from the active message.
 */
export async function openForwardForMessage(msg) {
  if (!msg) return;

  const cleanSubj = (msg.subject || "").trim();
  const subject = cleanSubj.toLowerCase().startsWith("fwd:") ? cleanSubj : `Fwd: ${cleanSubj}`;

  const fromStr = msg.from_name ? `${msg.from_name} <${msg.from_addr}>` : (msg.from_addr || "");
  const toStr = msg.to_addr || "";
  const ccStr = msg.cc_addr || "";
  const dateStr = msg.date || "";
  const subjStr = msg.subject || "";

  let fwdHeader = `\n---------- Forwarded message ---------\n` +
    `From: ${fromStr}\n` +
    `Date: ${dateStr}\n` +
    `Subject: ${subjStr}\n` +
    `To: ${toStr}\n` +
    (ccStr ? `Cc: ${ccStr}\n` : "") +
    `\n`;

  const body = fwdHeader + (msg.body_plain || "");
  const initialAttachments = (msg.attachments || []).map((att, idx) => ({
    filename: att.filename || `attachment-${idx + 1}`,
    content_type: att.content_type || "",
    size: Number(att.size) || 0,
    content_base64: "",
    source_message_id: msg.id != null ? msg.id : null,
    source_attachment_index: att.index != null ? att.index : idx,
  }));

  openInternalEditor({
    to: "",
    cc: "",
    subject: subject,
    body: body,
    inReplyTo: "",
    references: "",
    origMsgId: "",
    notes: [],
    attachments: initialAttachments,
  });
}

/**
 * Open the internal editor pre-populated with draft message for re-editing.
 */
export function openEditForMessage(msg) {
  if (!msg) return;

  const toAddr = msg.to_addr || "";
  const ccAddr = msg.cc_addr || "";
  const subject = msg.subject || "";
  const body = msg.body_plain || "";
  const inReplyTo = msg.in_reply_to ? (msg.in_reply_to.startsWith("<") ? msg.in_reply_to : `<${msg.in_reply_to}>`) : "";
  const refs = msg.references_header || "";
  const parentMsgId = msg.in_reply_to ? msg.in_reply_to.replace(/^<+|>+$/g, "").trim() : "";
  const initialAttachments = (msg.attachments || []).map((att, idx) => ({
    filename: att.filename || `attachment-${idx + 1}`,
    content_type: att.content_type || "",
    size: Number(att.size) || 0,
    content_base64: "",
    source_message_id: msg.id != null ? msg.id : null,
    source_attachment_index: att.index != null ? att.index : idx,
  }));

  openInternalEditor({
    to: toAddr,
    cc: ccAddr,
    subject: subject,
    body: body,
    inReplyTo: inReplyTo,
    references: refs,
    origMsgId: parentMsgId,
    draftId: msg.id != null ? msg.id : null,
    notes: [],
    attachments: initialAttachments,
    title: "Edit Draft (Internal Editor)",
    titleIcon: "✏️",
  });
}

/**
 * Open the internal editor for composing a new message from scratch.
 */
export function openNewMessage({ to = "", cc = "", subject = "", body = "" } = {}) {
  const cfg = store.getState().config;
  let defaultBody = body;
  if (!defaultBody) {
    if (cfg?.signature) {
      defaultBody = `\n\n-- \n${cfg.signature}\n`;
    } else {
      defaultBody = "";
    }
  }

  openInternalEditor({
    to,
    cc,
    subject,
    body: defaultBody,
    inReplyTo: "",
    references: "",
    origMsgId: "",
    notes: [],
    title: "New Message (Internal Editor)",
    titleIcon: "✏️",
  });
}

function escapeHtml(str) {
  if (str == null || str === "") return "";
  return String(str).replace(/[&<>"']/g, (m) => ({
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;",
  }[m]));
}

function escapeAttr(str) {
  return escapeHtml(str);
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
