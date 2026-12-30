package mcp

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/lkml/quote"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/parser"
)

var allowlistedExtraHeaderRe = regexp.MustCompile(`^[Xx]-[A-Za-z0-9-]+$`)

func readRegularAttachmentFile(filePath, expandedPath string, remaining int64) ([]byte, error) {
	linfo, err := os.Lstat(expandedPath)
	if err != nil {
		return nil, fmt.Errorf("cannot stat %q: %w", filePath, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%q is a symlink and cannot be attached via MCP", filePath)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", filePath)
	}

	f, err := os.OpenFile(expandedPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%q is a symlink and cannot be attached via MCP", filePath)
		}
		return nil, fmt.Errorf("cannot open %q: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cannot stat %q: %w", filePath, err)
	}
	if !os.SameFile(linfo, finfo) {
		return nil, fmt.Errorf("%q changed during open", filePath)
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", filePath)
	}
	if finfo.Size() > remaining {
		return nil, fmt.Errorf("total attachment size exceeds maximum limit of %d bytes", smtp.MaxAttachmentTotalBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, remaining+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read %q: %w", filePath, err)
	}
	if int64(len(data)) > remaining {
		return nil, fmt.Errorf("total attachment size exceeds maximum limit of %d bytes", smtp.MaxAttachmentTotalBytes)
	}
	return data, nil
}

// isBlockedMCPAttachmentPath rejects sensitive UndineD, user credential, and
// system secret paths to limit damage from prompt-injected MCP tool calls.
func isBlockedMCPAttachmentPath(expandedPath string, cfg *config.Config, configPath string) (bool, string) {
	resolved := canonicalPath(expandedPath)
	absClean, err := filepath.Abs(expandedPath)
	if err != nil {
		absClean = filepath.Clean(expandedPath)
	}
	candidates := []string{resolved}
	if absClean != resolved {
		candidates = append(candidates, absClean)
	}

	var blockedDirs []string
	var blockedFiles []string

	if cfg != nil && strings.TrimSpace(cfg.General.DataDir) != "" {
		blockedDirs = append(blockedDirs, canonicalPath(config.ExpandPath(cfg.General.DataDir)))
	} else if cfg != nil && strings.TrimSpace(cfg.General.DBPath) != "" {
		blockedDirs = append(blockedDirs, canonicalPath(filepath.Dir(config.ExpandPath(cfg.General.DBPath))))
	}
	if cfg != nil && strings.TrimSpace(cfg.General.DBPath) != "" {
		expandedDB := config.ExpandPath(strings.TrimSpace(cfg.General.DBPath))
		blockedFiles = append(blockedFiles, canonicalPath(expandedDB))
		if absDB, err := filepath.Abs(expandedDB); err == nil {
			blockedFiles = append(blockedFiles, absDB)
		}
	}
	blockedDirs = append(blockedDirs, canonicalPath(config.ExpandPath(constants.DefaultDataDir)))

	if strings.TrimSpace(configPath) != "" {
		expandedCfg := config.ExpandPath(strings.TrimSpace(configPath))
		blockedFiles = append(blockedFiles, canonicalPath(expandedCfg))
		if absCfg, err := filepath.Abs(expandedCfg); err == nil {
			blockedFiles = append(blockedFiles, absCfg)
		}
	}
	if cfgPath := config.FindConfigFile(""); cfgPath != "" {
		blockedFiles = append(blockedFiles, canonicalPath(cfgPath))
	}
	if cfg != nil && strings.TrimSpace(cfg.Gmail.CredentialsFile) != "" {
		credPath := config.ExpandPath(strings.TrimSpace(cfg.Gmail.CredentialsFile))
		blockedFiles = append(blockedFiles, canonicalPath(credPath))
		if absCred, err := filepath.Abs(credPath); err == nil {
			blockedFiles = append(blockedFiles, absCred)
		}
	}
	if cfg != nil && strings.TrimSpace(cfg.Gmail.MCPCredentialsFile) != "" {
		credPath := config.ExpandPath(strings.TrimSpace(cfg.Gmail.MCPCredentialsFile))
		blockedFiles = append(blockedFiles, canonicalPath(credPath))
		if absCred, err := filepath.Abs(credPath); err == nil {
			blockedFiles = append(blockedFiles, absCred)
		}
	}
	if cfg != nil && strings.TrimSpace(cfg.Gmail.MCPTokenFile) != "" {
		tokPath := config.ExpandPath(strings.TrimSpace(cfg.Gmail.MCPTokenFile))
		blockedFiles = append(blockedFiles, canonicalPath(tokPath))
		if absTok, err := filepath.Abs(tokPath); err == nil {
			blockedFiles = append(blockedFiles, absTok)
		}
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, relDir := range []string{
			".ssh",
			".gnupg",
			".aws",
			".kube",
			filepath.Join(".config", "undined"),
			filepath.Join(".config", "undine"),
			filepath.Join(".local", "share", "undined"),
		} {
			blockedDirs = append(blockedDirs, canonicalPath(filepath.Join(home, relDir)))
		}
		for _, relFile := range []string{
			".netrc",
			".git-credentials",
			".pgpass",
			".npmrc",
			".pypirc",
			filepath.Join(".docker", "config.json"),
		} {
			blockedFiles = append(blockedFiles, canonicalPath(filepath.Join(home, relFile)))
		}
	}

	for _, sysFile := range []string{"/etc/shadow", "/etc/gshadow", "/proc/self/environ"} {
		blockedFiles = append(blockedFiles, sysFile, canonicalPath(sysFile))
	}

	for _, cand := range candidates {
		base := filepath.Base(cand)
		lowerBase := strings.ToLower(base)
		if strings.EqualFold(base, constants.AuthTokenFileName) || strings.HasPrefix(lowerBase, ".auth_token.") {
			return true, "UndineD authentication token file"
		}
		if strings.EqualFold(base, constants.GmailOAuthTokenFileName) ||
			strings.HasPrefix(lowerBase, ".gmail_oauth_token.") ||
			strings.EqualFold(base, constants.GmailMCPOAuthTokenFileName) ||
			strings.HasPrefix(lowerBase, ".gmail_mcp_oauth_token.") {
			return true, "UndineD Gmail OAuth token file"
		}
		for _, bf := range blockedFiles {
			if bf != "" && cand == bf {
				return true, "protected credential or configuration file"
			}
		}
		for _, bd := range blockedDirs {
			if isPathWithin(cand, bd) {
				return true, "protected credential or UndineD data directory"
			}
		}
	}
	return false, ""
}

func parseMCPAttachments(raw []interface{}, cfg *config.Config, configPath string) ([]smtp.Attachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	attachments := make([]smtp.Attachment, 0, len(raw))
	var totalBytes int64

	for idx, item := range raw {
		var filePath, fileName, contentType, contentB64, contentText string
		var hasInlineContent bool

		switch v := item.(type) {
		case string:
			filePath = strings.TrimSpace(v)
		case map[string]interface{}:
			filePath = strings.TrimSpace(getString(v, "path", "file_path"))
			fileName = strings.TrimSpace(getString(v, "filename", "name"))
			contentType = strings.TrimSpace(getString(v, "content_type", "mime_type"))
			contentB64 = strings.TrimSpace(getString(v, "content_base64", "base64", "data_base64"))
			if _, ok := v["content"]; ok {
				contentText = getString(v, "content")
				hasInlineContent = true
			} else if _, ok := v["text"]; ok {
				contentText = getString(v, "text")
				hasInlineContent = true
			}
		default:
			return nil, fmt.Errorf("attachment %d must be a file path string or attachment object", idx+1)
		}

		var data []byte
		if filePath != "" {
			expandedPath := config.ExpandPath(filePath)
			if blocked, reason := isBlockedMCPAttachmentPath(expandedPath, cfg, configPath); blocked {
				return nil, fmt.Errorf("attachment %d: access to %s is not permitted via MCP", idx+1, reason)
			}
			remaining := smtp.MaxAttachmentTotalBytes - totalBytes
			fileData, err := readRegularAttachmentFile(filePath, expandedPath, remaining)
			if err != nil {
				if strings.Contains(err.Error(), "total attachment size exceeds") {
					return nil, err
				}
				return nil, fmt.Errorf("attachment %d: %w", idx+1, err)
			}
			data = fileData
			if fileName == "" {
				fileName = filepath.Base(expandedPath)
			}
		} else if contentB64 != "" {
			if strings.HasPrefix(contentB64, "data:") {
				if comma := strings.Index(contentB64, ","); comma != -1 {
					contentB64 = contentB64[comma+1:]
				}
			}
			decoded, err := base64.StdEncoding.DecodeString(contentB64)
			if err != nil {
				return nil, fmt.Errorf("attachment %d: invalid content_base64: %w", idx+1, err)
			}
			data = decoded
		} else if hasInlineContent {
			data = []byte(contentText)
		} else {
			return nil, fmt.Errorf("attachment %d: must provide path, content_base64, or content", idx+1)
		}

		totalBytes += int64(len(data))
		if totalBytes > smtp.MaxAttachmentTotalBytes {
			return nil, fmt.Errorf("total attachment size exceeds maximum limit of %d bytes", smtp.MaxAttachmentTotalBytes)
		}

		if contentType == "" {
			contentType = smtp.DetectAttachmentContentType(fileName, data)
		}
		fileName = parser.SanitizeAttachmentFileName(fileName, idx, contentType)

		attachments = append(attachments, smtp.Attachment{
			FileName:    fileName,
			ContentType: contentType,
			Data:        data,
		})
	}

	return attachments, nil
}

func parseAllowlistedExtraHeaders(args map[string]interface{}) ([]smtp.HeaderField, error) {
	raw, ok := args["extra_headers"]
	if !ok || raw == nil {
		return nil, nil
	}
	hdrMap, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("extra_headers must be an object mapping header names to strings")
	}

	keys := make([]string, 0, len(hdrMap))
	for k := range hdrMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	headers := make([]smtp.HeaderField, 0, len(keys))
	for _, k := range keys {
		name := strings.TrimSpace(k)
		if !allowlistedExtraHeaderRe.MatchString(name) {
			return nil, fmt.Errorf("disallowed extra header %q: only X-* headers are permitted", k)
		}
		lower := strings.ToLower(name)
		if lower == "x-mailer" || strings.HasPrefix(lower, "x-undine-series-") {
			return nil, fmt.Errorf("reserved header %q cannot be set via extra_headers", k)
		}
		valStr, ok := hdrMap[k].(string)
		if !ok {
			return nil, fmt.Errorf("extra header %q value must be a string", k)
		}
		if strings.ContainsAny(valStr, "\r\n") {
			return nil, fmt.Errorf("extra header %q value must not contain CR or LF", k)
		}
		headers = append(headers, smtp.HeaderField{Name: name, Value: strings.TrimSpace(valStr)})
	}
	return headers, nil
}

func (s *Server) toolWriteDraftMessage(toolName string, args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	targetMsgID := getString(args, "in_reply_to", "target_message_id", "reply_to", "reply_to_message_id", "message_id")
	bodyText := getString(args, "body", "body_text", "general_feedback", "text", "content")
	toAddr := getString(args, "to", "to_addr")
	ccAddr := getString(args, "cc", "cc_addr")
	subject := getString(args, "subject")
	references := getString(args, "references")
	customFrom := getString(args, "custom_from", "from")
	rawNotes := getSlice(args, "inline_notes")
	rawAttachments := getSlice(args, "attachments")
	appendSig := getBool(args, "append_signature", false)

	if s.DB == nil || s.Maildir == nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: %s() -> REJECTED (Storage not initialized) (%.1fms)", toolName, durMs))
		return map[string]interface{}{"success": false, "error": "Storage not initialized"}, nil
	}

	attachments, err := parseMCPAttachments(rawAttachments, s.Config, s.ConfigPath)
	if err != nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: %s() -> REJECTED (%v) (%.1fms)", toolName, err, durMs))
		return map[string]interface{}{"success": false, "error": err.Error()}, nil
	}

	var notes []quote.InlineNote
	for _, n := range rawNotes {
		if m, ok := n.(map[string]interface{}); ok {
			file := getString(m, "file", "path")
			if strings.EqualFold(file, "DESCRIPTION") {
				file = "DESCRIPTION"
			}
			lineNo := getInt(m, "line_no", 0)
			if lineNo == 0 {
				lineNo = getInt(m, "lineNo", 0)
			}
			notes = append(notes, quote.InlineNote{
				File:   file,
				LineNo: lineNo,
				Side:   getString(m, "side"),
				Text:   getString(m, "comment", "text"),
			})
		}
	}

	res, err := s.draftService().WriteReplyDraft(service.WriteReplyDraftRequest{
		TargetMessageID: targetMsgID,
		Body:            bodyText,
		To:              toAddr,
		Cc:              ccAddr,
		Subject:         subject,
		References:      references,
		CustomFrom:      customFrom,
		InlineNotes:     notes,
		Attachments:     attachments,
		AppendSignature: appendSig,
	})
	if err != nil {
		var badReq *service.ComposerBadRequestError
		if errors.As(err, &badReq) {
			durMs := time.Since(t0).Seconds() * 1000.0
			if badReq.Reason == "Message not found" {
				s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: %s(target_message_id=%q) -> REJECTED (Message not found) (%.1fms)", toolName, targetMsgID, durMs))
			} else {
				s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: %s() -> REJECTED (%s) (%.1fms)", toolName, badReq.Reason, durMs))
			}
			return map[string]interface{}{"success": false, "error": badReq.Message}, nil
		}
		return map[string]interface{}{"success": false, "error": err.Error()}, nil
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: %s(subject=%q, to=%q, attachments=%d) -> SUCCESS (draft_id=%d, msg_id=%q) (%.1fms)",
		toolName, res.Subject, res.To, len(attachments), res.DraftID, res.MessageID, durMs))

	return map[string]interface{}{
		"success":          true,
		"draft_id":         res.DraftID,
		"message_id":       res.MessageID,
		"subject":          res.Subject,
		"to":               res.To,
		"cc":               res.Cc,
		"file_path":        res.FilePath,
		"attachment_count": len(res.Attachments),
		"attachments":      res.Attachments,
	}, nil
}

func (s *Server) toolCreateReviewDraft(args map[string]interface{}) (interface{}, error) {
	return s.toolWriteDraftMessage("create_review_draft", args)
}

func (s *Server) toolCreateMailDraft(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	if s.DB == nil || s.Maildir == nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: create_mail_draft() -> REJECTED (Storage not initialized) (%.1fms)", durMs))
		return nil, fmt.Errorf("storage not initialized")
	}

	toAddrs := getStringSlice(args, "to")
	ccAddrs := getStringSlice(args, "cc")
	subject := strings.TrimSpace(getString(args, "subject"))
	body := getString(args, "body")
	inReplyTo := strings.TrimSpace(getString(args, "in_reply_to"))
	refs := getStringSlice(args, "references")
	tags := getStringSlice(args, "tags")

	extraHeaders, err := parseAllowlistedExtraHeaders(args)
	if err != nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: create_mail_draft() -> REJECTED (%v) (%.1fms)", err, durMs))
		return nil, err
	}

	res, err := s.draftService().CreateMailDraft(service.CreateMailDraftRequest{
		To:           toAddrs,
		Cc:           ccAddrs,
		Subject:      subject,
		Body:         body,
		InReplyTo:    inReplyTo,
		References:   refs,
		Tags:         tags,
		ExtraHeaders: extraHeaders,
	})
	if err != nil {
		var badReq *service.ComposerBadRequestError
		if errors.As(err, &badReq) {
			return nil, errors.New(badReq.Message)
		}
		return nil, err
	}

	draftID := strconv.FormatInt(res.DraftID, 10)
	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: create_mail_draft(subject=%q, to=%d, cc=%d, tags=%d) -> SUCCESS (draft_id=%s, message_id=%q) (%.1fms)",
		subject, len(toAddrs), len(ccAddrs), len(tags), draftID, res.MessageID, durMs))

	return map[string]interface{}{
		"draft_id":     draftID,
		"message_id":   res.MessageID,
		"maildir_path": res.MaildirPath,
		"web_url":      s.buildWebURL("/#drafts/" + draftID),
	}, nil
}
