package mcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/parser"
)

func (s *Server) toolUpdateEmailTags(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	logReject := func(idCount int, addRaw, removeRaw []string, reason string) {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf(
			"MCP access: update_email_tags(ids=%d, add=%s, remove=%s) -> REJECTED (%s) (%.1fms)",
			idCount, formatStringListForLog(addRaw), formatStringListForLog(removeRaw), reason, durMs,
		))
	}

	rawMsgIDs, hasMsgIDs, err := parseStrictStringArray(args, "message_ids")
	if err != nil {
		logReject(0, nil, nil, err.Error())
		return nil, err
	}
	if !hasMsgIDs {
		rawMsgIDs = nil
	}

	addRaw, _, err := parseStrictStringArray(args, "add_tags")
	if err != nil {
		logReject(len(rawMsgIDs), nil, nil, err.Error())
		return nil, err
	}
	removeRaw, _, err := parseStrictStringArray(args, "remove_tags")
	if err != nil {
		logReject(len(rawMsgIDs), addRaw, nil, err.Error())
		return nil, err
	}
	replaceRaw, hasReplace, err := parseStrictStringArray(args, "replace_tags")
	if err != nil {
		logReject(len(rawMsgIDs), addRaw, removeRaw, err.Error())
		return nil, err
	}

	scope := strings.TrimSpace(getString(args, "scope"))
	folderPtr := getStringPtr(args, "folder")
	dryRun := getBool(args, "dry_run", false)

	res, err := s.messageService().BatchUpdateTags(service.BatchUpdateTagsRequest{
		MessageIDs:     rawMsgIDs,
		AddTags:        addRaw,
		RemoveTags:     removeRaw,
		ReplaceTags:    replaceRaw,
		HasReplaceTags: hasReplace,
		Scope:          scope,
		Folder:         folderPtr,
		DryRun:         dryRun,
	})
	if err != nil {
		var inv *service.InvalidParamsError
		if errors.As(err, &inv) {
			logReject(len(rawMsgIDs), addRaw, removeRaw, err.Error())
			return nil, inv
		}
		return nil, err
	}

	results := make([]map[string]interface{}, 0, len(res.Results))
	for _, item := range res.Results {
		results = append(results, map[string]interface{}{
			"id":               item.ID,
			"message_id":       item.MessageID,
			"folder_name":      item.FolderName,
			"before_tags":      item.BeforeTags,
			"after_tags":       item.AfterTags,
			"changed":          item.Changed,
			"imap_sync_queued": item.IMAPSyncQueued,
		})
	}

	folderLog := "None"
	if res.FolderFilter != nil {
		if sFilter, ok := res.FolderFilter.(string); ok && sFilter != "" {
			folderLog = strconv.Quote(sFilter)
		}
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf(
		"MCP access: update_email_tags(ids=%d, scope=%q, folder=%s, add=%s, remove=%s, dry_run=%v) -> SUCCESS (updated=%d, imap_sync_queued=%d) (%.1fms)",
		len(rawMsgIDs), res.Scope, folderLog, formatStringListForLog(res.CanonicalAddTags), formatStringListForLog(res.CanonicalRemoveTags), res.DryRun, res.UpdatedCount, res.IMAPSyncQueuedCount, durMs,
	))

	return map[string]interface{}{
		"success":                true,
		"dry_run":                res.DryRun,
		"scope":                  res.Scope,
		"folder_filter":          res.FolderFilter,
		"updated_count":          res.UpdatedCount,
		"unchanged_count":        res.UnchangedCount,
		"imap_sync_queued_count": res.IMAPSyncQueuedCount,
		"results":                results,
		"not_found":              res.NotFound,
	}, nil
}

func (s *Server) toolListFolders(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	folderMaps := make([]map[string]interface{}, 0)
	repliesUnread := 0

	if s.DB != nil {
		folders, err := s.messageService().ListFoldersWithVirtual()
		if err != nil {
			return nil, fmt.Errorf("failed to list folders: %w", err)
		}
		folderMaps = make([]map[string]interface{}, 0, len(folders))
		for _, f := range folders {
			if f == nil {
				continue
			}
			if constants.IsVirtualFolderID(f.ID) {
				repliesUnread = f.UnreadCount
			}
			folderMaps = append(folderMaps, map[string]interface{}{
				"id":              f.ID,
				"name":            f.Name,
				"last_synced_uid": f.LastSyncedUID,
				"sync_enabled":    f.SyncEnabled,
				"is_imap":         f.IsIMAP,
				"is_virtual":      f.IsVirtual,
				"unread_count":    f.UnreadCount,
				"total_count":     f.TotalCount,
			})
		}
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf(
		"MCP access: list_folders() -> %d folders (replies_to_me_unread=%d) (%.1fms)",
		len(folderMaps), repliesUnread, durMs,
	))

	return map[string]interface{}{
		"folders": folderMaps,
	}, nil
}

func (s *Server) toolListTags(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	folderPtr := getStringPtr(args, "folder")
	folderName := ""
	if folderPtr != nil {
		folderName = strings.TrimSpace(*folderPtr)
	}

	tagCounts := make(map[string]int)
	if s.DB != nil {
		if folderName != "" && constants.IsRepliesToMeFolder(folderName) {
			repliesRes, err := s.messageService().ComputeRepliesToMe()
			if err != nil {
				return nil, fmt.Errorf("failed to compute %s: %w", constants.FolderRepliesToMe, err)
			}
			for _, m := range repliesRes.Messages {
				for _, tag := range database.ExtractUserTagsFromFlags(m.Flags) {
					tagCounts[tag]++
				}
			}
		} else {
			counts, err := s.DB.GetTagCounts(folderName)
			if err != nil {
				return nil, fmt.Errorf("failed to query tag counts: %w", err)
			}
			tagCounts = counts
		}
	}

	// Aggregate counts case-insensitively while preserving representative casing.
	lowerCounts := make(map[string]int, len(tagCounts))
	lowerCaseName := make(map[string]string, len(tagCounts))
	for tag, cnt := range tagCounts {
		lower := strings.ToLower(tag)
		lowerCounts[lower] += cnt
		if _, ok := lowerCaseName[lower]; !ok {
			lowerCaseName[lower] = tag
		}
	}

	configuredTags := config.DefaultTags()
	if s.Config != nil && len(s.Config.Tags) > 0 {
		configuredTags = s.Config.Tags
	}

	configuredKeys := make([]string, 0, len(configuredTags))
	configuredLower := make(map[string]struct{}, len(configuredTags))
	for k := range configuredTags {
		configuredKeys = append(configuredKeys, k)
		configuredLower[strings.ToLower(k)] = struct{}{}
	}
	configuredKeys = sortTagList(configuredKeys)

	colorLabels := make([]map[string]interface{}, 0, len(configuredKeys))
	for _, key := range configuredKeys {
		def := configuredTags[key]
		colorLabels = append(colorLabels, map[string]interface{}{
			"tag":          key,
			"display_name": def.Tag,
			"color":        def.Color,
			"count":        lowerCounts[strings.ToLower(key)],
		})
	}

	customKeys := make([]string, 0)
	for lower, name := range lowerCaseName {
		if _, isConfigured := configuredLower[lower]; !isConfigured {
			customKeys = append(customKeys, name)
		}
	}
	sort.Slice(customKeys, func(i, j int) bool {
		return strings.ToLower(customKeys[i]) < strings.ToLower(customKeys[j])
	})

	customTags := make([]map[string]interface{}, 0, len(customKeys))
	for _, tag := range customKeys {
		customTags = append(customTags, map[string]interface{}{
			"tag":   tag,
			"count": lowerCounts[strings.ToLower(tag)],
		})
	}

	folderDisp := "None"
	if folderName != "" {
		folderDisp = strconv.Quote(folderName)
	}
	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf(
		"MCP access: list_tags(folder=%s) -> %d color_labels, %d custom_tags (%.1fms)",
		folderDisp, len(colorLabels), len(customTags), durMs,
	))

	return map[string]interface{}{
		"color_labels": colorLabels,
		"custom_tags":  customTags,
	}, nil
}

func (s *Server) toolGetUserIdentity(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	var identity config.UserIdentity
	if s.Config != nil {
		identity = s.Config.UserIdentity()
	} else {
		identity = config.NewDefaultConfig().UserIdentity()
	}
	if identity.Aliases == nil {
		identity.Aliases = make([]string, 0)
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf(
		"MCP access: get_user_identity() -> primary=%q, aliases=%d (%.1fms)",
		identity.PrimaryEmail, len(identity.Aliases), durMs,
	))

	return map[string]interface{}{
		"display_name":  identity.DisplayName,
		"primary_email": identity.PrimaryEmail,
		"aliases":       identity.Aliases,
	}, nil
}

type threadCursor struct {
	Offset int `json:"offset"`
}

func encodeThreadCursor(offset int) string {
	// Marshaling a plain integer struct cannot fail.
	b, _ := json.Marshal(threadCursor{Offset: offset})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeThreadCursor(raw string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, newInvalidParamsError("invalid cursor: %v", err)
	}
	var c threadCursor
	if err := json.Unmarshal(b, &c); err != nil || c.Offset < 0 {
		return 0, newInvalidParamsError("invalid cursor payload")
	}
	return c.Offset, nil
}

func isMetaHydrated(m *database.ThreadMessageMeta) bool {
	if m.HasBodyPlain {
		return true
	}
	if m.FilePath != "" {
		if _, err := os.Stat(m.FilePath); err == nil {
			return true
		}
	}
	return false
}

func tagSetsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string]struct{}, len(a))
	for _, t := range a {
		m[strings.ToLower(t)] = struct{}{}
	}
	for _, t := range b {
		if _, ok := m[strings.ToLower(t)]; !ok {
			return false
		}
	}
	return true
}

type threadSummary struct {
	threadID             string
	rootMsgID            string
	subject              string
	authorName           string
	authorAddr           string
	latestDate           string
	latestEpoch          int64
	patchCountInFolder   int
	totalMessages        int
	replyCount           int
	unreadReplyCount     int
	hasUnreadReplyCount  bool
	folderMessageIDs     []int64
	tags                 []string
	tagsConsistent       bool
	hasMyReply           bool
	hasUnhydratedReplies bool
}

func paginateAndFormatThreads(summaries []threadSummary, sortMode string, offset, limit int) (int, interface{}, []map[string]interface{}) {
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].latestEpoch != summaries[j].latestEpoch {
			if sortMode == "latest_date_asc" {
				return summaries[i].latestEpoch < summaries[j].latestEpoch
			}
			return summaries[i].latestEpoch > summaries[j].latestEpoch
		}
		return summaries[i].threadID < summaries[j].threadID
	})

	totalThreads := len(summaries)
	if offset > totalThreads {
		offset = totalThreads
	}
	end := offset + limit
	if end > totalThreads {
		end = totalThreads
	}
	page := summaries[offset:end]

	var nextCursor interface{}
	if end < totalThreads {
		nextCursor = encodeThreadCursor(end)
	}

	threadMaps := make([]map[string]interface{}, 0, len(page))
	for _, ts := range page {
		entry := map[string]interface{}{
			"thread_id":                ts.threadID,
			"root_message_id":          ts.rootMsgID,
			"subject":                  ts.subject,
			"author_name":              ts.authorName,
			"author_addr":              ts.authorAddr,
			"latest_date":              ts.latestDate,
			"patch_count_in_folder":    ts.patchCountInFolder,
			"total_messages_in_thread": ts.totalMessages,
			"reply_count":              ts.replyCount,
			"folder_message_ids":       ts.folderMessageIDs,
			"tags":                     ts.tags,
			"tags_consistent":          ts.tagsConsistent,
			"has_my_reply":             ts.hasMyReply,
			"has_unhydrated_replies":   ts.hasUnhydratedReplies,
		}
		if ts.hasUnreadReplyCount {
			entry["unread_reply_count"] = ts.unreadReplyCount
		}
		threadMaps = append(threadMaps, entry)
	}
	return totalThreads, nextCursor, threadMaps
}

func summarizeMessageFlagsTags(flagStrings []string) ([]string, bool) {
	tagUnionMap := make(map[string]string)
	var firstTagSet []string
	tagsConsistent := true

	for idx, flags := range flagStrings {
		mTags := database.ExtractUserTagsFromFlags(flags)
		if idx == 0 {
			firstTagSet = mTags
		} else if !tagSetsEqual(firstTagSet, mTags) {
			tagsConsistent = false
		}
		for _, t := range mTags {
			lower := strings.ToLower(t)
			if _, exists := tagUnionMap[lower]; !exists {
				tagUnionMap[lower] = t
			}
		}
	}

	unionTags := make([]string, 0, len(tagUnionMap))
	for _, t := range tagUnionMap {
		unionTags = append(unionTags, t)
	}
	return sortTagList(unionTags), tagsConsistent
}

func buildRepliesToMeThreadSummaries(
	res *service.RepliesToMeResult,
	excludeSet, hasTagSet, withoutTagSet map[string]struct{},
	patchesOnly bool,
) []threadSummary {
	summaries := make([]threadSummary, 0, len(res.Subtrees))
	for _, sub := range res.Subtrees {
		if sub == nil || sub.Root == nil {
			continue
		}
		if len(excludeSet) > 0 {
			if _, excluded := excludeSet[strings.ToLower(strings.TrimSpace(sub.Root.FromAddr))]; excluded {
				continue
			}
		}

		msgIDs := make([]int64, 0, len(sub.Messages))
		flagStrings := make([]string, 0, len(sub.Messages))
		patchCount := 0
		for _, m := range sub.Messages {
			msgIDs = append(msgIDs, m.ID)
			flagStrings = append(flagStrings, m.Flags)
			if m.IsPatch {
				patchCount++
			}
		}

		if patchesOnly && patchCount == 0 {
			continue
		}

		unionTags, tagsConsistent := summarizeMessageFlagsTags(flagStrings)
		if !tagsMatchFilters(unionTags, hasTagSet, withoutTagSet) {
			continue
		}

		summaries = append(summaries, threadSummary{
			threadID:             ComputeThreadID(sub.RootCleanMsgID),
			rootMsgID:            sub.RootCleanMsgID,
			subject:              sub.Root.Subject,
			authorName:           sub.Root.FromName,
			authorAddr:           sub.Root.FromAddr,
			latestDate:           sub.LatestDate,
			latestEpoch:          sub.LatestEpoch,
			patchCountInFolder:   patchCount,
			totalMessages:        len(sub.Messages),
			replyCount:           sub.ReplyCount,
			unreadReplyCount:     sub.UnreadReplyCount,
			hasUnreadReplyCount:  true,
			folderMessageIDs:     msgIDs,
			tags:                 unionTags,
			tagsConsistent:       tagsConsistent,
			hasMyReply:           sub.HasMyFollowUp,
			hasUnhydratedReplies: sub.HasUnhydrated,
		})
	}
	return summaries
}

func (s *Server) toolListThreads(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	folderPtr := getStringPtr(args, "folder")
	folderName := ""
	if folderPtr != nil {
		folderName = strings.TrimSpace(*folderPtr)
	}

	limit := getInt(args, "limit", 30)
	if limit < 1 || limit > 200 {
		return nil, newInvalidParamsError("limit must be between 1 and 200 (got %d)", limit)
	}

	cursorPtr := getStringPtr(args, "cursor")
	offset := 0
	if cursorPtr != nil && strings.TrimSpace(*cursorPtr) != "" {
		decodedOffset, err := decodeThreadCursor(strings.TrimSpace(*cursorPtr))
		if err != nil {
			return nil, err
		}
		offset = decodedOffset
	}

	excludeRaw, _, err := parseStrictStringArray(args, "exclude_from")
	if err != nil {
		return nil, err
	}
	hasTagsRaw, _, err := parseStrictStringArray(args, "has_tags")
	if err != nil {
		return nil, err
	}
	withoutTagsRaw, _, err := parseStrictStringArray(args, "without_tags")
	if err != nil {
		return nil, err
	}
	patchesOnly := getBool(args, "patches_only", false)

	sortMode := strings.TrimSpace(getString(args, "sort"))
	if sortMode == "" {
		sortMode = "latest_date_desc"
	}
	if sortMode != "latest_date_desc" && sortMode != "latest_date_asc" {
		return nil, newInvalidParamsError("invalid sort %q: expected 'latest_date_desc' or 'latest_date_asc'", sortMode)
	}

	if s.DB == nil {
		return map[string]interface{}{
			"total_threads": 0,
			"returned":      0,
			"next_cursor":   nil,
			"threads":       make([]map[string]interface{}, 0),
		}, nil
	}

	excludeSet := normalizeLowerSet(s.expandAddressTerms(excludeRaw))
	hasTagSet := normalizeLowerSet(hasTagsRaw)
	withoutTagSet := normalizeLowerSet(withoutTagsRaw)

	var summaries []threadSummary
	if folderName != "" && constants.IsRepliesToMeFolder(folderName) {
		repliesRes, compErr := s.messageService().ComputeRepliesToMe()
		if compErr != nil {
			return nil, fmt.Errorf("failed to compute %s: %w", constants.FolderRepliesToMe, compErr)
		}
		summaries = buildRepliesToMeThreadSummaries(repliesRes, excludeSet, hasTagSet, withoutTagSet, patchesOnly)
	} else {
		summaries, err = s.buildStandardThreadSummaries(folderName, excludeSet, hasTagSet, withoutTagSet, patchesOnly)
		if err != nil {
			return nil, err
		}
	}

	totalThreads, nextCursor, threadMaps := paginateAndFormatThreads(summaries, sortMode, offset, limit)

	folderLog := "None"
	if folderName != "" {
		folderLog = strconv.Quote(folderName)
	}
	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf(
		"MCP access: list_threads(folder=%s, exclude_from=%s, without_tags=%s) -> %d threads (%.1fms)",
		folderLog, formatStringListForLog(excludeRaw), formatStringListForLog(withoutTagsRaw), len(threadMaps), durMs,
	))

	return map[string]interface{}{
		"total_threads": totalThreads,
		"returned":      len(threadMaps),
		"next_cursor":   nextCursor,
		"threads":       threadMaps,
	}, nil
}

func (s *Server) buildStandardThreadSummaries(
	folderName string,
	excludeSet, hasTagSet, withoutTagSet map[string]struct{},
	patchesOnly bool,
) ([]threadSummary, error) {
	allMeta, err := s.DB.ListAllMessagesMeta()
	if err != nil {
		return nil, fmt.Errorf("failed to query thread messages: %w", err)
	}

	// Build Message-ID -> representative metadata map to resolve multi-hop thread roots accurately.
	byCleanID := make(map[string]*database.ThreadMessageMeta, len(allMeta))
	for _, m := range allMeta {
		clean := parser.CleanMsgID(m.MessageID)
		if clean == "" {
			continue
		}
		existing, ok := byCleanID[clean]
		if !ok || (!existing.HasBodyPlain && m.HasBodyPlain) {
			byCleanID[clean] = m
		}
	}

	parentOf := func(m *database.ThreadMessageMeta) string {
		self := parser.CleanMsgID(m.MessageID)
		if refs := parser.ExtractMsgIDs(m.ReferencesHeader); len(refs) > 0 {
			for _, r := range refs {
				if r != "" && r != self {
					return r
				}
			}
		}
		if inReplies := parser.ExtractMsgIDs(m.InReplyTo); len(inReplies) > 0 {
			for _, r := range inReplies {
				if r != "" && r != self {
					return r
				}
			}
		}
		return ""
	}

	rootCache := make(map[string]string, len(allMeta))
	findRoot := func(m *database.ThreadMessageMeta) string {
		self := parser.CleanMsgID(m.MessageID)
		if self != "" {
			if cached, ok := rootCache[self]; ok {
				return cached
			}
		}
		visited := make(map[string]struct{})
		curr := m
		currID := self
		if currID == "" {
			currID = fmt.Sprintf("local-%d", m.ID)
		}
		for {
			visited[currID] = struct{}{}
			p := parentOf(curr)
			if p == "" {
				break
			}
			if _, loop := visited[p]; loop {
				break
			}
			currID = p
			parentMeta, exists := byCleanID[p]
			if !exists {
				break
			}
			curr = parentMeta
		}
		if self != "" {
			rootCache[self] = currID
		}
		return currID
	}

	type threadBucket struct {
		rootID     string
		allMsgs    []*database.ThreadMessageMeta
		folderMsgs []*database.ThreadMessageMeta
	}
	buckets := make(map[string]*threadBucket)
	for _, m := range allMeta {
		rootID := findRoot(m)
		b, ok := buckets[rootID]
		if !ok {
			b = &threadBucket{rootID: rootID}
			buckets[rootID] = b
		}
		b.allMsgs = append(b.allMsgs, m)
		if folderName == "" || m.FolderName == folderName {
			b.folderMsgs = append(b.folderMsgs, m)
		}
	}

	selfAddrs := s.selfAddressSet()

	summaries := make([]threadSummary, 0, len(buckets))
	for _, b := range buckets {
		if len(b.folderMsgs) == 0 {
			continue
		}

		// Pick root representative message for subject/author.
		var rootRep *database.ThreadMessageMeta
		for _, m := range b.allMsgs {
			if parser.CleanMsgID(m.MessageID) == b.rootID {
				if rootRep == nil || (!rootRep.HasBodyPlain && m.HasBodyPlain) {
					rootRep = m
				}
			}
		}
		if rootRep == nil {
			// Fallback to earliest non-reply message, else earliest message overall.
			for _, m := range b.allMsgs {
				if !isReplySubject(m.Subject) {
					if rootRep == nil || m.EpochTimestamp < rootRep.EpochTimestamp {
						rootRep = m
					}
				}
			}
		}
		if rootRep == nil {
			rootRep = b.allMsgs[0]
		}

		// Apply exclude_from on root author.
		if len(excludeSet) > 0 {
			if _, excluded := excludeSet[strings.ToLower(strings.TrimSpace(rootRep.FromAddr))]; excluded {
				continue
			}
		}

		// Compute folder-scoped stats and tags.
		folderMsgIDs := make([]int64, 0, len(b.folderMsgs))
		flagStrings := make([]string, 0, len(b.folderMsgs))
		patchInFolderSeen := make(map[string]struct{})
		patchCountInFolder := 0

		for _, m := range b.folderMsgs {
			folderMsgIDs = append(folderMsgIDs, m.ID)
			flagStrings = append(flagStrings, m.Flags)
			if m.IsPatch {
				if folderName == "" {
					key := parser.CleanMsgID(m.MessageID)
					if key == "" {
						key = fmt.Sprintf("id-%d", m.ID)
					}
					if _, dup := patchInFolderSeen[key]; !dup {
						patchInFolderSeen[key] = struct{}{}
						patchCountInFolder++
					}
				} else {
					patchCountInFolder++
				}
			}
		}

		if patchesOnly && patchCountInFolder == 0 {
			continue
		}

		unionTags, tagsConsistent := summarizeMessageFlagsTags(flagStrings)

		// Apply has_tags / without_tags filters.
		if !tagsMatchFilters(unionTags, hasTagSet, withoutTagSet) {
			continue
		}

		// Deduplicate across all folders in the thread for thread-wide metrics.
		type uniqueMsgInfo struct {
			cleanID  string
			rep      *database.ThreadMessageMeta
			hydrated bool
			isPatch  bool
		}
		uniqueMsgs := make(map[string]*uniqueMsgInfo)
		latestEpoch := int64(0)
		latestDate := ""
		hasMyReply := false

		for _, m := range b.allMsgs {
			if m.EpochTimestamp > latestEpoch || (latestEpoch == 0 && latestDate == "") {
				latestEpoch = m.EpochTimestamp
				latestDate = m.Date
			}
			clean := parser.CleanMsgID(m.MessageID)
			if clean == "" {
				clean = fmt.Sprintf("id-%d", m.ID)
			}
			hydrated := isMetaHydrated(m)
			info, exists := uniqueMsgs[clean]
			if !exists {
				info = &uniqueMsgInfo{
					cleanID:  clean,
					rep:      m,
					hydrated: hydrated,
					isPatch:  m.IsPatch,
				}
				uniqueMsgs[clean] = info
			} else {
				if hydrated {
					info.hydrated = true
					if !isMetaHydrated(info.rep) {
						info.rep = m
					}
				}
				if m.IsPatch {
					info.isPatch = true
				}
			}
			if m.IsReplied {
				hasMyReply = true
			}
		}

		replyCount := 0
		hasUnhydratedReplies := false
		for clean, info := range uniqueMsgs {
			isRoot := clean == b.rootID
			isReply := !isRoot && (isReplySubject(info.rep.Subject) || !info.isPatch)
			if isReply {
				replyCount++
				if _, isSelf := selfAddrs[strings.ToLower(strings.TrimSpace(info.rep.FromAddr))]; isSelf {
					hasMyReply = true
				}
				if !info.hydrated {
					hasUnhydratedReplies = true
				}
			}
		}

		summaries = append(summaries, threadSummary{
			threadID:             ComputeThreadID(b.rootID),
			rootMsgID:            b.rootID,
			subject:              rootRep.Subject,
			authorName:           rootRep.FromName,
			authorAddr:           rootRep.FromAddr,
			latestDate:           latestDate,
			latestEpoch:          latestEpoch,
			patchCountInFolder:   patchCountInFolder,
			totalMessages:        len(uniqueMsgs),
			replyCount:           replyCount,
			folderMessageIDs:     folderMsgIDs,
			tags:                 unionTags,
			tagsConsistent:       tagsConsistent,
			hasMyReply:           hasMyReply,
			hasUnhydratedReplies: hasUnhydratedReplies,
		})
	}

	return summaries, nil
}
