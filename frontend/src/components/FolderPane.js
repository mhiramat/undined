/**
 * FolderPane: Left sidebar displaying synchronized Maildir folders, unread counts,
 * and a Mailboxes hamburger menu for account-level actions.
 */

import { store } from "../store.js";
import { syncFullFolderSummaries, syncTodoFromPatchwork, fetchMessages, fetchFolders, fetchSeriesList, fetchSyncStatus, cancelFolderSync, fetchAiReviewStatus, startGmailAuth, logoutGmailAuth } from "../api.js";
import { escapeAttr, escapeHtml, sanitizeHttpUrl } from "../linkify.js";
import {
  EVENT_CONFIG_LOADED,
  EVENT_FOLDERS_UPDATED,
  EVENT_FOLDER_SELECTED,
  EVENT_GMAIL_AUTH_UPDATED,
  EVENT_MESSAGE_READ_UPDATED,
  EVENT_FOLDER_SYNC_STARTED,
  EVENT_FOLDER_SYNC_FINISHED,
  EVENT_FOLDER_SYNC_PROGRESS,
  EVENT_AI_REVIEW_STATE_CHANGED,
  EVENT_SERIES_LIST_UPDATED,
  EVENT_SERIES_PROGRESS_UPDATED,
  EVENT_MESSAGE_SELECTED,
  EVENT_MESSAGE_DETAIL_LOADED,
  FOLDER_AI_REVIEWS,
  FOLDER_DRAFTS,
} from "../constants.js";

function showToast(message, type = "success") {
  const container = document.getElementById("toast-container");
  if (!container) return;
  const toast = document.createElement("div");
  toast.className = `toast ${type}`;
  toast.innerText = message;
  container.appendChild(toast);
  setTimeout(() => toast.remove(), 4000);
}

function formatGmailStatusLabel(gmail) {
  const state = gmail?.auth_state || "unauthenticated";
  switch (state) {
    case "authenticated": {
      const email = gmail?.authenticated_email ? ` (${gmail.authenticated_email})` : "";
      return `Authenticated${email}`;
    }
    case "needs_reauth":
      return "Re-auth required";
    case "auth_in_progress":
      return "Authorizing...";
    case "unconfigured":
      return "Unconfigured";
    case "unauthenticated":
      return "Unauthenticated";
    default:
      return "Disabled";
  }
}

export function renderFolderPane(container) {
  let isMenuOpen = false;
  let isSyncingTodo = false;
  let gmailAuthUrl = "";
  let gmailPopupBlocked = false;
  let isGmailAuthBusy = false;

  async function triggerGmailAuth() {
    if (isGmailAuthBusy) return;
    isGmailAuthBusy = true;
    isMenuOpen = false;
    update();
    try {
      const res = await startGmailAuth();
      const safeUrl = sanitizeHttpUrl(res?.auth_url);
      if (!safeUrl) {
        showToast("Invalid Gmail authorization URL received from server.", "error");
        return;
      }
      gmailAuthUrl = safeUrl;
      const curGmail = store.getGmailAuthStatus() || { enabled: true };
      store.setGmailAuthStatus({
        ...curGmail,
        auth_state: "auth_in_progress",
      });
      const popup = typeof window !== "undefined" && typeof window.open === "function"
        ? window.open(safeUrl, "_blank", "noopener,noreferrer")
        : null;
      if (!popup) {
        gmailPopupBlocked = true;
        showToast("Popup blocked. Open the Gmail login link in the sidebar.", "warning");
      } else {
        gmailPopupBlocked = false;
        showToast("Complete Gmail authorization in the opened browser tab.", "info");
      }
    } catch (err) {
      showToast(err?.message || "Failed to start Gmail authentication", "error");
    } finally {
      isGmailAuthBusy = false;
      update();
    }
  }

  async function triggerGmailLogout() {
    if (isGmailAuthBusy) return;
    isGmailAuthBusy = true;
    isMenuOpen = false;
    update();
    try {
      const updated = await logoutGmailAuth(false);
      gmailAuthUrl = "";
      gmailPopupBlocked = false;
      store.setGmailAuthStatus(updated);
      showToast("Signed out of Gmail.", "info");
    } catch (err) {
      showToast(err?.message || "Failed to sign out of Gmail", "error");
    } finally {
      isGmailAuthBusy = false;
      update();
    }
  }

  function update() {
    const { folders, selectedFolderId, config } = store.getState();
    const selectedFolder = folders.find((f) => f.id === selectedFolderId);
    const isRemoteFolder = Boolean(
      selectedFolder &&
      (selectedFolder.is_imap || selectedFolder.sync_provider === "imap" || selectedFolder.sync_provider === "gmail")
    );
    const isTodo = Boolean(selectedFolder && selectedFolder.name === "TODO");
    const isSyncing = selectedFolder ? store.isFolderSyncing(selectedFolder.id) : false;

    const gmail = config?.gmail || null;
    const gmailEnabled = Boolean(gmail?.enabled);
    const gmailState = gmail?.auth_state || (gmailEnabled ? "unauthenticated" : "disabled");
    if (!gmailEnabled || gmailState !== "auth_in_progress") {
      gmailAuthUrl = "";
      gmailPopupBlocked = false;
    }

    let dropdownHtml = "";
    if (isMenuOpen) {
      let itemsHtml = "";

      if (gmailEnabled) {
        const isReauthLabel = gmailState === "needs_reauth" || gmailState === "authenticated";
        const authBtnLabel = isReauthLabel ? "Re-authenticate Gmail" : "Authenticate Gmail";
        const authBtnIcon = isReauthLabel ? "🔄" : "🔑";
        const authDisabled = gmailState === "unconfigured" || isGmailAuthBusy;
        const canLogout =
          gmailState === "authenticated" ||
          gmailState === "needs_reauth" ||
          gmailState === "auth_in_progress" ||
          Boolean(gmail?.authenticated_email);

        itemsHtml += `
          <div class="gmail-auth-status-row ${escapeAttr(gmailState)}" id="gmail-auth-status-row">
            <span>Gmail: ${escapeHtml(formatGmailStatusLabel(gmail))}</span>
          </div>
          <button type="button" class="mailbox-dropdown-item${authDisabled ? " disabled" : ""}" id="btn-gmail-auth-menu"${authDisabled ? " disabled" : ""}>
            <span style="font-size: 13px;">${authBtnIcon}</span>
            <span>${authBtnLabel}</span>
          </button>
        `;
        if (canLogout) {
          itemsHtml += `
            <button type="button" class="mailbox-dropdown-item${isGmailAuthBusy ? " disabled" : ""}" id="btn-gmail-logout-menu"${isGmailAuthBusy ? " disabled" : ""}>
              <span style="font-size: 13px;">🔒</span>
              <span>Sign out Gmail</span>
            </button>
          `;
        }
        itemsHtml += `<div class="mailbox-dropdown-divider"></div>`;
      }

      // Include option to sync email summaries only when selected mailbox is remote (IMAP or Gmail)
      if (isRemoteFolder) {
        if (isSyncing) {
          const progress = store.getFolderSyncProgress(selectedFolder.id);
          let syncBtnLabel = "Syncing summaries...";
          if (progress && progress.total > 0) {
            const pct = Math.round((progress.synced / progress.total) * 100);
            syncBtnLabel = `Syncing: ${progress.synced}/${progress.total} (${pct}%)`;
          } else if (progress && progress.synced > 0) {
            syncBtnLabel = `Synced ${progress.synced} summaries...`;
          }
          itemsHtml += `
            <button type="button" class="mailbox-dropdown-item disabled" id="btn-download-full-summaries" disabled>
              <span class="spinner" style="font-size: 13px;">🔄</span>
              <span>${escapeHtml(syncBtnLabel)}</span>
            </button>
            <button type="button" class="mailbox-dropdown-item" id="btn-cancel-sync-menu">
              <span style="font-size: 13px; color: var(--accent-red);">✕</span>
              <span style="color: var(--accent-red);">Cancel summary sync</span>
            </button>
            <div class="mailbox-dropdown-divider"></div>
          `;
        } else {
          itemsHtml += `
            <button type="button" class="mailbox-dropdown-item" id="btn-download-full-summaries">
              <span style="font-size: 13px;">🔄</span>
              <span>Sync email summaries</span>
            </button>
            <div class="mailbox-dropdown-divider"></div>
          `;
        }
      }

      // Include option to sync delegated patches from Patchwork when selected mailbox is TODO
      if (isTodo) {
        if (isSyncingTodo) {
          itemsHtml += `
            <button type="button" class="mailbox-dropdown-item disabled" id="btn-sync-todo-patchwork" disabled>
              <span class="spinner" style="font-size: 13px;">🔄</span>
              <span>Syncing TODO from patchwork...</span>
            </button>
            <div class="mailbox-dropdown-divider"></div>
          `;
        } else {
          itemsHtml += `
            <button type="button" class="mailbox-dropdown-item" id="btn-sync-todo-patchwork">
              <span style="font-size: 13px;">🧩</span>
              <span>Sync TODO from patchwork</span>
            </button>
            <div class="mailbox-dropdown-divider"></div>
          `;
        }
      }

      itemsHtml += `
        <button type="button" class="mailbox-dropdown-item" id="btn-refresh-mailboxes">
          <span style="font-size: 13px;">🔄</span>
          <span>Refresh mailboxes</span>
        </button>
      `;

      dropdownHtml = `
        <div class="mailbox-dropdown" id="mailbox-dropdown">
          ${itemsHtml}
        </div>
      `;
    }

    const renderFolderItem = (f) => {
      const isActive = f.id === selectedFolderId ? "active" : "";
      const isVirtual = Boolean(f.is_virtual);
      const isFolderSyncing = !isVirtual && store.isFolderSyncing(f.id);
      const progress = !isVirtual ? store.getFolderSyncProgress(f.id) : null;
      const unreadBadge = f.unread_count > 0 ? `<span class="unread-badge">${f.unread_count}</span>` : "";
      const virtualIcon = isVirtual
        ? `<span class="virtual-folder-icon" title="Virtual mailbox aggregating replies to your emails">↩</span>`
        : "";
      let remoteBadge = "";
      if (f.sync_provider === "gmail") {
        remoteBadge = `<span class="folder-provider-badge" data-sync-provider="gmail" style="font-size: 10px; color: var(--text-muted); margin-left: 4px;" title="Synced via Gmail REST API">☁</span>`;
      } else if (f.sync_provider === "imap" || f.is_imap) {
        remoteBadge = `<span class="folder-provider-badge" data-sync-provider="imap" style="font-size: 10px; color: var(--text-muted); margin-left: 4px;" title="Synced via IMAP">☁</span>`;
      }
      let syncingBadge = "";
      if (isFolderSyncing) {
        if (progress && progress.total > 0) {
          const pct = Math.round((progress.synced / progress.total) * 100);
          syncingBadge = `<span class="folder-sync-badge" title="Syncing summaries: ${progress.synced} of ${progress.total} (${pct}%)"><span class="spinner" style="font-size: 10px;">🔄</span> ${progress.synced}/${progress.total}</span>`;
        } else if (progress && progress.synced > 0) {
          syncingBadge = `<span class="folder-sync-badge" title="Synced ${progress.synced} summaries"><span class="spinner" style="font-size: 10px;">🔄</span> ${progress.synced}</span>`;
        } else {
          syncingBadge = `<span class="folder-syncing-icon spinner" title="Syncing summaries..." style="margin-left: 5px; font-size: 11px;">🔄</span>`;
        }
      } else if (f.name === "TODO" && isSyncingTodo) {
        syncingBadge = `<span class="folder-syncing-icon spinner" title="Syncing TODO from Patchwork..." style="margin-left: 5px; font-size: 11px;">🔄</span>`;
      } else if ((f.name === FOLDER_AI_REVIEWS || f.name === "AI-reviews") && store.isAiReviewActive()) {
        syncingBadge = `<span class="folder-syncing-icon spinner" title="AI Review in progress..." style="margin-left: 5px; font-size: 11px;">🔄</span>`;
      } else if ((f.name === FOLDER_DRAFTS || f.name === "Drafts") && store.isAnySeriesSending()) {
        syncingBadge = `<span class="folder-syncing-icon spinner-hourglass" title="Sending patch series..." style="margin-left: 5px; font-size: 11px;">⏳</span>`;
      }
      return `
        <li class="folder-item ${isVirtual ? "virtual-folder-item " : ""}${isActive}" data-id="${f.id}">
          <span class="folder-name">${virtualIcon}${escapeHtml(f.name)}${remoteBadge}${syncingBadge}</span>
          ${unreadBadge}
        </li>
      `;
    };

    const virtualFolders = folders.filter((f) => f.is_virtual);
    const realFolders = folders.filter((f) => !f.is_virtual);

    let gmailBannerHtml = "";
    if (
      gmailEnabled &&
      (gmailState === "unauthenticated" ||
        gmailState === "needs_reauth" ||
        gmailState === "unconfigured" ||
        gmailState === "auth_in_progress")
    ) {
      let bannerClass = "warning";
      let bannerText = "Gmail is not authenticated.";
      let bannerBtnHtml = `<button type="button" class="gmail-auth-banner-btn" id="btn-gmail-banner-auth"${isGmailAuthBusy ? " disabled" : ""}>🔑 Authenticate Gmail</button>`;

      if (gmailState === "needs_reauth") {
        bannerClass = "error";
        bannerText = "Gmail re-authentication required.";
        bannerBtnHtml = `<button type="button" class="gmail-auth-banner-btn" id="btn-gmail-banner-auth"${isGmailAuthBusy ? " disabled" : ""}>🔄 Re-authenticate Gmail</button>`;
      } else if (gmailState === "unconfigured") {
        bannerClass = "warning";
        bannerText = "Gmail OAuth credentials are missing in config.";
        bannerBtnHtml = "";
      } else if (gmailState === "auth_in_progress") {
        bannerClass = "info";
        bannerText = "Waiting for Gmail authorization in browser...";
        bannerBtnHtml = `<button type="button" class="gmail-auth-banner-btn" id="btn-gmail-banner-auth"${isGmailAuthBusy ? " disabled" : ""}>🔄 Re-authenticate Gmail</button>`;
      }

      const lastErrorHtml = gmail?.last_error
        ? `<div class="gmail-auth-banner-text" style="color: var(--accent-red);">${escapeHtml(gmail.last_error)}</div>`
        : "";

      let fallbackHtml = "";
      const safeFallbackUrl = sanitizeHttpUrl(gmailAuthUrl);
      if (safeFallbackUrl) {
        const promptText = gmailPopupBlocked
          ? "Popup blocked. Open link or copy URL:"
          : "Authorization link:";
        fallbackHtml = `
          <div class="gmail-auth-fallback" id="gmail-auth-fallback">
            <span>${promptText}</span>
            <a id="gmail-auth-fallback-link" href="${escapeAttr(safeFallbackUrl)}" target="_blank" rel="noopener noreferrer">Open Gmail login</a>
            <button type="button" class="gmail-auth-copy-btn" id="btn-gmail-copy-url">Copy URL</button>
          </div>
        `;
      }

      gmailBannerHtml = `
        <div class="gmail-auth-banner ${bannerClass}" id="gmail-auth-banner" data-auth-state="${escapeAttr(gmailState)}">
          <div class="gmail-auth-banner-text">${escapeHtml(bannerText)}</div>
          ${lastErrorHtml}
          ${bannerBtnHtml}
          ${fallbackHtml}
        </div>
      `;
    }

    let html = `
      <div class="folder-header">
        <span>Mailboxes</span>
        <div class="folder-header-menu">
          <button type="button" class="mailbox-menu-btn ${isMenuOpen ? "active" : ""}" id="mailbox-menu-toggle" title="Mailbox options" aria-label="Mailbox options">
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round">
              <line x1="3" y1="6" x2="21" y2="6"></line>
              <line x1="3" y1="12" x2="21" y2="12"></line>
              <line x1="3" y1="18" x2="21" y2="18"></line>
            </svg>
          </button>
          ${dropdownHtml}
        </div>
      </div>
      ${gmailBannerHtml}
    `;

    if (virtualFolders.length > 0) {
      html += `<ul class="folder-list virtual-folder-list">`;
      for (const f of virtualFolders) {
        html += renderFolderItem(f);
      }
      html += `</ul><div class="folder-section-divider"></div>`;
    }

    html += `<ul class="folder-list">`;
    for (const f of realFolders) {
      html += renderFolderItem(f);
    }
    html += `</ul>`;
    container.innerHTML = html;

    // Attach hamburger toggle
    const toggleBtn = container.querySelector("#mailbox-menu-toggle");
    if (toggleBtn) {
      toggleBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        isMenuOpen = !isMenuOpen;
        update();
      });
    }

    // Position fixed mailbox dropdown relative to toggle button, clamped inside viewport
    const dropdownEl = container.querySelector("#mailbox-dropdown");
    if (toggleBtn && dropdownEl) {
      const rect = toggleBtn.getBoundingClientRect();
      const menuWidth = dropdownEl.offsetWidth || 240;
      const menuHeight = dropdownEl.offsetHeight || 160;
      let top = rect.bottom + 6;
      let left = rect.left;

      if (left + menuWidth > window.innerWidth - 8) {
        left = window.innerWidth - menuWidth - 8;
      }
      if (left < 8) {
        left = 8;
      }
      if (top + menuHeight > window.innerHeight - 8) {
        top = Math.max(8, rect.top - menuHeight - 6);
      }

      dropdownEl.style.top = `${top}px`;
      dropdownEl.style.left = `${left}px`;
    }

    // Attach Gmail Auth action handlers (banner & dropdown menu)
    const btnGmailBannerAuth = container.querySelector("#btn-gmail-banner-auth");
    if (btnGmailBannerAuth) {
      btnGmailBannerAuth.addEventListener("click", (e) => {
        e.stopPropagation();
        return triggerGmailAuth();
      });
    }

    const btnGmailAuthMenu = container.querySelector("#btn-gmail-auth-menu");
    if (btnGmailAuthMenu) {
      btnGmailAuthMenu.addEventListener("click", (e) => {
        e.stopPropagation();
        return triggerGmailAuth();
      });
    }

    const btnGmailLogoutMenu = container.querySelector("#btn-gmail-logout-menu");
    if (btnGmailLogoutMenu) {
      btnGmailLogoutMenu.addEventListener("click", (e) => {
        e.stopPropagation();
        return triggerGmailLogout();
      });
    }

    const btnGmailCopyUrl = container.querySelector("#btn-gmail-copy-url");
    if (btnGmailCopyUrl) {
      btnGmailCopyUrl.addEventListener("click", async (e) => {
        e.stopPropagation();
        const safeUrl = sanitizeHttpUrl(gmailAuthUrl);
        if (!safeUrl) return;
        try {
          if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
            await navigator.clipboard.writeText(safeUrl);
            showToast("Gmail authorization URL copied to clipboard.", "success");
          } else {
            showToast("Copy URL manually from the link.", "info");
          }
        } catch {
          showToast("Failed to copy Gmail authorization URL.", "error");
        }
      });
    }

    // Attach Download Full Summaries button (only rendered if isRemoteFolder)
    const btnDownload = container.querySelector("#btn-download-full-summaries");
    if (btnDownload && selectedFolder) {
      btnDownload.addEventListener("click", async (e) => {
        e.stopPropagation();
        if (store.isFolderSyncing(selectedFolder.id)) {
          return;
        }
        isMenuOpen = false;
        const targetFolderId = selectedFolder.id;
        const targetFolderName = selectedFolder.name;
        store.startFolderSync(targetFolderId);
        update();
        showToast(`Syncing email summaries for "${targetFolderName}"...`, "info");

        // Periodic progress check during email summary sync
        let pollTimer = null;
        let isPolling = false;
        const refreshProgress = async () => {
          if (isPolling) return;
          isPolling = true;
          try {
            const status = await fetchSyncStatus(targetFolderId);
            store.setFolderSyncProgress(targetFolderId, status);
          } catch (e) {
            // Ignore background sync status error
          } finally {
            isPolling = false;
          }
        };

        // Poll progress during long sync
        pollTimer = setInterval(refreshProgress, 2000);

        try {
          const res = await syncFullFolderSummaries(targetFolderId);
          if (pollTimer) {
            clearInterval(pollTimer);
            pollTimer = null;
          }
          if (res.status === "cancelled") {
            showToast(`Summary sync cancelled: ${res.synced_count ?? 0} messages synced.`, "info");
          } else {
            const synced = res.synced_count ?? 0;
            const removed = res.removed_count ?? 0;
            if (synced > 0 && removed > 0) {
              showToast(`Email summaries synced: ${synced} new added, ${removed} removed.`, "success");
            } else if (synced > 0) {
              showToast(`Email summaries synced: ${synced} new messages synced.`, "success");
            } else if (removed > 0) {
              showToast(`Email summaries synced: ${removed} removed message(s) purged.`, "success");
            } else {
              showToast("Email summaries synced: Mailbox is already up to date.", "success");
            }
          }
          const updatedFolders = await fetchFolders();
          store.setFolders(updatedFolders);
          const currentFolderId = store.getState().selectedFolderId;
          if (currentFolderId != null) {
            const msgs = await fetchMessages(currentFolderId);
            store.setMessages(msgs);
            const activeMsg = store.getState().activeMessageDetail;
            if (activeMsg && !msgs.some(m => m.id === activeMsg.id)) {
              store.setActiveMessageDetail(null);
            }
          }
        } catch (err) {
          if (pollTimer) {
            clearInterval(pollTimer);
            pollTimer = null;
          }
          showToast(err.detail || err.message || "Failed to sync email summaries", "error");
        } finally {
          if (pollTimer) {
            clearInterval(pollTimer);
            pollTimer = null;
          }
          store.finishFolderSync(targetFolderId);
          update();
        }
      });
    }

    // Attach Cancel Full Summaries button in menu
    const btnCancelMenu = container.querySelector("#btn-cancel-sync-menu");
    if (btnCancelMenu && selectedFolder) {
      btnCancelMenu.addEventListener("click", async (e) => {
        e.stopPropagation();
        isMenuOpen = false;
        update();
        showToast("Cancelling summary download...", "info");
        try {
          await cancelFolderSync(selectedFolder.id);
        } catch (err) {
          showToast(err.detail || err.message || "Failed to cancel summary sync", "error");
        }
      });
    }

    // Attach Sync TODO from patchwork button
    const btnSyncTodo = container.querySelector("#btn-sync-todo-patchwork");
    if (btnSyncTodo) {
      btnSyncTodo.addEventListener("click", async (e) => {
        e.stopPropagation();
        isSyncingTodo = true;
        update();
        try {
          showToast("Syncing delegated patches from Patchwork...", "info");
          const res = await syncTodoFromPatchwork();
          const count = res.synced_count ?? 0;
          const removed = res.removed_count ?? 0;
          const total = res.total_delegated ?? count;
          if (count > 0 && removed > 0) {
            showToast(`TODO synced: ${count} new added, ${removed} removed patch(es) purged (${total} active).`, "success");
          } else if (count > 0) {
            showToast(`Synced ${count} new delegated patch(es) (${total} active) from Patchwork!`, "success");
          } else if (removed > 0) {
            showToast(`TODO updated: ${removed} removed patch(es) purged (${total} active).`, "success");
          } else {
            showToast(`All ${total} delegated TODO patches are up to date!`, "success");
          }
          const updatedFolders = await fetchFolders();
          store.setFolders(updatedFolders);
          const currentFolderId = store.getState().selectedFolderId;
          if (currentFolderId != null) {
            const msgs = await fetchMessages(currentFolderId);
            store.setMessages(msgs);
          }
        } catch (err) {
          showToast(`Failed to sync TODO: ${err.message}`, "error");
        } finally {
          isSyncingTodo = false;
          isMenuOpen = false;
          update();
        }
      });
    }

    // Attach Refresh Mailboxes button
    const btnRefresh = container.querySelector("#btn-refresh-mailboxes");
    if (btnRefresh) {
      btnRefresh.addEventListener("click", async (e) => {
        e.stopPropagation();
        isMenuOpen = false;
        update();
        try {
          const [updatedFolders, seriesList] = await Promise.all([
            fetchFolders(),
            fetchSeriesList().catch(() => null),
          ]);
          if (seriesList !== null) {
            store.setSeriesList(seriesList);
          }
          store.setFolders(updatedFolders);
          const currentFolderId = store.getState().selectedFolderId;
          if (currentFolderId != null) {
            const msgs = await fetchMessages(currentFolderId);
            store.setMessages(msgs);
          }
          showToast("Mailboxes refreshed.", "success");
        } catch (err) {
          showToast("Failed to refresh mailboxes", "error");
        }
      });
    }

    // Attach folder click handlers
    container.querySelectorAll(".folder-item").forEach((el) => {
      el.addEventListener("click", () => {
        const id = parseInt(el.getAttribute("data-id"), 10);
        isMenuOpen = false;
        store.selectFolder(id);
      });
    });
  }

  // Close dropdown on click outside
  document.addEventListener("click", (e) => {
    if (isMenuOpen && !container.querySelector(".folder-header-menu")?.contains(e.target)) {
      isMenuOpen = false;
      update();
    }
  });

  window.addEventListener("resize", () => {
    if (isMenuOpen) {
      isMenuOpen = false;
      update();
    }
  });

  container.addEventListener("scroll", () => {
    if (isMenuOpen) {
      isMenuOpen = false;
      update();
    }
  }, { passive: true });

  store.subscribe((event) => {
    if (
      event === EVENT_CONFIG_LOADED ||
      event === EVENT_GMAIL_AUTH_UPDATED ||
      event === EVENT_FOLDERS_UPDATED ||
      event === EVENT_FOLDER_SELECTED ||
      event === EVENT_MESSAGE_READ_UPDATED ||
      event === EVENT_FOLDER_SYNC_STARTED ||
      event === EVENT_FOLDER_SYNC_FINISHED ||
      event === EVENT_FOLDER_SYNC_PROGRESS ||
      event === EVENT_AI_REVIEW_STATE_CHANGED ||
      event === EVENT_SERIES_LIST_UPDATED ||
      event === EVENT_SERIES_PROGRESS_UPDATED
    ) {
      if (event === EVENT_FOLDERS_UPDATED || event === EVENT_FOLDER_SELECTED) {
        isMenuOpen = false;
      }
      update();
    }
  });

  // On mount, check if there is an in-flight review to hydrate initial store state
  fetchAiReviewStatus()
    .then((status) => {
      if (status) {
        const isJobActive = Boolean(
          status.is_running &&
          status.status !== "completed" &&
          status.status !== "error" &&
          status.status !== "cancelled" &&
          status.status !== "idle"
        );
        store.setAiReviewState({
          isRunning: Boolean(status.is_running),
          messageId: isJobActive ? (status.active_message_id || null) : null,
          activeReviewDbId: isJobActive ? (status.active_review_db_id || null) : null,
          status: status.status || "idle",
          error: status.error || null,
          output: status.output || null,
          queue: status.queue || [],
        });
      }
    })
    .catch(() => {});

  update();
}
