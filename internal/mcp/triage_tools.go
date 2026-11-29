package mcp

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
)

// InvalidParamsError indicates invalid MCP tool arguments mapping to JSON-RPC -32602.
type InvalidParamsError = service.InvalidParamsError

func newInvalidParamsError(format string, args ...any) error {
	return service.NewInvalidParamsError(format, args...)
}

// ValidateTagKeyword validates a tag string against RFC 3501 flag-keyword constraints.
func ValidateTagKeyword(tag string) error {
	return service.ValidateTagKeyword(tag)
}

func parseStrictStringArray(args map[string]interface{}, key string) ([]string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case []interface{}:
		out := make([]string, 0, len(v))
		for i, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, true, newInvalidParamsError("%s[%d] must be a string", key, i)
			}
			out = append(out, str)
		}
		return out, true, nil
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out, true, nil
	default:
		return nil, true, newInvalidParamsError("%s must be an array of strings", key)
	}
}

func formatStringListForLog(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

func sortTagList(tags []string) []string {
	return service.SortTagList(tags)
}

func (s *Server) resolveMessageNoHydrate(idOrMsgID string) (*database.Message, error) {
	return s.messageService().ResolveMessageNoHydrate(idOrMsgID)
}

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

func (s *Server) toolListTags(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	folderPtr := getStringPtr(args, "folder")
	folderName := ""
	if folderPtr != nil {
		folderName = strings.TrimSpace(*folderPtr)
	}

	tagCounts := make(map[string]int)
	if s.DB != nil {
		counts, err := s.DB.GetTagCounts(folderName)
		if err != nil {
			return nil, fmt.Errorf("failed to query tag counts: %w", err)
		}
		tagCounts = counts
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
