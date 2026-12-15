package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/lkml/patch"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/parser"
)

var (
	patchSeqSubjectRe   = regexp.MustCompile(`\[[^\]]*?(\d+)\s*/\s*(\d+)[^\]]*\]`)
	mboxFromEscapeRe    = regexp.MustCompile(`(?m)^(>*From )`)
	reviewTrailerLineRe = regexp.MustCompile(`^(Reviewed-by|Acked-by|Tested-by|Suggested-by|Reported-by|Fixes):\s+.+$`)
)

func messageDedupKey(m *database.Message) string {
	if clean := parser.CleanMsgID(m.MessageID); clean != "" {
		return clean
	}
	return fmt.Sprintf("id-%d", m.ID)
}

func (s *Server) loadThreadMessages(orig *database.Message, fallbackMsgID string) ([]*database.Message, error) {
	targetID := fallbackMsgID
	if orig != nil {
		targetID = orig.MessageID
	}
	msgs, err := s.DB.GetThreadHierarchy(targetID)
	if err != nil {
		return nil, err
	}
	if orig != nil {
		foundOrig := false
		for _, m := range msgs {
			if m.ID == orig.ID {
				foundOrig = true
				break
			}
		}
		if !foundOrig {
			msgs = append([]*database.Message{orig}, msgs...)
		}
	}
	return msgs, nil
}

const maxThreadHydratePerCall = 20

func (s *Server) hydrateMessageOnDemand(msg *database.Message) (*database.Message, bool, error) {
	if msg == nil {
		return nil, false, nil
	}
	if s.tryHydrateFromLocalDisk(msg) {
		return msg, true, nil
	}
	hydratedMsg, fetched, err := s.messageService().HydrateFromIMAP(msg)
	if err != nil {
		return msg, false, err
	}
	if hydratedMsg != nil {
		msg = hydratedMsg
	}
	if s.tryHydrateFromLocalDisk(msg) || fetched {
		return msg, true, nil
	}
	return msg, false, nil
}

func formatThreadContextEntry(
	m *database.Message,
	hydrated bool,
	includeDiff bool,
	folders []string,
	folderIDs []int64,
	tags []string,
	hydrationErr string,
) map[string]interface{} {
	bodyOut := m.BodyPlain
	if !includeDiff {
		bodyOut = StripUnifiedDiff(bodyOut)
	}
	entry := map[string]interface{}{
		"id":            m.ID,
		"message_id":    m.MessageID,
		"folder_name":   m.FolderName,
		"folders":       folders,
		"folder_ids":    folderIDs,
		"subject":       m.Subject,
		"from_name":     m.FromName,
		"from_addr":     m.FromAddr,
		"to_addr":       m.ToAddr,
		"cc_addr":       m.CcAddr,
		"date":          m.Date,
		"in_reply_to":   m.InReplyTo,
		"references":    m.ReferencesHeader,
		"body_plain":    bodyOut,
		"body_hydrated": hydrated,
		"is_patch":      m.IsPatch,
		"tags":          tags,
	}
	if hydrationErr != "" {
		entry["hydration_error"] = hydrationErr
	}
	return entry
}

type parsedAddressFilters struct {
	from          []string
	to            []string
	cc            []string
	recipient     []string
	unsatisfiable bool
}

func (s *Server) parseAddressFilterArgs(args map[string]interface{}) (parsedAddressFilters, error) {
	var out parsedAddressFilters
	fields := []struct {
		key  string
		dest *[]string
	}{
		{key: "from", dest: &out.from},
		{key: "to", dest: &out.to},
		{key: "cc", dest: &out.cc},
		{key: "recipient", dest: &out.recipient},
	}
	for _, f := range fields {
		raw, specified, err := parseStringOrStringArray(args, f.key)
		if err != nil {
			return out, err
		}
		if !specified {
			continue
		}
		expanded := s.expandAddressTerms(raw)
		if len(expanded) == 0 {
			out.unsatisfiable = true
		}
		*f.dest = expanded
	}
	return out, nil
}

func (s *Server) toolListRecentEmails(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	folderStr := getStringPtr(args, "folder")
	limit := getInt(args, "limit", 20)
	if limit < 1 || limit > 500 {
		return nil, newInvalidParamsError("limit must be between 1 and 500 (got %d)", limit)
	}
	offset := getInt(args, "offset", 0)
	if offset < 0 {
		return nil, newInvalidParamsError("offset must be non-negative")
	}

	addrFilters, err := s.parseAddressFilterArgs(args)
	if err != nil {
		return nil, err
	}
	excludeRaw, _, err := parseStrictStringArray(args, "exclude_from")
	if err != nil {
		return nil, err
	}
	hasTags, _, err := parseStrictStringArray(args, "has_tags")
	if err != nil {
		return nil, err
	}
	withoutTags, _, err := parseStrictStringArray(args, "without_tags")
	if err != nil {
		return nil, err
	}
	isPatchPtr := getBoolPtr(args, "is_patch")

	folderName := ""
	if folderStr != nil {
		folderName = strings.TrimSpace(*folderStr)
	}
	isVirtualReplies := folderName != "" && constants.IsRepliesToMeFolder(folderName)

	results := make([]map[string]interface{}, 0)
	if !addrFilters.unsatisfiable && isVirtualReplies {
		if s.DB != nil {
			res, compErr := s.messageService().ComputeRepliesToMe()
			if compErr != nil {
				return nil, fmt.Errorf("failed to compute %s: %w", constants.FolderRepliesToMe, compErr)
			}
			excludeSet := normalizeLowerSet(s.expandAddressTerms(excludeRaw))
			hasTagSet := normalizeLowerSet(hasTags)
			withoutTagSet := normalizeLowerSet(withoutTags)

			filtered := make([]*database.Message, 0, len(res.Messages))
			for _, m := range res.Messages {
				if len(excludeSet) > 0 {
					if _, excluded := excludeSet[strings.ToLower(strings.TrimSpace(m.FromAddr))]; excluded {
						continue
					}
				}
				if !matchesAddressTerms([]string{m.FromName, m.FromAddr}, addrFilters.from) {
					continue
				}
				if !matchesAddressTerms([]string{m.ToAddr}, addrFilters.to) {
					continue
				}
				if !matchesAddressTerms([]string{m.CcAddr}, addrFilters.cc) {
					continue
				}
				if !matchesAddressTerms([]string{m.ToAddr, m.CcAddr}, addrFilters.recipient) {
					continue
				}
				if isPatchPtr != nil && m.IsPatch != *isPatchPtr {
					continue
				}
				mTags := database.ExtractUserTagsFromFlags(m.Flags)
				if !tagsMatchFilters(mTags, hasTagSet, withoutTagSet) {
					continue
				}
				filtered = append(filtered, m)
			}

			sort.SliceStable(filtered, func(i, j int) bool {
				if filtered[i].EpochTimestamp != filtered[j].EpochTimestamp {
					return filtered[i].EpochTimestamp > filtered[j].EpochTimestamp
				}
				return filtered[i].ID > filtered[j].ID
			})

			if offset < len(filtered) {
				end := offset + limit
				if end > len(filtered) {
					end = len(filtered)
				}
				for _, m := range filtered[offset:end] {
					results = append(results, map[string]interface{}{
						"id":          m.ID,
						"message_id":  m.MessageID,
						"folder_name": m.FolderName,
						"subject":     m.Subject,
						"from_addr":   m.FromAddr,
						"from_name":   m.FromName,
						"to_addr":     m.ToAddr,
						"cc_addr":     m.CcAddr,
						"date":        m.Date,
						"is_patch":    m.IsPatch,
						"is_read":     m.IsRead,
						"is_from_me":  m.IsFromMe,
						"tags":        database.ExtractUserTagsFromFlags(m.Flags),
						"thread_id":   ComputeThreadID(resolveMessageRootID(m)),
					})
				}
			}
		}
	} else if !addrFilters.unsatisfiable {
		var folderID *int64
		folderMissing := false
		if folderName != "" && s.DB != nil {
			fInfo, fErr := s.DB.GetFolderByName(folderName)
			if fErr == nil && fInfo != nil {
				folderID = &fInfo.ID
			} else {
				folderMissing = true
			}
		}

		if s.DB != nil && !folderMissing {
			msgs, listErr := s.DB.ListMessagesFiltered(database.MessageFilterOptions{
				FolderID:    folderID,
				Limit:       limit,
				Offset:      offset,
				From:        addrFilters.from,
				To:          addrFilters.to,
				Cc:          addrFilters.cc,
				Recipient:   addrFilters.recipient,
				ExcludeFrom: s.expandAddressTerms(excludeRaw),
				HasTags:     hasTags,
				WithoutTags: withoutTags,
				IsPatch:     isPatchPtr,
			})
			if listErr != nil {
				return nil, fmt.Errorf("failed to list recent emails: %w", listErr)
			}
			for _, m := range msgs {
				results = append(results, map[string]interface{}{
					"id":         m.ID,
					"message_id": m.MessageID,
					"subject":    m.Subject,
					"from_addr":  m.FromAddr,
					"from_name":  m.FromName,
					"to_addr":    m.ToAddr,
					"cc_addr":    m.CcAddr,
					"date":       m.Date,
					"is_patch":   m.IsPatch,
					"is_read":    m.IsRead,
					"tags":       database.ExtractUserTagsFromFlags(m.Flags),
					"thread_id":  ComputeThreadID(resolveMessageRootID(m)),
				})
			}
		}
	}

	folderDisplay := "None"
	if folderStr != nil {
		folderDisplay = fmt.Sprintf("%q", *folderStr)
	}
	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: list_recent_emails(folder=%s, limit=%d, offset=%d) -> %d messages (%.1fms)",
		folderDisplay, limit, offset, len(results), durMs))

	return results, nil
}

func (s *Server) toolSearchEmails(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	query := getString(args, "query")
	limit := getInt(args, "limit", 20)
	if limit < 1 || limit > 500 {
		return nil, newInvalidParamsError("limit must be between 1 and 500 (got %d)", limit)
	}
	folderPtr := getStringPtr(args, "folder")
	folderName := ""
	if folderPtr != nil {
		folderName = strings.TrimSpace(*folderPtr)
	}
	addrFilters, err := s.parseAddressFilterArgs(args)
	if err != nil {
		return nil, err
	}
	hasTags, _, err := parseStrictStringArray(args, "has_tags")
	if err != nil {
		return nil, err
	}
	withoutTags, _, err := parseStrictStringArray(args, "without_tags")
	if err != nil {
		return nil, err
	}

	results := make([]map[string]interface{}, 0)
	if s.DB != nil && query != "" && !addrFilters.unsatisfiable {
		searchOpts := database.SearchOptions{
			Limit:       limit,
			From:        addrFilters.from,
			To:          addrFilters.to,
			Cc:          addrFilters.cc,
			Recipient:   addrFilters.recipient,
			HasTags:     hasTags,
			WithoutTags: withoutTags,
		}
		if folderName != "" && constants.IsRepliesToMeFolder(folderName) {
			repliesRes, compErr := s.messageService().ComputeRepliesToMe()
			if compErr != nil {
				return nil, fmt.Errorf("failed to compute %s: %w", constants.FolderRepliesToMe, compErr)
			}
			searchOpts.RestrictMessageIDs = true
			searchOpts.AllowedMessageIDs = repliesRes.IncludedDBIDs
		} else {
			searchOpts.FolderName = folderName
		}

		res, searchErr := s.DB.SearchWithOptions(query, searchOpts)
		if searchErr != nil {
			return nil, fmt.Errorf("failed to search emails: %w", searchErr)
		}
		for _, r := range res {
			results = append(results, map[string]interface{}{
				"id":                r.ID,
				"message_id":        r.MessageID,
				"folder_name":       r.FolderName,
				"subject":           r.Subject,
				"from_name":         r.FromName,
				"from_addr":         r.FromAddr,
				"to_addr":           r.ToAddr,
				"cc_addr":           r.CcAddr,
				"date":              r.Date,
				"is_patch":          r.IsPatch,
				"is_read":           r.IsRead,
				"is_replied":        r.IsReplied,
				"flags":             r.Flags,
				"in_reply_to":       r.InReplyTo,
				"references_header": r.ReferencesHeader,
				"tags":              database.ExtractUserTagsFromFlags(r.Flags),
				"snippet":           r.Snippet,
			})
		}
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: search_emails(query=%q, limit=%d, folder=%q) -> %d matches (%.1fms)",
		query, limit, folderName, len(results), durMs))

	return results, nil
}

func (s *Server) toolGetEmail(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	msgID := getString(args, "message_id", "id")
	includeDiff := getBool(args, "include_diff", true)
	hydrate := getBool(args, "hydrate", false)

	if s.DB == nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: get_email(%q) -> ERROR: Database not initialized (%.1fms)", msgID, durMs))
		return map[string]interface{}{
			"found": false,
			"error": "Database not initialized",
		}, nil
	}

	msg, err := s.resolveMessageNoHydrate(msgID)
	durMs := time.Since(t0).Seconds() * 1000.0
	if err != nil || msg == nil {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: get_email(%q) -> NOT FOUND (%.1fms)", msgID, durMs))
		return map[string]interface{}{
			"found":      false,
			"message_id": msgID,
			"error":      fmt.Sprintf("Message not found: %s", msgID),
		}, nil
	}

	// Default is local-cache-only; opt-in hydrate=true fetches missing bodies via IMAP BODY.PEEK[].
	bodyHydrated := s.tryHydrateFromLocalDisk(msg)
	hydrationErr := ""
	if !bodyHydrated && hydrate {
		var hErr error
		msg, bodyHydrated, hErr = s.hydrateMessageOnDemand(msg)
		if hErr != nil {
			hydrationErr = hErr.Error()
		}
	}

	attachments := make([]*parser.Attachment, 0)
	if msg.FilePath != "" {
		if rawBytes, readErr := os.ReadFile(msg.FilePath); readErr == nil {
			if atts, parseErr := parser.ExtractAttachments(rawBytes); parseErr == nil && len(atts) > 0 {
				attachments = atts
			}
		}
	}

	fullBody := msg.BodyPlain
	bodyOut := fullBody
	if !includeDiff {
		bodyOut = StripUnifiedDiff(fullBody)
	}
	trailers := ExtractEmailTrailers(fullBody)
	diffstat := ExtractDiffstat(fullBody)
	tags := database.ExtractUserTagsFromFlags(msg.Flags)

	durMs = time.Since(t0).Seconds() * 1000.0
	if hydrationErr != "" {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: get_email(%q, include_diff=%v, hydrate=%v) -> PARTIAL (id=%d, hydrated=%v, hydration_error=%q, subject=%q) (%.1fms)",
			msgID, includeDiff, hydrate, msg.ID, bodyHydrated, hydrationErr, msg.Subject, durMs))
	} else {
		s.writeAccessLog("INFO", fmt.Sprintf("MCP access: get_email(%q, include_diff=%v, hydrate=%v) -> SUCCESS (id=%d, hydrated=%v, subject=%q) (%.1fms)",
			msgID, includeDiff, hydrate, msg.ID, bodyHydrated, msg.Subject, durMs))
	}

	resp := map[string]interface{}{
		"found":            true,
		"id":               msg.ID,
		"message_id":       msg.MessageID,
		"folder_id":        msg.FolderID,
		"folder_name":      msg.FolderName,
		"subject":          msg.Subject,
		"from_name":        msg.FromName,
		"from_addr":        msg.FromAddr,
		"to_addr":          msg.ToAddr,
		"cc_addr":          msg.CcAddr,
		"date":             msg.Date,
		"epoch_timestamp":  msg.EpochTimestamp,
		"in_reply_to":      msg.InReplyTo,
		"references":       msg.ReferencesHeader,
		"body_plain":       bodyOut,
		"body_hydrated":    bodyHydrated,
		"is_patch":         msg.IsPatch,
		"is_read":          msg.IsRead,
		"is_replied":       msg.IsReplied,
		"has_notes":        msg.HasNotes,
		"file_path":        msg.FilePath,
		"review_commit_id": msg.ReviewCommitID,
		"attachments":      attachments,
		"tags":             tags,
		"trailers":         trailers,
		"diffstat":         diffstat,
	}
	if hydrationErr != "" {
		resp["hydration_error"] = hydrationErr
	}
	return resp, nil
}

func (s *Server) toolGetThreadContext(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	msgID := getString(args, "message_id", "id")
	includeDiff := getBool(args, "include_diff", true)
	deduplicate := getBool(args, "deduplicate", true)
	hydrate := getBool(args, "hydrate", false)
	imapFetches := 0

	results := make([]map[string]interface{}, 0)
	if s.DB != nil && msgID != "" {
		orig, err := s.resolveMessageNoHydrate(msgID)
		if err != nil && !errors.Is(err, service.ErrMessageNotFound) {
			return nil, fmt.Errorf("resolve message %q: %w", msgID, err)
		}

		msgs, err := s.loadThreadMessages(orig, msgID)
		if err != nil {
			return nil, fmt.Errorf("load thread context for %q: %w", msgID, err)
		}

		if deduplicate {
			type dedupEntry struct {
				primary      *database.Message
				hydrated     bool
				hydrationErr string
				folders      []string
				folderSet    map[string]struct{}
				folderIDs    []int64
				fIDSet       map[int64]struct{}
				tagMap       map[string]string
			}
			order := make([]string, 0, len(msgs))
			entries := make(map[string]*dedupEntry, len(msgs))

			for _, m := range msgs {
				hydrated := s.tryHydrateFromLocalDisk(m)
				key := messageDedupKey(m)
				entry, exists := entries[key]
				if !exists {
					entry = &dedupEntry{
						primary:   m,
						hydrated:  hydrated,
						folders:   make([]string, 0, 2),
						folderSet: make(map[string]struct{}),
						folderIDs: make([]int64, 0, 2),
						fIDSet:    make(map[int64]struct{}),
						tagMap:    make(map[string]string),
					}
					entries[key] = entry
					order = append(order, key)
				} else if hydrated && (!entry.hydrated || (entry.primary.BodyPlain == "" && m.BodyPlain != "")) {
					// Prefer locally hydrated copy (with non-empty cached body) over unhydrated copy.
					entry.primary = m
					entry.hydrated = true
				} else if !entry.hydrated && !hydrated && !entry.primary.HasRemoteRef() && m.HasRemoteRef() {
					// If neither copy is hydrated locally, prefer a remote-backed copy for opt-in hydration.
					entry.primary = m
				}

				if m.FolderName != "" {
					if _, dup := entry.folderSet[m.FolderName]; !dup {
						entry.folderSet[m.FolderName] = struct{}{}
						entry.folders = append(entry.folders, m.FolderName)
					}
				}
				if m.FolderID > 0 {
					if _, dup := entry.fIDSet[m.FolderID]; !dup {
						entry.fIDSet[m.FolderID] = struct{}{}
						entry.folderIDs = append(entry.folderIDs, m.FolderID)
					}
				}
				for _, t := range database.ExtractUserTagsFromFlags(m.Flags) {
					lower := strings.ToLower(t)
					if _, dup := entry.tagMap[lower]; !dup {
						entry.tagMap[lower] = t
					}
				}
			}

			for _, key := range order {
				entry := entries[key]
				if hydrate && !entry.hydrated && entry.primary.HasRemoteRef() {
					if imapFetches >= maxThreadHydratePerCall {
						entry.hydrationErr = fmt.Sprintf("hydration limit reached (%d per call); call get_email(hydrate=true) for remaining messages", maxThreadHydratePerCall)
					} else {
						imapFetches++
						var hErr error
						entry.primary, entry.hydrated, hErr = s.hydrateMessageOnDemand(entry.primary)
						if hErr != nil {
							entry.hydrationErr = hErr.Error()
						}
					}
				}
				mergedTags := make([]string, 0, len(entry.tagMap))
				for _, t := range entry.tagMap {
					mergedTags = append(mergedTags, t)
				}
				mergedTags = sortTagList(mergedTags)
				results = append(results, formatThreadContextEntry(
					entry.primary, entry.hydrated, includeDiff,
					entry.folders, entry.folderIDs, mergedTags, entry.hydrationErr,
				))
			}
		} else {
			for _, m := range msgs {
				hydrated := s.tryHydrateFromLocalDisk(m)
				hydrationErr := ""
				if hydrate && !hydrated && m.HasRemoteRef() {
					if imapFetches >= maxThreadHydratePerCall {
						hydrationErr = fmt.Sprintf("hydration limit reached (%d per call); call get_email(hydrate=true) for remaining messages", maxThreadHydratePerCall)
					} else {
						imapFetches++
						var hErr error
						m, hydrated, hErr = s.hydrateMessageOnDemand(m)
						if hErr != nil {
							hydrationErr = hErr.Error()
						}
					}
				}
				folders := make([]string, 0, 1)
				if m.FolderName != "" {
					folders = append(folders, m.FolderName)
				}
				folderIDs := make([]int64, 0, 1)
				if m.FolderID > 0 {
					folderIDs = append(folderIDs, m.FolderID)
				}
				results = append(results, formatThreadContextEntry(
					m, hydrated, includeDiff,
					folders, folderIDs, database.ExtractUserTagsFromFlags(m.Flags), hydrationErr,
				))
			}
		}
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: get_thread_context(message_id=%q, include_diff=%v, deduplicate=%v, hydrate=%v) -> %d messages in thread (imap_fetches=%d) (%.1fms)",
		msgID, includeDiff, deduplicate, hydrate, len(results), imapFetches, durMs))

	return results, nil
}

func (s *Server) allowedExportDirs() []string {
	dirs := []string{os.TempDir()}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".cache", "undined"))
	}
	if s.Config != nil {
		if s.Config.General.LogFile != "" {
			dirs = append(dirs, filepath.Dir(config.ExpandPath(s.Config.General.LogFile)))
		}
		if s.Config.General.DataDir != "" {
			dirs = append(dirs, filepath.Join(config.ExpandPath(s.Config.General.DataDir), "exports"))
		}
	}
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		cleaned = append(cleaned, canonicalPath(d))
	}
	return cleaned
}

func resolvePathThroughExistingAncestor(absPath string) (string, error) {
	// Reject if target itself already exists as a symlink.
	if info, err := os.Lstat(absPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("output_path %q must not be a symlink", absPath)
		}
	}

	curr := absPath
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(curr)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(curr)
		if parent == curr {
			return absPath, nil
		}
		tail = append(tail, filepath.Base(curr))
		curr = parent
	}
}

func (s *Server) validateExportOutputPath(outputPath string) (string, error) {
	expanded := config.ExpandPath(strings.TrimSpace(outputPath))
	absPath, err := filepath.Abs(filepath.Clean(expanded))
	if err != nil {
		return "", fmt.Errorf("invalid output_path %q: %w", outputPath, err)
	}
	resolvedTarget, err := resolvePathThroughExistingAncestor(absPath)
	if err != nil {
		return "", err
	}
	for _, base := range s.allowedExportDirs() {
		if resolvedTarget != base && isPathWithin(resolvedTarget, base) {
			return resolvedTarget, nil
		}
	}
	return "", fmt.Errorf("output_path %q is outside allowed temp/cache directories", outputPath)
}

func parsePatchSequence(subject string) (seq int, total int, ok bool) {
	m := patchSeqSubjectRe.FindStringSubmatch(subject)
	if len(m) != 3 {
		return 0, 0, false
	}
	sVal, err1 := strconv.Atoi(m[1])
	tVal, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || tVal <= 0 {
		return 0, 0, false
	}
	return sVal, tVal, true
}

func extractReviewTrailers(body string) []string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	trailers := make([]string, 0)
	seen := make(map[string]struct{})
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Skip quoted lines so we only pick up new trailers authored in the reply.
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		if reviewTrailerLineRe.MatchString(trimmed) {
			if _, dup := seen[trimmed]; !dup {
				seen[trimmed] = struct{}{}
				trailers = append(trailers, trimmed)
			}
		}
	}
	return trailers
}

func injectTrailersIntoRawEmail(raw []byte, trailers []string) []byte {
	if len(trailers) == 0 {
		return raw
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	sepIdx := strings.Index(normalized, "\n\n")
	if sepIdx == -1 {
		return raw
	}
	headers := normalized[:sepIdx+2]
	body := normalized[sepIdx+2:]

	// Determine which trailers are not already present in the patch body, deduplicating inputs.
	seen := make(map[string]struct{}, len(trailers))
	missing := make([]string, 0, len(trailers))
	for _, tr := range trailers {
		if _, dup := seen[tr]; dup {
			continue
		}
		seen[tr] = struct{}{}
		if !strings.Contains(body, tr) {
			missing = append(missing, tr)
		}
	}
	if len(missing) == 0 {
		return raw
	}

	lines := strings.Split(body, "\n")
	insertAt := -1
	for i, line := range lines {
		if line == "---" || strings.HasPrefix(line, "diff --git ") {
			insertAt = i
			break
		}
	}
	if insertAt == -1 {
		return raw
	}

	resultLines := make([]string, 0, len(lines)+len(missing))
	resultLines = append(resultLines, lines[:insertAt]...)
	resultLines = append(resultLines, missing...)
	resultLines = append(resultLines, lines[insertAt:]...)
	return []byte(headers + strings.Join(resultLines, "\n"))
}

func stripLeadingMboxFromLines(normalized []byte) []byte {
	rest := normalized
	for {
		rest = bytes.TrimLeft(rest, "\n")
		if !bytes.HasPrefix(rest, []byte("From ")) {
			break
		}
		nl := bytes.IndexByte(rest, '\n')
		if nl == -1 {
			return nil
		}
		rest = rest[nl+1:]
	}
	return rest
}

func formatMboxEntry(m *database.Message, raw []byte) []byte {
	sender := "MAILER-DAEMON"
	if fields := strings.Fields(m.FromAddr); len(fields) > 0 {
		sender = fields[0]
	}
	ts := time.Now().UTC()
	if m.EpochTimestamp > 0 {
		ts = time.Unix(m.EpochTimestamp, 0).UTC()
	}
	fromLine := fmt.Sprintf("From %s %s\n", sender, ts.Format(time.ANSIC))

	normalized := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	normalized = stripLeadingMboxFromLines(normalized)
	sepIdx := bytes.Index(normalized, []byte("\n\n"))
	var out bytes.Buffer
	out.WriteString(fromLine)
	if sepIdx != -1 {
		out.Write(normalized[:sepIdx+2])
		body := mboxFromEscapeRe.ReplaceAll(normalized[sepIdx+2:], []byte(">$1"))
		out.Write(body)
	} else {
		out.Write(normalized)
	}
	if !bytes.HasSuffix(out.Bytes(), []byte("\n")) {
		out.WriteByte('\n')
	}
	out.WriteByte('\n')
	return out.Bytes()
}

func (s *Server) readRawEmailBytes(m *database.Message) []byte {
	if m.FilePath != "" {
		if raw, err := os.ReadFile(m.FilePath); err == nil && len(raw) > 0 {
			return raw
		}
	}
	var b strings.Builder
	fromHdr := m.FromAddr
	if m.FromName != "" {
		fromHdr = fmt.Sprintf("%s <%s>", m.FromName, m.FromAddr)
	}
	fmt.Fprintf(&b, "From: %s\n", fromHdr)
	if m.ToAddr != "" {
		fmt.Fprintf(&b, "To: %s\n", m.ToAddr)
	}
	if m.CcAddr != "" {
		fmt.Fprintf(&b, "Cc: %s\n", m.CcAddr)
	}
	fmt.Fprintf(&b, "Subject: %s\n", m.Subject)
	if m.Date != "" {
		fmt.Fprintf(&b, "Date: %s\n", m.Date)
	}
	if cleanID := parser.CleanMsgID(m.MessageID); cleanID != "" {
		fmt.Fprintf(&b, "Message-ID: <%s>\n", cleanID)
	}
	b.WriteString("MIME-Version: 1.0\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: 8bit\n\n")
	b.WriteString(m.BodyPlain)
	if !strings.HasSuffix(m.BodyPlain, "\n") {
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func (s *Server) toolExportThreadMbox(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	if s.DB == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	msgID := strings.TrimSpace(getString(args, "message_id", "id"))
	if msgID == "" {
		return nil, fmt.Errorf("message_id is required")
	}
	outputPath := strings.TrimSpace(getString(args, "output_path"))
	patchesOnly := getBool(args, "patches_only", true)

	orig, err := s.resolveMessage(msgID)
	if err != nil || orig == nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: export_thread_mbox(%q) -> NOT FOUND (%.1fms)", msgID, durMs))
		return nil, fmt.Errorf("message not found: %s", msgID)
	}

	threadMsgs, err := s.loadThreadMessages(orig, msgID)
	if err != nil {
		return nil, fmt.Errorf("load thread for %q: %w", msgID, err)
	}

	// Deduplicate by cleaned Message-ID (preferring copies with FilePath on disk).
	dedupMap := make(map[string]*database.Message, len(threadMsgs))
	orderedKeys := make([]string, 0, len(threadMsgs))
	for _, m := range threadMsgs {
		s.hydrateMessageBody(m)
		key := messageDedupKey(m)
		if existing, exists := dedupMap[key]; exists {
			if existing.FilePath == "" && m.FilePath != "" {
				dedupMap[key] = m
			}
			continue
		}
		dedupMap[key] = m
		orderedKeys = append(orderedKeys, key)
	}
	orderedUnique := make([]*database.Message, 0, len(orderedKeys))
	for _, key := range orderedKeys {
		orderedUnique = append(orderedUnique, dedupMap[key])
	}

	// Determine root_message_id and base_commit across the thread.
	rootMsg := orderedUnique[0]
	for _, m := range orderedUnique {
		parent := parser.CleanMsgID(m.InReplyTo)
		if parent == "" || dedupMap[parent] == nil {
			rootMsg = m
			break
		}
	}
	rootClean := parser.CleanMsgID(rootMsg.MessageID)
	rootMsgID := ""
	if rootClean != "" {
		rootMsgID = "<" + rootClean + ">"
	}

	baseCommit := ""
	for _, m := range orderedUnique {
		if bc := patch.ExtractBaseCommit(m.BodyPlain); bc != "" {
			baseCommit = bc
			break
		}
	}

	// Identify cover letter ID (if any) and collect review trailers from replies.
	coverLetterID := ""
	trailersByTarget := make(map[string][]string)
	for _, m := range orderedUnique {
		seq, _, hasSeq := parsePatchSequence(m.Subject)
		if hasSeq && seq == 0 && !isReplySubject(m.Subject) {
			coverLetterID = parser.CleanMsgID(m.MessageID)
		}
		if isReplySubject(m.Subject) || !m.IsPatch {
			trailers := extractReviewTrailers(m.BodyPlain)
			if len(trailers) > 0 {
				parentID := parser.CleanMsgID(m.InReplyTo)
				if parentID != "" {
					trailersByTarget[parentID] = append(trailersByTarget[parentID], trailers...)
				}
			}
		}
	}

	type exportCandidate struct {
		msg    *database.Message
		seq    int
		hasSeq bool
	}
	selected := make([]exportCandidate, 0, len(orderedUnique))
	if patchesOnly {
		for _, m := range orderedUnique {
			if isReplySubject(m.Subject) {
				continue
			}
			seq, _, hasSeq := parsePatchSequence(m.Subject)
			if hasSeq && seq == 0 {
				continue // Skip 0/N cover letter
			}
			isPatchMsg := m.IsPatch
			if !isPatchMsg {
				parsed := patch.Parse(m.BodyPlain)
				isPatchMsg = parsed.IsPatch && !parsed.BodyContinuesAfter
			}
			if !isPatchMsg {
				continue
			}
			selected = append(selected, exportCandidate{msg: m, seq: seq, hasSeq: hasSeq})
		}
		sort.SliceStable(selected, func(i, j int) bool {
			if selected[i].hasSeq && selected[j].hasSeq && selected[i].seq != selected[j].seq {
				return selected[i].seq < selected[j].seq
			}
			if selected[i].hasSeq != selected[j].hasSeq {
				return selected[i].hasSeq
			}
			if selected[i].msg.EpochTimestamp != selected[j].msg.EpochTimestamp {
				return selected[i].msg.EpochTimestamp < selected[j].msg.EpochTimestamp
			}
			return selected[i].msg.ID < selected[j].msg.ID
		})
	} else {
		for _, m := range orderedUnique {
			seq, _, hasSeq := parsePatchSequence(m.Subject)
			selected = append(selected, exportCandidate{msg: m, seq: seq, hasSeq: hasSeq})
		}
	}

	var mboxBuf bytes.Buffer
	for _, cand := range selected {
		raw := s.readRawEmailBytes(cand.msg)
		if patchesOnly {
			var combinedTrailers []string
			cleanID := parser.CleanMsgID(cand.msg.MessageID)
			if coverLetterID != "" {
				combinedTrailers = append(combinedTrailers, trailersByTarget[coverLetterID]...)
			}
			if cleanID != "" {
				combinedTrailers = append(combinedTrailers, trailersByTarget[cleanID]...)
			}
			raw = injectTrailersIntoRawEmail(raw, combinedTrailers)
		}
		mboxBuf.Write(formatMboxEntry(cand.msg, raw))
	}

	var destPath string
	if outputPath != "" {
		validated, valErr := s.validateExportOutputPath(outputPath)
		if valErr != nil {
			durMs := time.Since(t0).Seconds() * 1000.0
			s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: export_thread_mbox(%q) -> REJECTED (%v) (%.1fms)", msgID, valErr, durMs))
			return nil, valErr
		}
		if mkErr := os.MkdirAll(filepath.Dir(validated), 0700); mkErr != nil {
			return nil, fmt.Errorf("create output directory: %w", mkErr)
		}
		if writeErr := os.WriteFile(validated, mboxBuf.Bytes(), 0600); writeErr != nil {
			return nil, fmt.Errorf("write mbox file: %w", writeErr)
		}
		destPath = validated
	} else {
		tmpFile, tmpErr := os.CreateTemp("", "undined-export-*.mbx")
		if tmpErr != nil {
			return nil, fmt.Errorf("create temporary mbox file: %w", tmpErr)
		}
		destPath = tmpFile.Name()
		if _, writeErr := tmpFile.Write(mboxBuf.Bytes()); writeErr != nil {
			// Best-effort cleanup of partially written temp file.
			_ = tmpFile.Close()
			_ = os.Remove(destPath)
			return nil, fmt.Errorf("write temporary mbox file: %w", writeErr)
		}
		if closeErr := tmpFile.Close(); closeErr != nil {
			// Best-effort cleanup of temp file that failed to close cleanly.
			_ = os.Remove(destPath)
			return nil, fmt.Errorf("close temporary mbox file: %w", closeErr)
		}
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: export_thread_mbox(%q, patches_only=%v) -> SUCCESS (path=%q, patches=%d) (%.1fms)",
		msgID, patchesOnly, destPath, len(selected), durMs))

	return map[string]interface{}{
		"mbox_path":       destPath,
		"patch_count":     len(selected),
		"base_commit":     baseCommit,
		"root_message_id": rootMsgID,
	}, nil
}
