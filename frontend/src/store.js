import { threadMessages, flatSortMessages, cleanMsgId, findParentId, findRootMessage } from "./threading.js";
import { parseFilterQuery, matchMessageFilter } from "./filter.js";
import { saveMessageComment, deleteMessageComment, discardDraftComments, markMessageRead } from "./api.js";
import { setCachedTags } from "./tags.js";
import {
  EVENT_AI_REVIEW_STATE_CHANGED,
  EVENT_CONFIG_LOADED,
  EVENT_FILTER_UPDATED,
  EVENT_FOLDERS_UPDATED,
  EVENT_FOLDER_SELECTED,
  EVENT_FOLDER_SYNC_FINISHED,
  EVENT_FOLDER_SYNC_PROGRESS,
  EVENT_FOLDER_SYNC_STARTED,
  EVENT_GMAIL_AUTH_UPDATED,
  EVENT_MESSAGES_UPDATED,
  EVENT_MESSAGE_DETAIL_LOADED,
  EVENT_MESSAGE_FOCUSED,
  EVENT_MESSAGE_READ_UPDATED,
  EVENT_MESSAGE_REPLIED_UPDATED,
  EVENT_MESSAGE_SELECTED,
  EVENT_MESSAGE_TAG_UPDATED,
  EVENT_NOTES_UPDATED,
  EVENT_SELECTION_CHANGED,
  EVENT_SERIES_LIST_UPDATED,
  EVENT_SERIES_PROGRESS_UPDATED,
  EVENT_SERIES_SELECTED,
  EVENT_SUMMARY_ERROR_UPDATED,
  EVENT_WIDTH_RESIZED,
  FOLDER_B4_IMPORTS,
  VIRTUAL_FOLDER_ID_REPLIES_TO_ME,
} from "./constants.js";

class UndineDStore {
  constructor() {
    this.state = {
      folders: [],
      selectedFolderId: null,
      rawMessages: [],
      messages: [],
      selectedMessageId: null,
      selectedMessageIndex: -1,
      pendingFocusMessageId: null,
      isMultiSelectMode: false,
      selectedMessageIds: new Set(),
      lastToggledMessageIndex: -1,
      sortKey: "date",
      sortOrder: "desc",
      threaded: true,
      collapsedThreadIds: this.loadCollapsedThreadIds(),
      filterQuery: "",
      parsedFilter: null,
      activeMessageDetail: null,
      activeNotes: {}, // key: `${file}:${lineNo}` -> { file, lineNo, text }
      containerWidth: 1200,
      syncingFolderIds: new Set(),
      folderSyncProgress: {},
      config: null,
      activeReview: {
        isRunning: false,
        messageId: null,
        activeReviewDbId: null,
        status: "idle",
        error: null,
        output: null,
        queue: [],
      },
      seriesList: [],
      selectedSeriesId: null,
      seriesProgress: {},
      seriesBusyIds: new Set(),
      summaryError: null,
    };
    this.listeners = new Set();
  }

  setConfig(config) {
    this.state.config = config;
    if (config?.tags) {
      setCachedTags(config.tags);
    }
    this.notify(EVENT_CONFIG_LOADED, config);
    if (this.state.parsedFilter) {
      this.recomputeMessages();
      this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
    }
  }

  getUserEmails() {
    const cfg = this.state.config;
    if (!cfg) return [];
    const seen = new Set();
    const out = [];
    const add = (addr) => {
      if (typeof addr !== "string") return;
      const clean = addr.trim().toLowerCase();
      if (clean && !seen.has(clean)) {
        seen.add(clean);
        out.push(clean);
      }
    };
    if (Array.isArray(cfg.user_emails)) {
      cfg.user_emails.forEach(add);
    }
    if (cfg.from_email) {
      add(cfg.from_email);
    }
    return out;
  }

  getConfig() {
    return this.state.config;
  }

  setGmailAuthStatus(gmailStatus) {
    this.state.config = {
      ...(this.state.config || {}),
      gmail: gmailStatus || null,
    };
    this.notify(EVENT_GMAIL_AUTH_UPDATED, gmailStatus);
  }

  getGmailAuthStatus() {
    return this.state.config?.gmail || null;
  }

  isFolderSyncing(folderId) {
    return this.state.syncingFolderIds.has(folderId);
  }

  startFolderSync(folderId) {
    this.state.syncingFolderIds.add(folderId);
    this.state.folderSyncProgress[folderId] = { is_syncing: true, synced: 0, total: 0, status: "connecting" };
    this.notify(EVENT_FOLDER_SYNC_STARTED, folderId);
  }

  finishFolderSync(folderId) {
    this.state.syncingFolderIds.delete(folderId);
    delete this.state.folderSyncProgress[folderId];
    this.notify(EVENT_FOLDER_SYNC_FINISHED, folderId);
  }

  setFolderSyncProgress(folderId, progress) {
    this.state.folderSyncProgress[folderId] = progress;
    this.notify(EVENT_FOLDER_SYNC_PROGRESS, { folderId, progress });
  }

  getFolderSyncProgress(folderId) {
    return this.state.folderSyncProgress[folderId] || null;
  }

  isAiReviewActive() {
    return Boolean(
      this.state.activeReview.isRunning ||
      (this.state.activeReview.queue && this.state.activeReview.queue.length > 0)
    );
  }

  isAiReviewTarget(id) {
    return Boolean(this.getAiReviewStatusForTarget(id));
  }

  getAiReviewStatusForTarget(id) {
    if (!id) return null;
    const current = String(id).replace(/^<|>$/g, "").trim();
    const activeStatus = this.state.activeReview.status;
    const isActivePending = Boolean(
      this.state.activeReview.isRunning &&
      activeStatus !== "completed" &&
      activeStatus !== "error" &&
      activeStatus !== "cancelled" &&
      activeStatus !== "idle"
    );
    if (isActivePending) {
      if (this.state.activeReview.messageId) {
        const target = String(this.state.activeReview.messageId).replace(/^<|>$/g, "").trim();
        if (target === current) {
          return activeStatus === "queued" ? "queued" : "in-progress";
        }
      }
      if (this.state.activeReview.activeReviewDbId != null && String(this.state.activeReview.activeReviewDbId) === current) {
        return activeStatus === "queued" ? "queued" : "in-progress";
      }
    }
    if (this.state.activeReview.queue && Array.isArray(this.state.activeReview.queue)) {
      for (const q of this.state.activeReview.queue) {
        const qStatus = q.status || "queued";
        if (qStatus !== "queued" && qStatus !== "in-progress" && qStatus !== "running") {
          continue;
        }
        if (q.message_id && String(q.message_id).replace(/^<|>$/g, "").trim() === current) {
          return qStatus;
        }
        if (q.review_db_id != null && String(q.review_db_id) === current) {
          return qStatus;
        }
      }
    }
    return null;
  }

  setAiReviewState(state) {
    this.state.activeReview = {
      ...this.state.activeReview,
      ...state,
    };
    this.notify(EVENT_AI_REVIEW_STATE_CHANGED, this.state.activeReview);
  }

  getState() {
    return this.state;
  }

  subscribe(listener) {
    this.listeners.add(listener);
    return () => this.listeners.delete(listener);
  }

  notify(event, payload) {
    for (const listener of this.listeners) {
      try {
        listener(event, payload, this.state);
      } catch (err) {
        console.error(`[UndineD Store] Listener error for event "${event}":`, err);
      }
    }
  }

  setFolders(folders) {
    this.state.folders = folders;
    if (this.state.selectedFolderId === null && folders.length > 0) {
      const realFolders = folders.filter((f) => !f.is_virtual);
      // Default to first sync_enabled real folder or b4-imports or first real folder
      const defFolder =
        realFolders.find((f) => f.sync_enabled) ||
        realFolders.find((f) => f.name === FOLDER_B4_IMPORTS) ||
        realFolders[0] ||
        folders[0];
      this.state.selectedFolderId = defFolder.id;
    }
    this.notify(EVENT_FOLDERS_UPDATED, folders);
  }

  isSelectedFolderVirtual() {
    const f = (this.state.folders || []).find((x) => x.id === this.state.selectedFolderId);
    return Boolean(f && f.is_virtual) || this.state.selectedFolderId === VIRTUAL_FOLDER_ID_REPLIES_TO_ME;
  }

  loadCollapsedThreadIds() {
    try {
      if (typeof localStorage !== "undefined") {
        const saved = localStorage.getItem("undine_collapsed_threads");
        if (saved) {
          const arr = JSON.parse(saved);
          if (Array.isArray(arr)) {
            return new Set(arr);
          }
        }
      }
    } catch (e) {
      console.warn("Failed to load collapsed threads from localStorage:", e);
    }
    return new Set();
  }

  saveCollapsedThreadIds() {
    try {
      if (typeof localStorage !== "undefined") {
        const arr = Array.from(this.state.collapsedThreadIds).slice(-1000);
        localStorage.setItem("undine_collapsed_threads", JSON.stringify(arr));
      }
    } catch (e) {
      console.warn("Failed to save collapsed threads to localStorage:", e);
    }
  }

  isThreadCollapsed(msg) {
    if (!msg) return false;
    const cleanMid = cleanMsgId(msg.message_id);
    return Boolean(
      (msg.id != null && this.state.collapsedThreadIds.has(msg.id)) ||
      (msg.id != null && this.state.collapsedThreadIds.has(String(msg.id))) ||
      (msg.id != null && this.state.collapsedThreadIds.has(`id-${msg.id}`)) ||
      (cleanMid && this.state.collapsedThreadIds.has(cleanMid))
    );
  }

  collapseThread(msg) {
    if (!msg) return;
    if (msg.id != null) {
      this.state.collapsedThreadIds.add(msg.id);
    }
    const cleanMid = cleanMsgId(msg.message_id);
    if (cleanMid) {
      this.state.collapsedThreadIds.add(cleanMid);
    }
    this.saveCollapsedThreadIds();
  }

  uncollapseThread(msg) {
    if (!msg) return;
    if (msg.id != null) {
      this.state.collapsedThreadIds.delete(msg.id);
      this.state.collapsedThreadIds.delete(String(msg.id));
      this.state.collapsedThreadIds.delete(`id-${msg.id}`);
    }
    const cleanMid = cleanMsgId(msg.message_id);
    if (cleanMid) {
      this.state.collapsedThreadIds.delete(cleanMid);
    }
    this.saveCollapsedThreadIds();
  }

  selectFolder(folderId, targetMessageId = null) {
    if (this.state.selectedFolderId === folderId) {
      if (targetMessageId != null) {
        let idx = this.state.messages.findIndex(
          (m) => m.id === targetMessageId || String(m.id) === String(targetMessageId) || (m.message_id && cleanMsgId(m.message_id) === cleanMsgId(targetMessageId))
        );
        if (idx < 0 && this.state.rawMessages) {
          const rawIdx = this.state.rawMessages.findIndex(
            (m) => m.id === targetMessageId || String(m.id) === String(targetMessageId) || (m.message_id && cleanMsgId(m.message_id) === cleanMsgId(targetMessageId))
          );
          if (rawIdx >= 0) {
            const targetMsg = this.state.rawMessages[rawIdx];
            const msgMap = new Map();
            for (const m of this.state.rawMessages) {
              const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
              msgMap.set(mid, m);
            }
            const rootMsg = findRootMessage(targetMsg, msgMap);
            if (rootMsg) {
              this.uncollapseThread(rootMsg);
              this.recomputeMessages();
              idx = this.state.messages.findIndex(
                (m) => m.id === targetMessageId || String(m.id) === String(targetMessageId) || (m.message_id && cleanMsgId(m.message_id) === cleanMsgId(targetMessageId))
              );
            }
          }
        }
        if (idx >= 0) {
          this.selectMessageIndex(idx);
        }
      }
      return;
    }
    this.state.selectedFolderId = folderId;
    this.state.pendingTargetMessageId = targetMessageId;
    this.state.selectedSeriesId = null;
    this.state.summaryError = null;
    this.state.rawMessages = [];
    this.state.messages = [];
    this.state.selectedMessageId = null;
    this.state.selectedMessageIndex = -1;
    this.state.isMultiSelectMode = false;
    this.state.selectedMessageIds = new Set();
    this.state.lastToggledMessageIndex = -1;
    this.state.activeMessageDetail = null;
    this.state.activeNotes = {};
    this.notify(EVENT_SUMMARY_ERROR_UPDATED, null);
    this.notify(EVENT_FOLDER_SELECTED, folderId);
  }

  recomputeMessages() {
    if (this.state.selectedMessageIds && this.state.selectedMessageIds.size > 0) {
      const validIds = new Set((this.state.rawMessages || []).map((m) => m.id));
      for (const id of Array.from(this.state.selectedMessageIds)) {
        if (!validIds.has(id)) {
          this.state.selectedMessageIds.delete(id);
        }
      }
      if (this.state.selectedMessageIds.size === 0) {
        this.state.isMultiSelectMode = false;
        this.state.lastToggledMessageIndex = -1;
      }
    }
    let filtered = this.state.rawMessages;
    if (this.state.parsedFilter) {
      const userEmails = this.getUserEmails();
      filtered = filtered.filter((m) => matchMessageFilter(m, this.state.parsedFilter, { userEmails }));
    }

    if (this.state.threaded) {
      this.state.messages = threadMessages(
        filtered,
        this.state.sortKey,
        this.state.sortOrder,
        this.state.collapsedThreadIds
      );
    } else {
      this.state.messages = flatSortMessages(
        filtered,
        this.state.sortKey,
        this.state.sortOrder
      );
    }

    // Keep active selection index synchronized
    if (this.state.pendingTargetMessageId != null) {
      const target = this.state.pendingTargetMessageId;
      let idx = this.state.messages.findIndex(
        (m) => m.id === target || String(m.id) === String(target) || (target && m.message_id && cleanMsgId(m.message_id) === cleanMsgId(target))
      );
      if (idx < 0 && this.state.rawMessages) {
        const rawIdx = this.state.rawMessages.findIndex(
          (m) => m.id === target || String(m.id) === String(target) || (target && m.message_id && cleanMsgId(m.message_id) === cleanMsgId(target))
        );
        if (rawIdx >= 0) {
          const targetMsg = this.state.rawMessages[rawIdx];
          let needsRebuild = false;

          // If an active filter hides the jump target, clear the filter so it becomes visible.
          if (this.state.pendingFocusMessageId != null && this.state.parsedFilter) {
            const userEmails = this.getUserEmails();
            if (!matchMessageFilter(targetMsg, this.state.parsedFilter, { userEmails })) {
              this.state.filterQuery = "";
              this.state.parsedFilter = null;
              filtered = this.state.rawMessages;
              this._filterAutoCleared = true;
              needsRebuild = true;
            }
          }

          if (this.state.collapsedThreadIds.size > 0) {
            const msgMap = new Map();
            for (const m of this.state.rawMessages) {
              const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
              msgMap.set(mid, m);
            }
            const rootMsg = findRootMessage(targetMsg, msgMap);
            if (rootMsg) {
              this.uncollapseThread(rootMsg);
              needsRebuild = true;
            }
          }

          if (needsRebuild) {
            if (this.state.threaded) {
              this.state.messages = threadMessages(
                filtered,
                this.state.sortKey,
                this.state.sortOrder,
                this.state.collapsedThreadIds
              );
            } else {
              this.state.messages = flatSortMessages(
                filtered,
                this.state.sortKey,
                this.state.sortOrder
              );
            }
            idx = this.state.messages.findIndex(
              (m) => m.id === target || String(m.id) === String(target) || (target && m.message_id && cleanMsgId(m.message_id) === cleanMsgId(target))
            );
          }
        }
      }
      if (idx >= 0) {
        this.state.selectedMessageIndex = idx;
        this.state.selectedMessageId = this.state.messages[idx].id;
      }
      this.state.pendingTargetMessageId = null;
    } else if (this.state.selectedSeriesId !== null) {
      this.state.selectedMessageIndex = -1;
      this.state.selectedMessageId = null;
    } else if (this.state.selectedMessageId !== null) {
      const idx = this.state.messages.findIndex((m) => m.id === this.state.selectedMessageId);
      this.state.selectedMessageIndex = idx;
    } else if (this.state.messages.length > 0) {
      this.state.selectedMessageIndex = 0;
      this.state.selectedMessageId = this.state.messages[0].id;
    } else {
      this.state.selectedMessageIndex = -1;
      this.state.selectedMessageId = null;
    }
  }

  setFilter(queryStr) {
    const q = (queryStr || "").trim();
    this.state.filterQuery = q;
    this.state.parsedFilter = parseFilterQuery(q);
    this.recomputeMessages();
    this.notify(EVENT_FILTER_UPDATED, this.state.filterQuery);
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  clearFilter() {
    if (!this.state.filterQuery && !this.state.parsedFilter) return;
    this.state.filterQuery = "";
    this.state.parsedFilter = null;
    this.recomputeMessages();
    this.notify(EVENT_FILTER_UPDATED, "");
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  toggleThreadCollapse(messageId) {
    let msg = null;
    if (this.state.rawMessages && this.state.rawMessages.length > 0) {
      msg = this.state.rawMessages.find(
        (m) => m.id === messageId || String(m.id) === String(messageId) || (m.message_id && cleanMsgId(m.message_id) === cleanMsgId(messageId))
      );
      if (msg) {
        const msgMap = new Map();
        for (const m of this.state.rawMessages) {
          const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
          msgMap.set(mid, m);
        }
        if (findParentId(msg, msgMap)) {
          // Child messages cannot be collapsed
          return;
        }
      }
    }

    const isCollapsed = msg ? this.isThreadCollapsed(msg) : (
      this.state.collapsedThreadIds.has(messageId) ||
      this.state.collapsedThreadIds.has(String(messageId)) ||
      this.state.collapsedThreadIds.has(cleanMsgId(messageId))
    );

    if (isCollapsed) {
      if (msg) {
        this.uncollapseThread(msg);
      } else {
        this.state.collapsedThreadIds.delete(messageId);
        this.state.collapsedThreadIds.delete(String(messageId));
        this.state.collapsedThreadIds.delete(cleanMsgId(messageId));
        this.saveCollapsedThreadIds();
      }
    } else {
      if (msg) {
        this.collapseThread(msg);
      } else {
        this.state.collapsedThreadIds.add(messageId);
        this.saveCollapsedThreadIds();
      }
    }
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  expandAllThreads() {
    if (this.state.rawMessages && this.state.rawMessages.length > 0) {
      for (const m of this.state.rawMessages) {
        this.state.collapsedThreadIds.delete(m.id);
        this.state.collapsedThreadIds.delete(String(m.id));
        this.state.collapsedThreadIds.delete(`id-${m.id}`);
        const cleanMid = cleanMsgId(m.message_id);
        if (cleanMid) {
          this.state.collapsedThreadIds.delete(cleanMid);
        }
      }
    } else {
      this.state.collapsedThreadIds.clear();
    }
    this.saveCollapsedThreadIds();
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  collapseAllThreads() {
    if (this.state.rawMessages && this.state.rawMessages.length > 0) {
      const msgMap = new Map();
      for (const m of this.state.rawMessages) {
        const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
        msgMap.set(mid, m);
      }
      const parentIds = new Set();
      for (const m of this.state.rawMessages) {
        const pid = findParentId(m, msgMap);
        if (pid) {
          parentIds.add(pid);
        }
      }
      for (const m of this.state.rawMessages) {
        const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
        const isRoot = !findParentId(m, msgMap);
        const hasChildren = parentIds.has(mid);
        if (isRoot && hasChildren) {
          this.state.collapsedThreadIds.add(m.id);
          const cleanMid = cleanMsgId(m.message_id);
          if (cleanMid) {
            this.state.collapsedThreadIds.add(cleanMid);
          }
        }
      }
      this.saveCollapsedThreadIds();
    }
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  markThreadRead(rootMessageId, isRead) {
    if (!this.state.rawMessages || this.state.rawMessages.length === 0) return;
    const msgMap = new Map();
    for (const m of this.state.rawMessages) {
      const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
      msgMap.set(mid, m);
    }

    const rootMsg = this.state.rawMessages.find(
      (m) => m.id === rootMessageId || String(m.id) === String(rootMessageId) || (m.message_id && cleanMsgId(m.message_id) === cleanMsgId(rootMessageId))
    );
    if (!rootMsg) return;
    const rootMid = cleanMsgId(rootMsg.message_id) || `id-${rootMsg.id}`;

    // Collect root and all descendant messages
    const threadMsgIds = [rootMsg.id];
    for (const m of this.state.rawMessages) {
      if (m.id === rootMsg.id) continue;
      let curr = m;
      const visited = new Set();
      while (curr) {
        const cid = cleanMsgId(curr.message_id) || `id-${curr.id}`;
        if (visited.has(cid)) break;
        visited.add(cid);
        const pid = findParentId(curr, msgMap);
        if (!pid) break;
        if (pid === rootMid) {
          threadMsgIds.push(m.id);
          break;
        }
        curr = msgMap.get(pid);
      }
    }

    const val = isRead ? 1 : 0;
    for (const id of threadMsgIds) {
      const m = this.state.rawMessages.find((item) => item.id === id);
      if (m) m.is_read = val;
      if (this.state.activeMessageDetail?.message?.id === id) {
        this.state.activeMessageDetail.message.is_read = val;
      }
      markMessageRead(id, isRead).catch((err) => {
        console.error(`Failed to mark message ${id} read:`, err);
      });
    }

    this.syncSelectedFolderUnreadCount();
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
    if (this.state.folders) {
      this.notify(EVENT_FOLDERS_UPDATED, this.state.folders);
    }
  }

  syncSelectedFolderUnreadCount() {
    if (this.state.selectedFolderId != null && Array.isArray(this.state.folders)) {
      const folder = this.state.folders.find((f) => f.id === this.state.selectedFolderId);
      if (folder) {
        if (folder.is_virtual || folder.id === VIRTUAL_FOLDER_ID_REPLIES_TO_ME) {
          folder.unread_count = this.state.rawMessages.filter((m) => !m.is_from_me && !m.is_read).length;
        } else {
          folder.unread_count = this.state.rawMessages.filter((m) => !m.is_read).length;
        }
        this.notify(EVENT_FOLDERS_UPDATED, this.state.folders);
      }
    }
  }

  setSummaryError(errorMessage) {
    const nextErr = errorMessage ? String(errorMessage) : null;
    this.state.summaryError = nextErr;
    this.notify(EVENT_SUMMARY_ERROR_UPDATED, nextErr);
  }

  setMessages(messages) {
    const prevSelectedId = this.state.selectedMessageId;
    const pendingFocus = this.state.pendingFocusMessageId;
    this._filterAutoCleared = false;
    if (this.state.summaryError !== null) {
      this.state.summaryError = null;
      this.notify(EVENT_SUMMARY_ERROR_UPDATED, null);
    }
    this.state.rawMessages = messages || [];
    this.syncSelectedFolderUnreadCount();
    this.recomputeMessages();
    const filterWasAutoCleared = Boolean(this._filterAutoCleared);
    this._filterAutoCleared = false;
    if (filterWasAutoCleared) {
      this.notify(EVENT_FILTER_UPDATED, "");
    }
    let selectedMsg = null;
    if (!this.state.selectedSeriesId && this.state.messages.length > 0 && this.state.selectedMessageIndex >= 0) {
      selectedMsg = this.state.messages[this.state.selectedMessageIndex];
      if (selectedMsg.id !== prevSelectedId || !this.state.activeMessageDetail) {
        this.notify(EVENT_MESSAGE_SELECTED, selectedMsg);
      }
    }
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
    if (pendingFocus != null) {
      this.state.pendingFocusMessageId = null;
      if (
        selectedMsg &&
        (selectedMsg.id === pendingFocus ||
          String(selectedMsg.id) === String(pendingFocus) ||
          (selectedMsg.message_id && cleanMsgId(selectedMsg.message_id) === cleanMsgId(pendingFocus)))
      ) {
        this.notify(EVENT_MESSAGE_FOCUSED, {
          id: selectedMsg.id,
          message: selectedMsg,
          clearedFilter: filterWasAutoCleared,
        });
      }
    }
  }

  /**
   * Focus a specific message in the summary list by numeric DB ID, Message-ID, or message object.
   * Uncollapses parent threads and auto-clears an active filter if the target would otherwise be hidden.
   * When folderId differs from the currently open folder, switches folders and focuses upon load.
   */
  focusMessage(target, { folderId = null, autoClearFilter = true } = {}) {
    if (target == null) {
      return { status: "not_found", clearedFilter: false, message: null };
    }
    const targetObj = typeof target === "object" ? target : null;
    const targetId = targetObj ? (targetObj.id ?? targetObj.message_id) : target;
    const targetMsgId = targetObj?.message_id ? cleanMsgId(targetObj.message_id) : cleanMsgId(String(target));
    const matchesTarget = (m) => {
      if (!m) return false;
      if (targetId != null && (m.id === targetId || String(m.id) === String(targetId))) {
        return true;
      }
      if (targetMsgId && m.message_id && cleanMsgId(m.message_id) === targetMsgId) {
        return true;
      }
      return false;
    };

    const resolvedFolderId = folderId != null ? folderId : (targetObj?.folder_id ?? null);
    const inCurrentFolder = resolvedFolderId == null || resolvedFolderId === this.state.selectedFolderId;

    if (inCurrentFolder) {
      const rawMsg = (this.state.rawMessages || []).find(matchesTarget);
      if (!rawMsg) {
        return { status: "not_found", clearedFilter: false, message: null };
      }

      let clearedFilter = false;
      let needsRecompute = false;

      if (autoClearFilter && this.state.parsedFilter) {
        const userEmails = this.getUserEmails();
        if (!matchMessageFilter(rawMsg, this.state.parsedFilter, { userEmails })) {
          this.state.filterQuery = "";
          this.state.parsedFilter = null;
          clearedFilter = true;
          needsRecompute = true;
        }
      }

      let idx = this.state.messages.findIndex(matchesTarget);
      if (idx < 0 && this.state.collapsedThreadIds.size > 0) {
        const msgMap = new Map();
        for (const m of this.state.rawMessages) {
          const mid = cleanMsgId(m.message_id) || `id-${m.id}`;
          msgMap.set(mid, m);
        }
        const rootMsg = findRootMessage(rawMsg, msgMap);
        if (rootMsg) {
          this.uncollapseThread(rootMsg);
          needsRecompute = true;
        }
      }

      if (needsRecompute) {
        this.recomputeMessages();
        if (clearedFilter) {
          this.notify(EVENT_FILTER_UPDATED, "");
        }
        this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
        idx = this.state.messages.findIndex(matchesTarget);
      }

      if (idx < 0) {
        return { status: "not_found", clearedFilter, message: null };
      }

      const focusedMsg = this.state.messages[idx];
      this.selectMessageIndex(idx);
      this.notify(EVENT_MESSAGE_FOCUSED, {
        id: focusedMsg.id,
        message: focusedMsg,
        clearedFilter,
      });
      return { status: "focused", clearedFilter, message: focusedMsg };
    }

    // Switching to another folder: clear active filter immediately if it would hide targetObj.
    let clearedFilter = false;
    if (autoClearFilter && this.state.parsedFilter && targetObj) {
      const userEmails = this.getUserEmails();
      if (!matchMessageFilter(targetObj, this.state.parsedFilter, { userEmails })) {
        this.state.filterQuery = "";
        this.state.parsedFilter = null;
        clearedFilter = true;
        this.notify(EVENT_FILTER_UPDATED, "");
      }
    }

    this.state.pendingFocusMessageId = targetId;
    this.selectFolder(resolvedFolderId, targetId);
    return { status: "switching_folder", clearedFilter, message: targetObj };
  }

  toggleSort(column) {
    if (this.state.sortKey === column) {
      this.state.sortOrder = this.state.sortOrder === "desc" ? "asc" : "desc";
    } else {
      this.state.sortKey = column;
      this.state.sortOrder = column === "date" ? "desc" : "asc";
    }
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  setSort(sortKey, sortOrder) {
    this.state.sortKey = sortKey;
    this.state.sortOrder = sortOrder;
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  toggleThreaded() {
    this.state.threaded = !this.state.threaded;
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  setThreaded(isThreaded) {
    if (this.state.threaded === isThreaded) return;
    this.state.threaded = isThreaded;
    this.recomputeMessages();
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  selectMessageIndex(index) {
    if (index < 0 || index >= this.state.messages.length) return;
    this.state.selectedSeriesId = null;
    this.state.selectedMessageIndex = index;
    const msg = this.state.messages[index];
    this.state.selectedMessageId = msg.id;
    this.state.activeNotes = {}; // Reset notes for new message
    this.notify(EVENT_MESSAGE_SELECTED, msg);
  }

  removeMessage(messageId) {
    this.removeMessages([messageId]);
  }

  removeMessages(messageIds) {
    const idSet = new Set(Array.from(messageIds || []).map((id) => Number(id)));
    if (idSet.size === 0) return;
    this.state.rawMessages = this.state.rawMessages.filter((m) => !idSet.has(Number(m.id)));
    let selectionChanged = false;
    if (this.state.selectedMessageIds) {
      for (const id of idSet) {
        if (this.state.selectedMessageIds.delete(id)) {
          selectionChanged = true;
        }
      }
      if (this.state.selectedMessageIds.size === 0 && this.state.isMultiSelectMode) {
        this.state.isMultiSelectMode = false;
        this.state.lastToggledMessageIndex = -1;
        selectionChanged = true;
      }
    }
    this.syncSelectedFolderUnreadCount();
    this.recomputeMessages();
    if (this.state.selectedMessageId != null && idSet.has(Number(this.state.selectedMessageId))) {
      if (this.state.messages.length > 0) {
        const nextIdx = Math.min(
          this.state.selectedMessageIndex >= 0 ? this.state.selectedMessageIndex : 0,
          this.state.messages.length - 1
        );
        this.selectMessageIndex(Math.max(0, nextIdx));
      } else {
        this.state.selectedMessageId = null;
        this.state.selectedMessageIndex = -1;
        this.state.activeMessageDetail = null;
        this.state.activeNotes = {};
        this.notify(EVENT_MESSAGE_SELECTED, null);
      }
    } else {
      this.state.selectedMessageIndex = this.state.messages.findIndex(
        (m) => m.id === this.state.selectedMessageId
      );
    }
    if (selectionChanged) {
      this.notify(EVENT_SELECTION_CHANGED, {
        isMultiSelectMode: this.state.isMultiSelectMode,
        selectedMessageIds: this.state.selectedMessageIds,
      });
    }
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  toggleMultiSelectMessage(messageId, index = null, { range = false } = {}) {
    const numId = Number(messageId);
    if (!Number.isFinite(numId)) return;

    this.state.isMultiSelectMode = true;
    const resolvedIdx = index != null && index >= 0
      ? index
      : this.state.messages.findIndex((m) => Number(m.id) === numId);

    if (range && this.state.lastToggledMessageIndex >= 0 && resolvedIdx >= 0) {
      const start = Math.min(this.state.lastToggledMessageIndex, resolvedIdx);
      const end = Math.max(this.state.lastToggledMessageIndex, resolvedIdx);
      for (let i = start; i <= end; i++) {
        const m = this.state.messages[i];
        if (m && m.id != null) {
          this.state.selectedMessageIds.add(Number(m.id));
        }
      }
    } else {
      if (this.state.selectedMessageIds.has(numId)) {
        this.state.selectedMessageIds.delete(numId);
      } else {
        this.state.selectedMessageIds.add(numId);
      }
    }

    if (resolvedIdx >= 0) {
      this.state.lastToggledMessageIndex = resolvedIdx;
    }

    if (this.state.selectedMessageIds.size === 0) {
      this.state.isMultiSelectMode = false;
      this.state.lastToggledMessageIndex = -1;
    }

    this.notify(EVENT_SELECTION_CHANGED, {
      isMultiSelectMode: this.state.isMultiSelectMode,
      selectedMessageIds: this.state.selectedMessageIds,
    });
  }

  setMultiSelectMode(enabled) {
    const next = Boolean(enabled);
    if (!next) {
      this.state.isMultiSelectMode = false;
      this.state.selectedMessageIds.clear();
      this.state.lastToggledMessageIndex = -1;
    } else {
      this.state.isMultiSelectMode = true;
    }
    this.notify(EVENT_SELECTION_CHANGED, {
      isMultiSelectMode: this.state.isMultiSelectMode,
      selectedMessageIds: this.state.selectedMessageIds,
    });
  }

  selectAllMessages(selectAll = true) {
    if (selectAll) {
      this.state.isMultiSelectMode = true;
      for (const m of this.state.messages) {
        if (m && m.id != null) {
          this.state.selectedMessageIds.add(Number(m.id));
        }
      }
    } else {
      this.state.selectedMessageIds.clear();
      this.state.isMultiSelectMode = false;
      this.state.lastToggledMessageIndex = -1;
    }
    this.notify(EVENT_SELECTION_CHANGED, {
      isMultiSelectMode: this.state.isMultiSelectMode,
      selectedMessageIds: this.state.selectedMessageIds,
    });
  }

  clearMultiSelection() {
    if (!this.state.isMultiSelectMode && this.state.selectedMessageIds.size === 0) return;
    this.state.isMultiSelectMode = false;
    this.state.selectedMessageIds.clear();
    this.state.lastToggledMessageIndex = -1;
    this.notify(EVENT_SELECTION_CHANGED, {
      isMultiSelectMode: false,
      selectedMessageIds: this.state.selectedMessageIds,
    });
  }

  updateMessageRead(messageId, isRead) {
    const rawMsg = this.state.rawMessages.find((m) => m.id === messageId);
    const prevRead = rawMsg ? Boolean(rawMsg.is_read) : null;
    if (rawMsg) {
      rawMsg.is_read = isRead ? 1 : 0;
    }
    const computedMsg = this.state.messages.find((m) => m.id === messageId);
    if (computedMsg) {
      computedMsg.is_read = isRead ? 1 : 0;
    }
    if (
      this.state.activeMessageDetail &&
      this.state.activeMessageDetail.message &&
      this.state.activeMessageDetail.message.id === messageId
    ) {
      this.state.activeMessageDetail.message.is_read = isRead ? 1 : 0;
    }

    // Immediately update folder unread count(s)
    const folderId = (rawMsg && rawMsg.folder_id) || this.state.selectedFolderId;
    if (Array.isArray(this.state.folders)) {
      let updatedFolderCount = false;
      if (folderId != null) {
        const folder = this.state.folders.find((f) => f.id === folderId);
        if (folder) {
          if (this.state.selectedFolderId === folderId && this.state.rawMessages.length > 0) {
            folder.unread_count = this.state.rawMessages.filter((m) => !m.is_read).length;
          } else if (prevRead !== null && prevRead !== Boolean(isRead)) {
            if (isRead) {
              folder.unread_count = Math.max(0, (folder.unread_count || 0) - 1);
            } else {
              folder.unread_count = (folder.unread_count || 0) + 1;
            }
          }
          updatedFolderCount = true;
        }
      }
      if (this.state.selectedFolderId === VIRTUAL_FOLDER_ID_REPLIES_TO_ME) {
        const virtualFolder = this.state.folders.find(
          (f) => f.id === VIRTUAL_FOLDER_ID_REPLIES_TO_ME || f.is_virtual
        );
        if (virtualFolder) {
          virtualFolder.unread_count = this.state.rawMessages.filter((m) => !m.is_from_me && !m.is_read).length;
          updatedFolderCount = true;
        }
      }
      if (updatedFolderCount) {
        this.notify(EVENT_FOLDERS_UPDATED, this.state.folders);
      }
    }

    this.recomputeMessages();
    this.notify(EVENT_MESSAGE_READ_UPDATED, { id: messageId, is_read: isRead ? 1 : 0 });
    if (this.state.parsedFilter != null) {
      this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
    }
  }

  updateMessageReplied(messageId, isReplied = true) {
    if (messageId == null || messageId === "") return;
    const cleanTarget = typeof messageId === "string" ? cleanMsgId(messageId) : String(messageId);
    const matchesTarget = (m) => {
      if (!m) return false;
      if (m.id === messageId || String(m.id) === String(messageId)) return true;
      if (m.message_id && (m.message_id === messageId || cleanMsgId(m.message_id) === cleanTarget)) return true;
      return false;
    };

    const matchedIds = new Set();
    for (const rawMsg of this.state.rawMessages) {
      if (matchesTarget(rawMsg)) {
        rawMsg.is_replied = isReplied ? 1 : 0;
        if (rawMsg.id != null) matchedIds.add(rawMsg.id);
      }
    }
    for (const computedMsg of this.state.messages) {
      if (matchesTarget(computedMsg)) {
        computedMsg.is_replied = isReplied ? 1 : 0;
        if (computedMsg.id != null) matchedIds.add(computedMsg.id);
      }
    }
    if (
      this.state.activeMessageDetail &&
      this.state.activeMessageDetail.message &&
      matchesTarget(this.state.activeMessageDetail.message)
    ) {
      this.state.activeMessageDetail.message.is_replied = isReplied ? 1 : 0;
      if (this.state.activeMessageDetail.message.id != null) {
        matchedIds.add(this.state.activeMessageDetail.message.id);
      }
    }

    if (matchedIds.size > 0) {
      for (const id of matchedIds) {
        this.notify(EVENT_MESSAGE_REPLIED_UPDATED, {
          id,
          message_id: cleanTarget,
          is_replied: isReplied ? 1 : 0,
        });
      }
    } else {
      this.notify(EVENT_MESSAGE_REPLIED_UPDATED, {
        id: messageId,
        message_id: cleanTarget,
        is_replied: isReplied ? 1 : 0,
      });
    }
    if (this.state.parsedFilter != null) {
      this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
    }
  }

  updateMessageTag(messageId, tagKey, tagName, tagColor, tags = undefined) {
    const resolvedTags = Array.isArray(tags)
      ? tags
      : (tagKey ? [{ key: tagKey, tag: tagName || tagKey, color: tagColor || "" }] : []);

    const targetRaw = this.state.rawMessages.find((m) => m.id === messageId);
    const cleanTargetMid = cleanMsgId(targetRaw?.message_id || (typeof messageId === "string" ? messageId : ""));

    const matchesTarget = (m) => {
      if (!m) return false;
      if (m.id === messageId || String(m.id) === String(messageId)) return true;
      if (cleanTargetMid && m.message_id && cleanMsgId(m.message_id) === cleanTargetMid) return true;
      return false;
    };

    for (const rawMsg of this.state.rawMessages) {
      if (matchesTarget(rawMsg)) {
        rawMsg.tag_key = tagKey;
        rawMsg.tag_name = tagName;
        rawMsg.tag_color = tagColor;
        rawMsg.tags = resolvedTags;
      }
    }
    for (const computedMsg of this.state.messages) {
      if (matchesTarget(computedMsg)) {
        computedMsg.tag_key = tagKey;
        computedMsg.tag_name = tagName;
        computedMsg.tag_color = tagColor;
        computedMsg.tags = resolvedTags;
      }
    }
    if (
      this.state.activeMessageDetail &&
      this.state.activeMessageDetail.message &&
      matchesTarget(this.state.activeMessageDetail.message)
    ) {
      this.state.activeMessageDetail.message.tag_key = tagKey;
      this.state.activeMessageDetail.message.tag_name = tagName;
      this.state.activeMessageDetail.message.tag_color = tagColor;
      this.state.activeMessageDetail.message.tags = resolvedTags;
    }
    if (this.state.parsedFilter || this.state.sortKey === "tag") {
      this.recomputeMessages();
    }
    this.notify(EVENT_MESSAGE_TAG_UPDATED, {
      messageId,
      message_id: cleanTargetMid || null,
      tagKey,
      tagName,
      tagColor,
      tags: resolvedTags,
    });
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  updateMessagesTag(messageIds, tagKey, tagName, tagColor, tags = undefined) {
    const idSet = new Set(Array.from(messageIds || []).map((id) => Number(id)));
    if (idSet.size === 0) return;
    const resolvedTags = Array.isArray(tags)
      ? tags
      : (tagKey ? [{ key: tagKey, tag: tagName || tagKey, color: tagColor || "" }] : []);

    for (const rawMsg of this.state.rawMessages) {
      if (idSet.has(Number(rawMsg.id))) {
        rawMsg.tag_key = tagKey;
        rawMsg.tag_name = tagName;
        rawMsg.tag_color = tagColor;
        rawMsg.tags = resolvedTags;
      }
    }
    for (const computedMsg of this.state.messages) {
      if (idSet.has(Number(computedMsg.id))) {
        computedMsg.tag_key = tagKey;
        computedMsg.tag_name = tagName;
        computedMsg.tag_color = tagColor;
        computedMsg.tags = resolvedTags;
      }
    }
    if (
      this.state.activeMessageDetail &&
      this.state.activeMessageDetail.message &&
      idSet.has(Number(this.state.activeMessageDetail.message.id))
    ) {
      this.state.activeMessageDetail.message.tag_key = tagKey;
      this.state.activeMessageDetail.message.tag_name = tagName;
      this.state.activeMessageDetail.message.tag_color = tagColor;
      this.state.activeMessageDetail.message.tags = resolvedTags;
    }
    if (this.state.parsedFilter || this.state.sortKey === "tag") {
      this.recomputeMessages();
    }
    for (const id of idSet) {
      this.notify(EVENT_MESSAGE_TAG_UPDATED, {
        messageId: id,
        tagKey,
        tagName,
        tagColor,
        tags: resolvedTags,
      });
    }
    this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
  }

  setActiveMessageDetail(detail) {
    this.state.activeMessageDetail = detail;
    if (detail?.message?.id != null && typeof detail.message.is_patch === "boolean") {
      const targetId = Number(detail.message.id);
      const isPatchVal = detail.message.is_patch;
      let patchFlagChanged = false;
      for (const rawMsg of this.state.rawMessages) {
        if (Number(rawMsg.id) === targetId && Boolean(rawMsg.is_patch) !== isPatchVal) {
          rawMsg.is_patch = isPatchVal;
          patchFlagChanged = true;
        }
      }
      for (const computedMsg of this.state.messages) {
        if (Number(computedMsg.id) === targetId && Boolean(computedMsg.is_patch) !== isPatchVal) {
          computedMsg.is_patch = isPatchVal;
          patchFlagChanged = true;
        }
      }
      if (patchFlagChanged && this.state.parsedFilter) {
        this.recomputeMessages();
        this.notify(EVENT_MESSAGES_UPDATED, this.state.messages);
      }
    }
    this.state.activeNotes = {};
    const rawComments = Array.isArray(detail?.comments)
      ? detail.comments
      : Array.isArray(detail?.comments?.comments)
        ? detail.comments.comments
        : [];
    if (detail && detail.comments && !Array.isArray(detail.comments) && Array.isArray(detail.comments.comments)) {
      detail.comments = rawComments;
    }
    for (const c of rawComments) {
      const file = c.file_path || c.file;
      const lineNo = c.line_no != null ? c.line_no : c.lineNo;
      if (file != null && lineNo != null) {
        const normSide = (c.side === "left" || c.side === "old") ? "old" : "new";
        const baseKey = `${file}:${lineNo}`;
        const existing = this.state.activeNotes[baseKey];
        const key = (existing && existing.side !== normSide) ? `${file}:${lineNo}:${normSide}` : baseKey;
        this.state.activeNotes[key] = {
          id: c.id,
          file: file,
          file_path: file,
          line_no: Number(lineNo),
          lineNo: Number(lineNo),
          side: normSide,
          text: c.text,
          state: c.state || "draft",
          author: c.author || "user",
        };
      }
    }
    this.notify(EVENT_NOTES_UPDATED, this.state.activeNotes);
    this.notify(EVENT_MESSAGE_DETAIL_LOADED, detail);
  }

  setNote(file, lineNo, text, side = "new") {
    const normSide = (side === "left" || side === "old") ? "old" : "new";
    const baseKey = `${file}:${lineNo}`;
    const sideKey = `${file}:${lineNo}:${normSide}`;
    let key = baseKey;
    if (this.state.activeNotes[sideKey]) {
      key = sideKey;
    } else if (this.state.activeNotes[baseKey] && this.state.activeNotes[baseKey].side && this.state.activeNotes[baseKey].side !== normSide) {
      key = sideKey;
    }

    const trimmed = text ? text.trim() : "";
    const activeMsg = this.state.activeMessageDetail?.message;
    const msgId = activeMsg?.id || this.state.selectedMessageId;

    if (!trimmed) {
      const existing = this.state.activeNotes[key] || this.state.activeNotes[baseKey];
      delete this.state.activeNotes[key];
      if (key !== baseKey && this.state.activeNotes[baseKey]?.side === normSide) {
        delete this.state.activeNotes[baseKey];
      }
      if (existing && existing.id && msgId != null) {
        deleteMessageComment(msgId, existing.id).catch((err) => {
          console.error("Failed to delete comment:", err);
        });
      }
    } else {
      const existing = this.state.activeNotes[key] || {};
      const noteObj = {
        ...existing,
        file,
        file_path: file,
        line_no: Number(lineNo),
        lineNo: Number(lineNo),
        side: normSide,
        text: trimmed,
        state: existing.state || "draft",
        author: existing.author || "user",
      };
      this.state.activeNotes[key] = noteObj;
      if (msgId != null) {
        saveMessageComment(msgId, {
          file,
          line_no: Number(lineNo),
          side: normSide,
          text: trimmed,
          state: noteObj.state,
          author: noteObj.author,
          comment_id: existing.id || undefined,
        }).then((res) => {
          if (res?.comment?.id && this.state.activeNotes[key]) {
            this.state.activeNotes[key].id = res.comment.id;
          }
        }).catch((err) => {
          console.error("Failed to save comment:", err);
        });
      }
    }
    if (this.state.activeMessageDetail) {
      this.state.activeMessageDetail.comments = this.getNotesList();
    }
    this.notify(EVENT_NOTES_UPDATED, this.state.activeNotes);
  }

  async discardDraftNotes(messageId) {
    const msgId = messageId || this.state.activeMessageDetail?.message?.id || this.state.selectedMessageId;
    if (msgId != null) {
      try {
        await discardDraftComments(msgId);
      } catch (err) {
        console.error("Failed to discard draft comments:", err);
      }
    }
    for (const [k, n] of Object.entries(this.state.activeNotes)) {
      if (!n.state || n.state === "draft" || n.state === "submitted") {
        delete this.state.activeNotes[k];
      }
    }
    if (this.state.activeMessageDetail) {
      this.state.activeMessageDetail.comments = this.getNotesList();
    }
    this.notify(EVENT_NOTES_UPDATED, this.state.activeNotes);
  }

  getNotesList() {
    return Object.values(this.state.activeNotes);
  }

  setContainerWidth(width) {
    if (this.state.containerWidth !== width) {
      this.state.containerWidth = width;
      this.notify(EVENT_WIDTH_RESIZED, width);
    }
  }

  // Keyboard Navigation: j = next, k = prev
  selectNextMessage() {
    const nextIdx = this.state.selectedMessageIndex + 1;
    if (nextIdx < this.state.messages.length) {
      this.selectMessageIndex(nextIdx);
    }
  }

  selectPrevMessage() {
    const prevIdx = this.state.selectedMessageIndex - 1;
    if (prevIdx >= 0) {
      this.selectMessageIndex(prevIdx);
    }
  }

  setSeriesList(list) {
    this.state.seriesList = Array.isArray(list)
      ? list.filter((s) => s && s.status !== "sent")
      : [];
    this.notify(EVENT_SERIES_LIST_UPDATED, this.state.seriesList);
  }

  setSeriesBusy(seriesId, isBusy) {
    if (!seriesId) return;
    const changed = isBusy
      ? !this.state.seriesBusyIds.has(seriesId)
      : this.state.seriesBusyIds.has(seriesId);
    if (isBusy) {
      this.state.seriesBusyIds.add(seriesId);
    } else {
      this.state.seriesBusyIds.delete(seriesId);
    }
    if (changed) {
      this.notify(EVENT_SERIES_LIST_UPDATED, this.state.seriesList);
    }
  }

  isSeriesBusy(seriesId) {
    if (!seriesId) return false;
    if (this.state.seriesBusyIds.has(seriesId)) return true;
    const item = this.state.seriesList.find((s) => s && s.series_id === seriesId);
    return Boolean(item && item.status === "sending");
  }

  isAnySeriesSending() {
    if (this.state.seriesBusyIds.size > 0) return true;
    return this.state.seriesList.some((s) => s && s.status === "sending");
  }

  selectSeries(seriesId) {
    this.state.selectedSeriesId = seriesId || null;
    if (seriesId) {
      this.state.selectedMessageId = null;
      this.state.selectedMessageIndex = -1;
      this.state.activeMessageDetail = null;
    }
    this.notify(EVENT_SERIES_SELECTED, this.state.selectedSeriesId);
  }

  updateSeriesProgress(progress) {
    if (!progress || !progress.series_id) return;
    this.state.seriesProgress[progress.series_id] = progress;
    const isSeriesCompleted = progress.seq_index == null && progress.status === "sent";
    const isTerminal =
      progress.status === "failed" ||
      progress.status === "paused" ||
      isSeriesCompleted;
    if (isTerminal) {
      this.state.seriesBusyIds.delete(progress.series_id);
    } else if (progress.status === "sending" || progress.seq_index != null) {
      this.state.seriesBusyIds.add(progress.series_id);
    }
    if (isSeriesCompleted) {
      const prevLen = this.state.seriesList.length;
      this.state.seriesList = this.state.seriesList.filter((s) => s && s.series_id !== progress.series_id);
      if (this.state.seriesList.length !== prevLen) {
        this.notify(EVENT_SERIES_LIST_UPDATED, this.state.seriesList);
      }
      if (this.state.selectedSeriesId === progress.series_id) {
        this.selectSeries(null);
      }
      this.notify(EVENT_SERIES_PROGRESS_UPDATED, progress);
      return;
    }
    const item = this.state.seriesList.find((s) => s.series_id === progress.series_id);
    if (item && progress.status) {
      if (progress.seq_index != null) {
        if (progress.status === "failed" || progress.status === "paused") {
          item.status = progress.status;
        } else {
          item.status = "sending";
        }
        if (Array.isArray(item.items)) {
          const target = item.items.find((it) => it.seq_index === progress.seq_index);
          if (target) {
            target.status = progress.status;
            if (progress.error_message) {
              target.error_message = progress.error_message;
            }
          }
        }
      } else {
        item.status = progress.status;
      }
      this.notify(EVENT_SERIES_LIST_UPDATED, this.state.seriesList);
    }
    this.notify(EVENT_SERIES_PROGRESS_UPDATED, progress);
  }
}

export const store = new UndineDStore();
