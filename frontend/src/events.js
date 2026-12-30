/**
 * Server-Sent Events (SSE) notification channel for Project Undine.
 * Receives real-time invalidation events and triggers debounced REST re-fetching.
 */

import { fetchConfig, fetchFolders, fetchMessages, fetchMessageDetail, fetchMessageComments, fetchSeriesList, fetchGmailAuthStatus, setCachedMessageDetail, invalidateMessageDetailCache, clearMessageDetailCache, isEventSuppressed } from "./api.js";
import { getCachedTags, getTagPriorityRank } from "./tags.js";

function showToast(message, type = "info") {
  if (typeof document === "undefined") return;
  const container = document.getElementById("toast-container");
  if (!container) return;
  const toast = document.createElement("div");
  toast.className = `toast ${type}`;
  toast.innerText = message;
  container.appendChild(toast);
  setTimeout(() => toast.remove(), 4000);
}

// Debounce utility to coalesce burst notifications (e.g., multiple emails or comments)
export function debounce(fn, delayMs = 300) {
  let timer = null;
  return (...args) => {
    clearTimeout(timer);
    timer = setTimeout(() => fn(...args), delayMs);
  };
}

export class NotificationChannel {
  constructor(appStore) {
    this.store = appStore;
    this.es = null;
    this.hasConnectedOnce = false;
    this.hadDisconnect = false;
    this.reconnectTimer = null;

    this.debouncedSyncFolders = debounce(async (targetFolder) => {
      try {
        const folders = await fetchFolders();
        this.store.setFolders(folders);
        const currentFolderId = this.store.getState().selectedFolderId;
        const currentFolder = this.store.getState().folders.find((f) => f.id === currentFolderId);
        const isCurrentDrafts = Boolean(
          currentFolder &&
          (currentFolder.name || "").toLowerCase().trim() === "drafts"
        );
        const shouldRefreshSeries =
          !targetFolder ||
          (typeof targetFolder === "string" && targetFolder.toLowerCase().trim() === "drafts") ||
          isCurrentDrafts;
        if (shouldRefreshSeries) {
          const seriesList = await fetchSeriesList().catch(() => null);
          if (seriesList !== null) {
            this.store.setSeriesList(seriesList);
          }
        }
        if (!targetFolder || (currentFolder && (currentFolder.name === targetFolder || currentFolder.is_virtual))) {
          if (currentFolderId != null) {
            const msgs = await fetchMessages(currentFolderId);
            this.store.setMessages(msgs);
          }
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error refreshing folders/messages:", err);
      }
    }, 300);

    this.debouncedSyncThread = debounce(async (rootMsgId) => {
      try {
        if (rootMsgId && isEventSuppressed(rootMsgId)) return;
        const folders = await fetchFolders();
        this.store.setFolders(folders);
        const currentFolderId = this.store.getState().selectedFolderId;
        if (currentFolderId != null) {
          const msgs = await fetchMessages(currentFolderId);
          this.store.setMessages(msgs);
        }
        const activeDetail = this.store.getState().activeMessageDetail;
        if (activeDetail?.message) {
          const curId = activeDetail.message.id;
          const curMsgId = (activeDetail.message.message_id || "").replace(/^<|>$/g, "").trim();
          const cleanRoot = (rootMsgId || "").replace(/^<|>$/g, "").trim();
          if (cleanRoot && (curMsgId === cleanRoot || activeDetail.message.in_reply_to?.includes(cleanRoot))) {
            if (isEventSuppressed(curId) || isEventSuppressed(curMsgId)) return;
            invalidateMessageDetailCache(curId);
            const updated = await fetchMessageDetail(curId, { bypassCache: true });
            this.store.setActiveMessageDetail(updated);
          }
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error refreshing thread:", err);
      }
    }, 300);

    this.debouncedSyncComments = debounce(async (msgId) => {
      try {
        if (msgId != null && msgId !== "") {
          invalidateMessageDetailCache(msgId);
        } else {
          clearMessageDetailCache();
        }
        const activeDetail = this.store.getState().activeMessageDetail;
        if (!activeDetail?.message) return;
        const curDbId = activeDetail.message.id;
        const curMsgId = (activeDetail.message.message_id || "").replace(/^<|>$/g, "").trim();
        const cleanMsgId = String(msgId || "").replace(/^<|>$/g, "").trim();
        if (!cleanMsgId || curMsgId === cleanMsgId || String(curDbId) === cleanMsgId) {
          invalidateMessageDetailCache(curDbId);
          const res = await fetchMessageComments(curDbId);
          const commentsList = Array.isArray(res) ? res : (res?.comments || []);
          const updatedDetail = {
            ...activeDetail,
            comments: commentsList,
          };
          setCachedMessageDetail(curDbId, updatedDetail);
          this.store.setActiveMessageDetail(updatedDetail);
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error refreshing comments:", err);
      }
    }, 200);
  }

  connect() {
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    if (this.es) {
      this.es.close();
    }

    // Cookies (HttpOnly session) are sent automatically by browser EventSource
    this.es = new EventSource("/api/events");

    this.es.onopen = () => {
      if (this.hasConnectedOnce && this.hadDisconnect) {
        this.hadDisconnect = false;
        clearMessageDetailCache();
        fetchSeriesList()
          .then((list) => this.store.setSeriesList(list))
          .catch(() => {});
        this.debouncedSyncFolders();
      }
      this.hasConnectedOnce = true;
    };

    this.es.addEventListener("mail.sync_completed", (e) => {
      try {
        const data = JSON.parse(e.data);
        this.debouncedSyncFolders(data?.folder);
      } catch (_) {
        this.debouncedSyncFolders();
      }
    });

    this.es.addEventListener("mail.sync_error", (e) => {
      try {
        const data = JSON.parse(e.data);
        if (!data || !data.error) return;
        const provider = data.provider ? String(data.provider).toUpperCase() : "Mail";
        showToast(`${provider} sync failed: ${data.error}`, "error");
      } catch (err) {
        console.warn("[UndineD SSE] Error handling mail.sync_error event:", err);
      }
    });

    this.es.addEventListener("message.updated", (e) => {
      try {
        const data = JSON.parse(e.data);
        if (!data) return;

        const msgIdStr = data.message_id || "";
        const msgDbId = data.message_db_id;
        const cleanMsgId = msgIdStr.replace(/^<|>$/g, "").trim();

        // 1. Check if suppressed by recent explicit user action
        if (
          isEventSuppressed(cleanMsgId) ||
          isEventSuppressed(msgDbId) ||
          isEventSuppressed(msgIdStr)
        ) {
          return;
        }

        // 2. Find message in local frontend state
        const rawMsgs = this.store.getState().rawMessages || [];
        const localMsg = rawMsgs.find(
          (m) =>
            (msgDbId != null && m.id === msgDbId) ||
            (cleanMsgId && (m.message_id || "").replace(/^<|>$/g, "").trim() === cleanMsgId)
        );

        if (!localMsg) {
          // If not in current folder, and read status changed, update folder counters
          if (data.is_read !== undefined) {
            this.debouncedSyncFolders();
          }
          return;
        }

        // 3. Check for actual state differences and patch in-place
        let hasChanges = false;
        if (data.is_read !== undefined) {
          const targetRead = Boolean(data.is_read);
          const currentRead = Boolean(localMsg.is_read);
          if (targetRead !== currentRead) {
            hasChanges = true;
            this.store.updateMessageRead(localMsg.id, targetRead);
          }
        }

        if (data.is_replied !== undefined) {
          const targetReplied = Boolean(data.is_replied);
          const currentReplied = Boolean(localMsg.is_replied);
          if (targetReplied !== currentReplied) {
            hasChanges = true;
            this.store.updateMessageReplied(localMsg.id, targetReplied);
          }
        }

        if (data.tag !== undefined || data.tags !== undefined) {
          const targetTag = data.tag || null;
          const currentTag = localMsg.tag_key || null;
          const targetTagsJson = Array.isArray(data.tags) ? JSON.stringify(data.tags) : null;
          const currentTagsJson = Array.isArray(localMsg.tags) ? JSON.stringify(localMsg.tags) : null;
          if (targetTag !== currentTag || (targetTagsJson !== null && targetTagsJson !== currentTagsJson)) {
            hasChanges = true;
            this.store.updateMessageTag(
              localMsg.id,
              targetTag,
              data.tag_name || null,
              data.tag_color || null,
              Array.isArray(data.tags) ? data.tags : undefined
            );
          }
        }

        if (!hasChanges) {
          return; // No-op, UI already represents this state
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error handling message.updated event:", err);
      }
    });

    this.es.addEventListener("email_tags_updated", (e) => {
      try {
        const data = JSON.parse(e.data);
        const updates = Array.isArray(data?.updates) ? data.updates : [];
        if (updates.length === 0) return;

        const available = getCachedTags();
        const lowerMap = new Map();
        for (const [k, v] of Object.entries(available)) {
          lowerMap.set(k.toLowerCase(), { key: k, tag: v.tag || k, color: v.color || "" });
        }

        const rawMsgs = this.store.getState().rawMessages || [];
        for (const item of updates) {
          if (!item) continue;
          const msgDbId = item.id;
          const cleanMsgId = String(item.message_id || "").replace(/^<|>$/g, "").trim();
          if (msgDbId != null) invalidateMessageDetailCache(msgDbId);
          if (cleanMsgId) invalidateMessageDetailCache(cleanMsgId);

          const localMsg = rawMsgs.find(
            (m) =>
              (msgDbId != null && m.id === msgDbId) ||
              (cleanMsgId && (m.message_id || "").replace(/^<|>$/g, "").trim() === cleanMsgId)
          );
          if (!localMsg) continue;

          const rawTags = Array.isArray(item.tags) ? item.tags : [];
          const resolvedTags = rawTags
            .map((t) => {
              const k = String(t || "").trim();
              if (!k) return null;
              const def = lowerMap.get(k.toLowerCase());
              return def ? { ...def } : { key: k, tag: k, color: "" };
            })
            .filter(Boolean)
            .sort((a, b) => {
              const ra = getTagPriorityRank(a.key);
              const rb = getTagPriorityRank(b.key);
              if (ra !== rb) return ra - rb;
              return String(a.key).localeCompare(String(b.key));
            });

          const primary = resolvedTags[0] || null;
          this.store.updateMessageTag(
            localMsg.id,
            primary ? primary.key : null,
            primary ? primary.tag : null,
            primary ? primary.color : null,
            resolvedTags
          );
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error handling email_tags_updated event:", err);
      }
    });

    this.es.addEventListener("thread.hydrated", (e) => {
      try {
        const data = JSON.parse(e.data);
        this.debouncedSyncThread(data?.root_message_id);
      } catch (_) {
        this.debouncedSyncThread();
      }
    });

    this.es.addEventListener("review.comment_added", (e) => {
      try {
        const data = JSON.parse(e.data);
        this.debouncedSyncComments(data?.message_id || data?.message_db_id);
      } catch (_) {
        this.debouncedSyncComments();
      }
    });

    this.es.addEventListener("review.status_updated", (e) => {
      try {
        const data = JSON.parse(e.data);
        if (!data) return;

        const prevReview = this.store.getState().activeReview || {};
        const wasRunning = Boolean(
          prevReview.isRunning || (prevReview.queue && prevReview.queue.length > 0)
        );
        const isNowRunning = Boolean(
          data.is_running || (data.queue_length && data.queue_length > 0)
        );

        const isJobActive = Boolean(
          data.is_running &&
          data.status !== "completed" &&
          data.status !== "error" &&
          data.status !== "cancelled" &&
          data.status !== "idle"
        );

        this.store.setAiReviewState({
          isRunning: Boolean(data.is_running),
          messageId: isJobActive ? (data.active_message_id || null) : null,
          activeReviewDbId: isJobActive ? (data.active_review_db_id || null) : null,
          status: data.status,
          error: data.error || null,
          output: data.output || null,
          queue: data.queue || [],
        });

        const prevStatus = prevReview.status;
        const curStatus = data.status;

        if (curStatus === "completed" && prevStatus !== "completed") {
          showToast("AI review completed! Report saved to AI-reviews mailbox.", "success");
        } else if (curStatus === "error" && prevStatus !== "error") {
          showToast(`AI review failed: ${data.error || "Unknown error"}`, "error");
        } else if (curStatus === "cancelled" && prevStatus !== "cancelled") {
          showToast("AI review was cancelled.", "info");
        }

        if (
          curStatus === "completed" ||
          curStatus === "error" ||
          curStatus === "cancelled" ||
          (wasRunning && !isNowRunning)
        ) {
          clearMessageDetailCache();

          const activeDetail = this.store.getState().activeMessageDetail;
          if (activeDetail?.message) {
            const curDbId = activeDetail.message.id;
            const curMsgId = (activeDetail.message.message_id || "").replace(/^<|>$/g, "").trim();
            const reviewedMsg = activeDetail.reviewed_message || activeDetail.message.reviewed_message;
            const reviewedDbId = reviewedMsg?.id;
            const reviewedMsgId = (reviewedMsg?.message_id || "").replace(/^<|>$/g, "").trim();

            const targetMid = (data.active_message_id || prevReview.messageId || "").replace(/^<|>$/g, "").trim();
            const targetCid = (data.active_commit_id || "").trim();
            const curCommitId = (activeDetail.message.review_commit_id || activeDetail.message["review-commit-id"] || "").trim();
            const targetDbId = data.active_review_db_id ?? prevReview.activeReviewDbId;

            const isCurrentAffected =
              !targetMid ||
              (targetMid && (curMsgId === targetMid || reviewedMsgId === targetMid)) ||
              (targetCid && curCommitId && curCommitId === targetCid) ||
              (targetDbId != null && (curDbId === targetDbId || reviewedDbId === targetDbId));

            if (isCurrentAffected) {
              fetchMessageDetail(curDbId, { bypassCache: true })
                .then((updated) => {
                  if (this.store.getState().activeMessageDetail?.message?.id === curDbId) {
                    this.store.setActiveMessageDetail(updated);
                  }
                })
                .catch(() => {});
            }
          }

          this.debouncedSyncFolders("AI-reviews");
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error handling review.status_updated event:", err);
      }
    });

    this.es.addEventListener("draft.created", () => {
      this.debouncedSyncFolders("Drafts");
    });

    this.es.addEventListener("draft.updated", () => {
      this.debouncedSyncFolders("Drafts");
    });

    this.es.addEventListener("series_draft_updated", (e) => {
      try {
        const data = JSON.parse(e.data);
        if (data?.series_id) {
          const existing = (this.store.getState().seriesList || []).find((s) => s?.series_id === data.series_id);
          if (existing && Array.isArray(existing.items)) {
            for (const it of existing.items) {
              if (it?.draft_msg_id != null) invalidateMessageDetailCache(it.draft_msg_id);
              if (it?.rfc_message_id) invalidateMessageDetailCache(it.rfc_message_id);
            }
          }
        }
        if (data?.deleted && this.store.getState().selectedSeriesId === data.series_id) {
          this.store.selectSeries(null);
          if (typeof window !== "undefined" && window.location?.hash?.startsWith("#series/")) {
            window.history?.replaceState?.(null, "", window.location.pathname + window.location.search);
          }
        }
      } catch (_) {}
      fetchSeriesList()
        .then((list) => this.store.setSeriesList(list))
        .catch(() => {});
      this.debouncedSyncFolders("Drafts");
    });

    this.es.addEventListener("series_send_progress", (e) => {
      try {
        const data = JSON.parse(e.data);
        if (!data) return;
        this.store.updateSeriesProgress(data);
        if (data.seq_index === undefined && data.status === "sent") {
          showToast(`Series sent (${data.sent_count}/${data.total_count})!`, "success");
          if (typeof window !== "undefined" && window.location?.hash === `#series/${encodeURIComponent(data.series_id)}`) {
            window.history?.replaceState?.(null, "", window.location.pathname + window.location.search);
          }
          fetchSeriesList().then((list) => this.store.setSeriesList(list)).catch(() => {});
          this.debouncedSyncFolders();
        } else if (data.status === "failed") {
          showToast(`Series send failed at item ${data.seq_index}: ${data.error_message || "SMTP error"}`, "error");
          fetchSeriesList().then((list) => this.store.setSeriesList(list)).catch(() => {});
        } else if (data.status === "paused") {
          showToast(`Series send paused (${data.sent_count}/${data.total_count} sent).`, "info");
          fetchSeriesList().then((list) => this.store.setSeriesList(list)).catch(() => {});
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error handling series_send_progress:", err);
      }
    });

    this.es.addEventListener("patch.applied", () => {
      clearMessageDetailCache();
      this.debouncedSyncFolders();
    });

    this.es.addEventListener("auth.gmail_updated", (e) => {
      try {
        const data = JSON.parse(e.data);
        if (!data) return;
        const prevGmail = this.store.getGmailAuthStatus();
        const prevState = prevGmail?.auth_state;

        if (data.auth_state !== undefined) {
          this.store.setGmailAuthStatus(data);
          if (data.auth_state === "authenticated" && prevState !== "authenticated") {
            showToast("Gmail authentication succeeded.", "success");
            this.debouncedSyncFolders();
          } else if (data.auth_state === "needs_reauth" && prevState !== "needs_reauth") {
            showToast("Gmail authentication expired. Please re-authenticate Gmail.", "warning");
          }
        } else {
          // Partial payload emitted by Gmail poller on invalid_grant
          const derivedState = data.needs_reauth
            ? "needs_reauth"
            : data.authenticated
              ? "authenticated"
              : "unauthenticated";
          this.store.setGmailAuthStatus({
            ...(prevGmail || { enabled: true }),
            auth_state: derivedState,
          });
          if (derivedState === "needs_reauth" && prevState !== "needs_reauth") {
            showToast("Gmail authentication expired. Please re-authenticate Gmail.", "warning");
          }
          fetchGmailAuthStatus()
            .then((status) => this.store.setGmailAuthStatus(status))
            .catch(() => {});
        }
      } catch (err) {
        console.warn("[UndineD SSE] Error handling auth.gmail_updated event:", err);
      }
    });

    this.es.addEventListener("system.resync_required", () => {
      clearMessageDetailCache();
      fetchConfig()
        .then((cfg) => this.store.setConfig(cfg))
        .catch(() => {});
      fetchSeriesList()
        .then((list) => this.store.setSeriesList(list))
        .catch(() => {});
      this.debouncedSyncFolders();
      const activeDetail = this.store.getState().activeMessageDetail;
      if (activeDetail?.message) {
        this.debouncedSyncComments(activeDetail.message.id);
      }
    });

    this.es.onerror = () => {
      this.hadDisconnect = true;
      if (this.es && typeof EventSource !== "undefined" && this.es.readyState === EventSource.CLOSED) {
        console.warn("[UndineD SSE] Connection closed; scheduling reconnect.");
        if (!this.reconnectTimer) {
          this.reconnectTimer = setTimeout(() => {
            this.reconnectTimer = null;
            this.connect();
          }, 3000);
        }
      } else {
        console.warn("[UndineD SSE] Connection interrupted; browser will auto-reconnect.");
      }
    };
  }

  disconnect() {
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    if (this.es) {
      this.es.close();
      this.es = null;
    }
    this.hasConnectedOnce = false;
    this.hadDisconnect = false;
  }
}
