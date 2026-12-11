// Package series manages patch series draft queues, validation, and human-initiated
// sequential SMTP transmission with pacing, pause/cancel, and duplicate-free resume.
package series

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
	"undined-go/internal/storage/parser"
)

var (
	// ErrNotFound is returned when a requested series_id does not exist.
	ErrNotFound = errors.New("patch series not found")
	// ErrItemNotFound is returned when a requested seq_index does not exist in a series.
	ErrItemNotFound = errors.New("patch series item not found")
	// ErrAlreadySending is returned when a send or mutation is already active for the given series_id.
	ErrAlreadySending = errors.New("patch series is currently busy or sending")
	// ErrAlreadySent is returned when trying to edit or re-send an already sent item/series.
	ErrAlreadySent = errors.New("patch series or item has already been sent")
	// ErrInvalidInput is returned when a caller supplies invalid parameters.
	ErrInvalidInput = errors.New("invalid patch series input")

	hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
)

// ValidationWarning represents a pre-send or edit-time sanity check finding.
// When Blocking is true, the issue must be resolved before the series can be sent.
type ValidationWarning struct {
	SeqIndex int    `json:"seq_index"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Blocking bool   `json:"blocking"`
}

// ItemDetail combines database metadata with the live draft body from Maildir.
type ItemDetail struct {
	*database.PatchSeriesItem
	Body     string `json:"body"`
	FilePath string `json:"file_path,omitempty"`
}

// Detail represents the full response payload for GET /api/series/{id}.
type Detail struct {
	*database.PatchSeriesDraft
	Items        []*ItemDetail       `json:"items"`
	Warnings     []ValidationWarning `json:"warnings"`
	SentCount    int                 `json:"sent_count"`
	TotalCount   int                 `json:"total_count"`
	AllToAddrs   []string            `json:"all_to_addrs"`
	AllCcAddrs   []string            `json:"all_cc_addrs"`
	FromEmail    string              `json:"from_email"`
	SMTPHost     string              `json:"smtp_host"`
	IsSendingNow bool                `json:"is_sending_now"`
}

// Manager coordinates patch series draft mutations and sequential mail sending.
type Manager struct {
	Config  *config.Config
	DB      *database.Database
	Maildir *maildir.MaildirStore
	SMTP    service.MailSender
	Events  *events.Hub

	mu            sync.Mutex
	activeCancels map[string]context.CancelFunc
	mutating      map[string]bool
	stagingKeys   map[string]bool
	wg            sync.WaitGroup

	// delayOverride is an optional hook for unit tests to accelerate pacing waits.
	delayOverride *time.Duration
}

// NewManager creates a new patch series Manager.
func NewManager(cfg *config.Config, db *database.Database, store *maildir.MaildirStore, smtpClient service.MailSender, hub *events.Hub) *Manager {
	return &Manager{
		Config:        cfg,
		DB:            db,
		Maildir:       store,
		SMTP:          service.NormalizeMailSender(smtpClient),
		Events:        hub,
		activeCancels: make(map[string]context.CancelFunc),
		mutating:      make(map[string]bool),
		stagingKeys:   make(map[string]bool),
	}
}

func (m *Manager) mailSender() service.MailSender {
	if m == nil {
		return nil
	}
	return service.NormalizeMailSender(m.SMTP)
}

func (m *Manager) acquireMutation(seriesID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mutating == nil {
		m.mutating = make(map[string]bool)
	}
	if _, sending := m.activeCancels[seriesID]; sending || m.mutating[seriesID] {
		return ErrAlreadySending
	}
	m.mutating[seriesID] = true
	return nil
}

func (m *Manager) releaseMutation(seriesID string) {
	m.mu.Lock()
	delete(m.mutating, seriesID)
	m.mu.Unlock()
}

func (m *Manager) acquireStagingKey(seriesKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stagingKeys == nil {
		m.stagingKeys = make(map[string]bool)
	}
	if m.stagingKeys[seriesKey] {
		return ErrAlreadySending
	}
	m.stagingKeys[seriesKey] = true
	return nil
}

func (m *Manager) releaseStagingKey(seriesKey string) {
	m.mu.Lock()
	delete(m.stagingKeys, seriesKey)
	m.mu.Unlock()
}

// Shutdown cancels all active background series sends and waits for them to stop cleanly.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.activeCancels))
	for _, cancel := range m.activeCancels {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	m.wg.Wait()
}

// SetEvents updates the SSE Event Hub used for series progress broadcasts.
func (m *Manager) SetEvents(hub *events.Hub) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Events = hub
}

func (m *Manager) publishEvent(eventType string, payload map[string]any) {
	m.mu.Lock()
	hub := m.Events
	m.mu.Unlock()
	if hub != nil {
		hub.Publish(eventType, payload)
	}
}

// IsSending reports whether a send goroutine is currently active for seriesID.
func (m *Manager) IsSending(seriesID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.activeCancels[seriesID]
	return ok
}

// Wait blocks until all active background send goroutines have exited (useful in tests).
func (m *Manager) Wait() {
	m.wg.Wait()
}

func transformRawEmailHeaders(raw string, transform func(headerLines []string) []string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	sepIdx := strings.Index(normalized, "\n\n")
	if sepIdx == -1 {
		return raw
	}
	headerPart := normalized[:sepIdx]
	bodyPart := normalized[sepIdx+2:]
	kept := transform(strings.Split(headerPart, "\n"))
	return strings.Join(kept, "\r\n") + "\r\n\r\n" + bodyPart
}

func filterHeaderFields(headerLines []string, handle func(lowerLine, origLine string) (replacement []string, drop bool)) []string {
	kept := make([]string, 0, len(headerLines))
	skippingContinuation := false
	for _, line := range headerLines {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if skippingContinuation {
				continue
			}
			kept = append(kept, line)
			continue
		}
		out, drop := handle(strings.ToLower(line), line)
		if drop {
			skippingContinuation = true
			continue
		}
		if len(out) > 0 {
			kept = append(kept, out...)
			skippingContinuation = true
			continue
		}
		skippingContinuation = false
		kept = append(kept, line)
	}
	return kept
}

// StripSeriesHeaders removes internal X-Undine-Series-* tracking headers from a raw RFC 5322 email
// while leaving all other headers and the body byte-for-byte intact.
func StripSeriesHeaders(raw string) string {
	return transformRawEmailHeaders(raw, func(headerLines []string) []string {
		return filterHeaderFields(headerLines, func(lowerLine, _ string) ([]string, bool) {
			return nil, strings.HasPrefix(lowerLine, "x-undine-series-")
		})
	})
}

func replaceDateHeader(raw string, ts time.Time) string {
	if ts.IsZero() {
		ts = time.Now()
	}
	dateLine := "Date: " + ts.Format("Mon, 02 Jan 2006 15:04:05 -0700")
	return transformRawEmailHeaders(raw, func(headerLines []string) []string {
		replaced := false
		kept := filterHeaderFields(headerLines, func(lowerLine, _ string) ([]string, bool) {
			if !strings.HasPrefix(lowerLine, "date:") {
				return nil, false
			}
			if replaced {
				return nil, true
			}
			replaced = true
			return []string{dateLine}, false
		})
		if !replaced {
			kept = append(kept, dateLine)
		}
		return kept
	})
}

func unfoldHeaderValues(headerLines []string) map[string]string {
	values := make(map[string]string)
	var curKey, curVal string
	flush := func() {
		if curKey == "" {
			return
		}
		if _, exists := values[curKey]; !exists {
			values[curKey] = strings.TrimSpace(curVal)
		}
	}
	for _, line := range headerLines {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if curKey != "" {
				curVal += " " + strings.TrimSpace(line)
			}
			continue
		}
		flush()
		curKey, curVal = "", ""
		if name, val, ok := strings.Cut(line, ":"); ok {
			curKey = strings.ToLower(strings.TrimSpace(name))
			curVal = strings.TrimSpace(val)
		}
	}
	flush()
	return values
}

func rewriteInReplyToValue(origVal, cleanOrig, canonicalVerified string) string {
	ids := parser.ExtractMsgIDs(origVal)
	if len(ids) == 0 {
		return canonicalVerified
	}
	out := make([]string, 0, len(ids))
	replaced := false
	for _, id := range ids {
		if id == cleanOrig {
			out = append(out, canonicalVerified)
			replaced = true
		} else {
			out = append(out, "<"+id+">")
		}
	}
	if !replaced {
		return canonicalVerified
	}
	return strings.Join(out, " ")
}

func rewriteReferencesValue(origVal, cleanOrig, canonicalVerified string) string {
	ids := parser.ExtractMsgIDs(origVal)
	out := make([]string, 0, len(ids)+1)
	replaced := false
	for _, id := range ids {
		if id == cleanOrig {
			out = append(out, canonicalVerified)
			replaced = true
		} else {
			out = append(out, "<"+id+">")
		}
	}
	if !replaced {
		out = append(out, canonicalVerified)
	}
	return strings.Join(out, " ")
}

// replaceRootThreadHeaders rewrites In-Reply-To and References headers on follow-up
// patches when a transport (such as Gmail) assigns a different Message-ID to item 0.
func replaceRootThreadHeaders(raw, origRootMsgID, verifiedRootMsgID string) string {
	if strings.ContainsAny(origRootMsgID, "\r\n\x00") || strings.ContainsAny(verifiedRootMsgID, "\r\n\x00") {
		return raw
	}
	cleanOrig := parser.CleanMsgID(origRootMsgID)
	cleanVerified := parser.CleanMsgID(verifiedRootMsgID)
	if cleanOrig == "" || cleanVerified == "" || cleanOrig == cleanVerified {
		return raw
	}
	canonicalVerified := "<" + cleanVerified + ">"

	return transformRawEmailHeaders(raw, func(headerLines []string) []string {
		unfolded := unfoldHeaderValues(headerLines)
		newInReply := rewriteInReplyToValue(unfolded["in-reply-to"], cleanOrig, canonicalVerified)
		newRefs := rewriteReferencesValue(unfolded["references"], cleanOrig, canonicalVerified)

		replacedInReply := false
		replacedRefs := false
		kept := filterHeaderFields(headerLines, func(lowerLine, _ string) ([]string, bool) {
			switch {
			case strings.HasPrefix(lowerLine, "in-reply-to:"):
				if replacedInReply {
					return nil, true
				}
				replacedInReply = true
				return []string{"In-Reply-To: " + newInReply}, false
			case strings.HasPrefix(lowerLine, "references:"):
				if replacedRefs {
					return nil, true
				}
				replacedRefs = true
				return []string{"References: " + newRefs}, false
			default:
				return nil, false
			}
		})
		if !replacedInReply {
			kept = append(kept, "In-Reply-To: "+newInReply)
		}
		if !replacedRefs {
			kept = append(kept, "References: "+newRefs)
		}
		return kept
	})
}

func extractRawInReplyTo(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	headerPart := normalized
	if sepIdx := strings.Index(normalized, "\n\n"); sepIdx != -1 {
		headerPart = normalized[:sepIdx]
	}
	unfolded := unfoldHeaderValues(strings.Split(headerPart, "\n"))
	ids := parser.ExtractMsgIDs(unfolded["in-reply-to"])
	if len(ids) > 0 {
		return "<" + ids[0] + ">"
	}
	return ""
}

func rewriteFollowupRootHeaders(rawToSend string, rootItemSent bool, origRootMsgID, verifiedRootMsgID string) string {
	if strings.ContainsAny(verifiedRootMsgID, "\r\n\x00") {
		return rawToSend
	}
	cleanVerified := parser.CleanMsgID(verifiedRootMsgID)
	if cleanVerified == "" {
		return rawToSend
	}
	targetRoot := origRootMsgID
	if parser.CleanMsgID(targetRoot) == cleanVerified && rootItemSent {
		if stale := extractRawInReplyTo(rawToSend); stale != "" && parser.CleanMsgID(stale) != cleanVerified {
			targetRoot = stale
		}
	}
	return replaceRootThreadHeaders(rawToSend, targetRoot, verifiedRootMsgID)
}

type contextVerifiedMessageIDSender interface {
	SendRawMessageVerifiedContext(ctx context.Context, rawEmail string, recipients []string, saveToSent bool) (string, error)
}

type seriesSendOpts struct {
	ctx           context.Context
	raw           string
	recipients    []string
	saveToSent    bool
	isRoot        bool
	origRootMsgID string
}

func sendRootVerified(sender service.MailSender, opts seriesSendOpts) (verifiedID string, handled bool, err error) {
	if s, ok := sender.(contextVerifiedMessageIDSender); ok {
		id, err := s.SendRawMessageVerifiedContext(opts.ctx, opts.raw, opts.recipients, opts.saveToSent)
		return id, true, err
	}
	if s, ok := sender.(service.VerifiedMessageIDSender); ok {
		id, err := s.SendRawMessageVerified(opts.raw, opts.recipients, opts.saveToSent)
		return id, true, err
	}
	return "", false, nil
}

func sendSeriesItemRaw(sender service.MailSender, opts seriesSendOpts) (string, error) {
	if opts.isRoot {
		verifiedID, handled, err := sendRootVerified(sender, opts)
		if handled {
			if err != nil {
				return "", err
			}
			if !strings.ContainsAny(verifiedID, "\r\n\x00") {
				if cleanVerified := parser.CleanMsgID(verifiedID); cleanVerified != "" && cleanVerified != parser.CleanMsgID(opts.origRootMsgID) {
					return "<" + cleanVerified + ">", nil
				}
			}
			return "", nil
		}
	}
	var err error
	if opts.saveToSent {
		_, _, err = sender.SendRawMessage(opts.raw, opts.recipients)
	} else {
		_, _, err = sender.SendRawMessageNoSave(opts.raw, opts.recipients)
	}
	return "", err
}

func isUnifiedFileHeaderPair(lines []string, idx int, strictPaths bool) bool {
	if idx+1 >= len(lines) {
		return false
	}
	oldHdr, newHdr := lines[idx], lines[idx+1]
	if strictPaths {
		return (strings.HasPrefix(oldHdr, "--- a/") || strings.HasPrefix(oldHdr, "--- /dev/null")) &&
			(strings.HasPrefix(newHdr, "+++ b/") || strings.HasPrefix(newHdr, "+++ /dev/null"))
	}
	return strings.HasPrefix(oldHdr, "--- ") && strings.HasPrefix(newHdr, "+++ ")
}

func hasDiffOrHunkHeaderAfter(lines []string, idx int) bool {
	for j := idx + 1; j < len(lines); j++ {
		next := lines[j]
		if strings.HasPrefix(next, "diff --git ") || hunkHeaderRe.MatchString(next) || isUnifiedFileHeaderPair(lines, j, true) {
			return true
		}
	}
	return false
}

// ValidatePatchDiff performs pre-send and edit-time sanity checks on a non-cover-letter patch body.
// Missing Signed-off-by: trailers are reported with Blocking=true; diff hunk and indentation checks are non-blocking.
func ValidatePatchDiff(seqIndex int, body string) []ValidationWarning {
	warnings := make([]ValidationWarning, 0)
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	if !strings.Contains(normalized, "Signed-off-by:") {
		warnings = append(warnings, ValidationWarning{
			SeqIndex: seqIndex,
			Code:     "missing_signed_off_by",
			Message:  fmt.Sprintf("Patch %d is missing a Signed-off-by: trailer.", seqIndex),
			Blocking: true,
		})
	}

	trimmedBody := strings.TrimSuffix(normalized, "\n")
	var lines []string
	if trimmedBody != "" {
		lines = strings.Split(trimmedBody, "\n")
	}

	inDiff := false
	inHunk := false
	expectedOld, expectedNew := 0, 0
	actualOld, actualNew := 0, 0
	hunkBroken := false
	spacesIndentWarned := false
	currentFile := ""

	checkHunk := func() {
		if inHunk && (actualOld != expectedOld || actualNew != expectedNew) {
			hunkBroken = true
		}
		inHunk = false
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "diff --git ") {
			checkHunk()
			inDiff = true
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				currentFile = strings.TrimPrefix(parts[3], "b/")
			}
			continue
		}
		strictFileHdr := inHunk && (actualOld != expectedOld || actualNew != expectedNew)
		if isUnifiedFileHeaderPair(lines, i, strictFileHdr) {
			checkHunk()
			inDiff = true
			newFile := strings.TrimSpace(strings.TrimPrefix(lines[i+1], "+++ "))
			if parts := strings.Fields(newFile); len(parts) > 0 {
				currentFile = strings.TrimPrefix(parts[0], "b/")
			}
			i++
			continue
		}
		if !inDiff {
			continue
		}
		if matches := hunkHeaderRe.FindStringSubmatch(line); matches != nil {
			checkHunk()
			expectedOld = 1
			if matches[2] != "" {
				// Regex capture (\d+) guarantees digits; error is unreachable for valid hunk lengths.
				expectedOld, _ = strconv.Atoi(matches[2])
			}
			expectedNew = 1
			if matches[4] != "" {
				// Regex capture (\d+) guarantees digits; error is unreachable for valid hunk lengths.
				expectedNew, _ = strconv.Atoi(matches[4])
			}
			actualOld, actualNew = 0, 0
			inHunk = true
			continue
		}
		// Ignore trailing email signature blocks ("-- ..." or "--" followed by lines) at the end
		// of the body once outside an active @@ hunk or after its declared line counts are satisfied.
		hunkSatisfied := !inHunk || (actualOld == expectedOld && actualNew == expectedNew)
		if hunkSatisfied && (strings.HasPrefix(line, "-- ") || (line == "--" && i+1 < len(lines))) && !hasDiffOrHunkHeaderAfter(lines, i) {
			checkHunk()
			break
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, `\ No newline at end of file`) {
			continue
		}
		if line == "" && actualOld == expectedOld && actualNew == expectedNew {
			checkHunk()
			continue
		}
		if strings.HasPrefix(line, "+") {
			actualNew++
			if !spacesIndentWarned && (strings.HasSuffix(currentFile, ".c") || strings.HasSuffix(currentFile, ".h") || strings.HasSuffix(currentFile, "Makefile")) {
				if strings.HasPrefix(line, "+        ") {
					spacesIndentWarned = true
				}
			}
		} else if strings.HasPrefix(line, "-") {
			actualOld++
		} else if strings.HasPrefix(line, " ") || line == "" {
			actualOld++
			actualNew++
		} else {
			checkHunk()
		}
	}
	checkHunk()

	if hunkBroken {
		warnings = append(warnings, ValidationWarning{
			SeqIndex: seqIndex,
			Code:     "diff_hunk_mismatch",
			Message:  fmt.Sprintf("Patch %d has unified diff hunk line counts that do not match its @@ header.", seqIndex),
		})
	}
	if spacesIndentWarned {
		warnings = append(warnings, ValidationWarning{
			SeqIndex: seqIndex,
			Code:     "spaces_instead_of_tabs",
			Message:  fmt.Sprintf("Patch %d contains added lines indented with 8 spaces instead of tabs.", seqIndex),
		})
	}
	return warnings
}

func mergeUniqueAddrs(lists ...[]string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, list := range lists {
		for _, raw := range list {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func extractEnvelopeRecipients(toAddrs, ccAddrs []string) []string {
	merged := mergeUniqueAddrs(toAddrs, ccAddrs)
	seen := make(map[string]struct{}, len(merged))
	rcpts := make([]string, 0, len(merged))
	for _, raw := range merged {
		for _, part := range parser.SplitAddressList(raw) {
			ids := parser.ExtractMsgIDs(part)
			addr := ""
			if len(ids) > 0 {
				addr = ids[0]
			} else {
				addr = strings.TrimSpace(part)
			}
			if addr == "" {
				continue
			}
			key := strings.ToLower(addr)
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				rcpts = append(rcpts, addr)
			}
		}
	}
	return rcpts
}

func extractBodyFromRawEmail(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if idx := strings.Index(normalized, "\n\n"); idx != -1 {
		return normalized[idx+2:]
	}
	return normalized
}

func readMessageBody(msg *database.Message) string {
	if msg.FilePath != "" {
		if rawBytes, err := os.ReadFile(msg.FilePath); err == nil {
			return extractBodyFromRawEmail(string(rawBytes))
		}
	}
	return msg.BodyPlain
}

func (m *Manager) loadDraftMessage(item *database.PatchSeriesItem) (*database.Message, string) {
	if item == nil || m.DB == nil {
		return nil, ""
	}
	idVal, err := strconv.ParseInt(item.DraftMsgID, 10, 64)
	if err != nil {
		return nil, ""
	}
	msg, err := m.DB.GetMessageByID(idVal)
	if err != nil || msg == nil {
		return nil, ""
	}
	return msg, readMessageBody(msg)
}

func (m *Manager) loadItemMessageForDisplay(item *database.PatchSeriesItem) (*database.Message, string) {
	msg, body := m.loadDraftMessage(item)
	if msg != nil || item == nil || m.DB == nil {
		return msg, body
	}
	if item.Status != database.SeriesItemStatusSent || item.RFCMessageID == "" {
		return nil, ""
	}
	sentMsg, err := m.DB.GetMessageByMsgID(item.RFCMessageID)
	if err != nil || sentMsg == nil {
		return nil, ""
	}
	return sentMsg, readMessageBody(sentMsg)
}

// LoadDetail loads full series metadata, item bodies, recipients, and validation warnings.
func (m *Manager) LoadDetail(seriesID string) (*Detail, error) {
	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return nil, ErrNotFound
	}

	details := make([]*ItemDetail, 0, len(series.Items))
	warnings := make([]ValidationWarning, 0)
	allTo := mergeUniqueAddrs(series.ToAddrs)
	allCc := mergeUniqueAddrs(series.CcAddrs)
	sentCount := 0

	for _, item := range series.Items {
		if item.Status == database.SeriesItemStatusSent {
			sentCount++
		}
		allTo = mergeUniqueAddrs(allTo, item.ExtraTo)
		allCc = mergeUniqueAddrs(allCc, item.ExtraCc)

		msg, body := m.loadItemMessageForDisplay(item)
		fp := ""
		if msg != nil {
			fp = msg.FilePath
		}
		details = append(details, &ItemDetail{
			PatchSeriesItem: item,
			Body:            body,
			FilePath:        fp,
		})
		if !item.IsCoverLetter && item.SeqIndex >= 1 && body != "" {
			warnings = append(warnings, ValidatePatchDiff(item.SeqIndex, body)...)
		}
	}

	fromEmail := m.fromEmailAddress()
	smtpHost := ""
	if m.Config != nil {
		if m.Config.Gmail.Enabled && m.Config.Gmail.UseForSend {
			smtpHost = "Gmail REST API (HTTPS)"
		} else {
			smtpHost = m.Config.SMTP.Host
		}
	}

	return &Detail{
		PatchSeriesDraft: series,
		Items:            details,
		Warnings:         warnings,
		SentCount:        sentCount,
		TotalCount:       len(series.Items),
		AllToAddrs:       allTo,
		AllCcAddrs:       allCc,
		FromEmail:        fromEmail,
		SMTPHost:         smtpHost,
		IsSendingNow:     m.IsSending(seriesID),
	}, nil
}

func (m *Manager) buildItemRawEmailWithMeta(series *database.PatchSeriesDraft, item *database.PatchSeriesItem, rootMsgID string, totalCount int, body string, includeTrackingHeaders bool, date time.Time) (string, string) {
	cleanedParent := parser.CleanMsgID(series.InReplyTo)
	var inReplyTo, references string
	if item.RFCMessageID == rootMsgID {
		if cleanedParent != "" {
			inReplyTo = "<" + cleanedParent + ">"
			references = "<" + cleanedParent + ">"
		}
	} else {
		inReplyTo = rootMsgID
		if cleanedParent != "" {
			references = fmt.Sprintf("<%s> %s", cleanedParent, rootMsgID)
		} else {
			references = rootMsgID
		}
	}

	effTo := mergeUniqueAddrs(series.ToAddrs, item.ExtraTo)
	effCc := mergeUniqueAddrs(series.CcAddrs, item.ExtraCc)

	var extraHeaders []smtp.HeaderField
	if includeTrackingHeaders {
		extraHeaders = []smtp.HeaderField{
			{Name: "X-Undine-Series-ID", Value: series.SeriesID},
			{Name: "X-Undine-Series-Index", Value: strconv.Itoa(item.SeqIndex)},
			{Name: "X-Undine-Series-Total", Value: strconv.Itoa(totalCount)},
		}
	}

	return smtp.BuildPlainTextMessage(m.Config, smtp.PlainTextMessageOptions{
		To:           strings.Join(effTo, ", "),
		Cc:           strings.Join(effCc, ", "),
		Subject:      item.Subject,
		Body:         body,
		InReplyTo:    inReplyTo,
		References:   references,
		MessageID:    item.RFCMessageID,
		Date:         date,
		ExtraHeaders: extraHeaders,
	})
}

func (m *Manager) buildItemRawEmail(series *database.PatchSeriesDraft, item *database.PatchSeriesItem, rootMsgID string, totalCount int, body string, includeTrackingHeaders bool) string {
	raw, _ := m.buildItemRawEmailWithMeta(series, item, rootMsgID, totalCount, body, includeTrackingHeaders, time.Time{})
	return raw
}

func (m *Manager) rewriteDraftItemFile(series *database.PatchSeriesDraft, item *database.PatchSeriesItem, rootMsgID string, totalCount int, body string) error {
	raw := m.buildItemRawEmail(series, item, rootMsgID, totalCount, body, true)
	msg, _ := m.loadDraftMessage(item)
	if msg != nil && msg.FilePath != "" {
		if err := os.WriteFile(msg.FilePath, []byte(raw), 0600); err != nil {
			return fmt.Errorf("write draft file %s: %w", msg.FilePath, err)
		}
		if _, err := mailstore.New(m.DB, m.Maildir).IndexEmailFile(msg.FolderID, msg.FilePath); err != nil {
			return fmt.Errorf("reindex draft file %s: %w", msg.FilePath, err)
		}
		return nil
	}

	draftFolder, err := m.DB.GetOrCreateFolder(constants.FolderDrafts, false)
	if err != nil {
		return fmt.Errorf("get Drafts folder: %w", err)
	}
	savedPath, err := m.Maildir.AddMessage(constants.FolderDrafts, []byte(raw), constants.FlagDraft)
	if err != nil {
		return fmt.Errorf("add draft file: %w", err)
	}
	dbID, err := mailstore.New(m.DB, m.Maildir).IndexEmailFile(draftFolder.ID, savedPath)
	if err != nil {
		return fmt.Errorf("index new draft file: %w", err)
	}
	newDraftID := strconv.FormatInt(dbID, 10)
	if err := m.DB.UpdatePatchSeriesItemDraftMsgID(series.SeriesID, item.SeqIndex, newDraftID); err != nil {
		return err
	}
	item.DraftMsgID = newDraftID
	return nil
}

// UpdateHeaders bulk-updates shared To, Cc, In-Reply-To, and send_delay_sec across all unsent items.
func (m *Manager) UpdateHeaders(seriesID string, toAddrs, ccAddrs []string, inReplyTo string, sendDelaySec int) (*Detail, error) {
	if err := m.acquireMutation(seriesID); err != nil {
		return nil, err
	}
	defer m.releaseMutation(seriesID)

	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return nil, ErrNotFound
	}
	if len(toAddrs) == 0 {
		return nil, fmt.Errorf("%w: to_addrs must contain at least one recipient", ErrInvalidInput)
	}

	if err := m.DB.UpdatePatchSeriesHeaders(seriesID, toAddrs, ccAddrs, strings.TrimSpace(inReplyTo), sendDelaySec); err != nil {
		return nil, err
	}

	updated, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		return nil, err
	}
	rootMsgID := ""
	if len(updated.Items) > 0 {
		rootMsgID = updated.Items[0].RFCMessageID
	}

	for _, item := range updated.Items {
		if item.Status == database.SeriesItemStatusSent {
			continue
		}
		_, body := m.loadDraftMessage(item)
		if err := m.rewriteDraftItemFile(updated, item, rootMsgID, len(updated.Items), body); err != nil {
			return nil, err
		}
	}

	m.publishEvent("series_draft_updated", map[string]any{
		"series_id":  seriesID,
		"series_key": updated.SeriesKey,
		"status":     updated.Status,
	})
	return m.LoadDetail(seriesID)
}

// UpdateItem saves human edits to a single unsent cover letter or patch item verbatim.
func (m *Manager) UpdateItem(seriesID string, seqIndex int, subject, body string, extraTo, extraCc []string) (*ItemDetail, []ValidationWarning, error) {
	if err := m.acquireMutation(seriesID); err != nil {
		return nil, nil, err
	}
	defer m.releaseMutation(seriesID)

	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		return nil, nil, err
	}
	if series == nil {
		return nil, nil, ErrNotFound
	}

	var target *database.PatchSeriesItem
	for _, it := range series.Items {
		if it.SeqIndex == seqIndex {
			target = it
			break
		}
	}
	if target == nil {
		return nil, nil, ErrItemNotFound
	}
	if target.Status == database.SeriesItemStatusSent {
		return nil, nil, ErrAlreadySent
	}

	cleanSubj := strings.TrimSpace(subject)
	if cleanSubj == "" {
		cleanSubj = target.Subject
	}

	if err := m.DB.UpdatePatchSeriesItemMeta(seriesID, seqIndex, cleanSubj, extraTo, extraCc); err != nil {
		return nil, nil, err
	}
	target.Subject = cleanSubj
	if extraTo == nil {
		extraTo = make([]string, 0)
	}
	if extraCc == nil {
		extraCc = make([]string, 0)
	}
	target.ExtraTo = extraTo
	target.ExtraCc = extraCc

	rootMsgID := ""
	if len(series.Items) > 0 {
		rootMsgID = series.Items[0].RFCMessageID
	}
	if err := m.rewriteDraftItemFile(series, target, rootMsgID, len(series.Items), body); err != nil {
		return nil, nil, err
	}

	warnings := make([]ValidationWarning, 0)
	if !target.IsCoverLetter && target.SeqIndex >= 1 {
		warnings = ValidatePatchDiff(target.SeqIndex, body)
	}

	m.publishEvent("series_draft_updated", map[string]any{
		"series_id":  seriesID,
		"series_key": series.SeriesKey,
		"seq_index":  seqIndex,
		"status":     series.Status,
	})

	msg, savedBody := m.loadDraftMessage(target)
	fp := ""
	if msg != nil {
		fp = msg.FilePath
	}
	return &ItemDetail{
		PatchSeriesItem: target,
		Body:            savedBody,
		FilePath:        fp,
	}, warnings, nil
}

func (m *Manager) deleteSeriesDraftItemsAndRecord(series *database.PatchSeriesDraft) error {
	for _, item := range series.Items {
		if item.Status == database.SeriesItemStatusSent {
			continue
		}
		idVal, parseErr := strconv.ParseInt(item.DraftMsgID, 10, 64)
		if parseErr != nil {
			continue
		}
		msg, getErr := m.DB.GetMessageByID(idVal)
		if getErr != nil {
			if errors.Is(getErr, sql.ErrNoRows) {
				continue
			}
			return fmt.Errorf("lookup draft message %d: %w", idVal, getErr)
		}
		if msg == nil {
			continue
		}
		if msg.FilePath != "" {
			if rmErr := os.Remove(msg.FilePath); rmErr != nil && !os.IsNotExist(rmErr) {
				return fmt.Errorf("remove draft file %s: %w", msg.FilePath, rmErr)
			}
		}
		if delErr := m.DB.DeleteMessage(msg.ID); delErr != nil {
			return fmt.Errorf("delete draft message %d: %w", msg.ID, delErr)
		}
	}
	return m.DB.DeletePatchSeriesDraft(series.SeriesID)
}

// DiscardSeries removes an unsent series queue and deletes its remaining Maildir Drafts files.
func (m *Manager) DiscardSeries(seriesID string) error {
	if err := m.acquireMutation(seriesID); err != nil {
		return err
	}
	defer m.releaseMutation(seriesID)

	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		return err
	}
	if series == nil {
		return ErrNotFound
	}

	if err := m.deleteSeriesDraftItemsAndRecord(series); err != nil {
		return err
	}

	m.publishEvent("series_draft_updated", map[string]any{
		"series_id":  seriesID,
		"series_key": series.SeriesKey,
		"deleted":    true,
	})
	return nil
}

// TestSendSelf transmits the series only to the configured sender email with [TEST] subject prefix
// and isolated per-run Message-IDs without writing to Sent, marking items sent, or deleting Drafts files.
func (m *Manager) TestSendSelf(seriesID string) (int, error) {
	sender := m.mailSender()
	if sender == nil {
		return 0, errors.New("SMTP client not configured")
	}
	fromEmail := m.fromEmailAddress()
	if fromEmail == "" {
		return 0, errors.New("sender email is not configured")
	}

	if err := m.acquireMutation(seriesID); err != nil {
		return 0, err
	}
	defer m.releaseMutation(seriesID)

	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		return 0, err
	}
	if series == nil {
		return 0, ErrNotFound
	}

	testNow := time.Now()
	testTag := smtp.RandomTestSeriesTag()
	testRootMsgID := ""
	verifiedRootMsgID := ""

	sentCount := 0
	for i, item := range series.Items {
		_, body := m.loadItemMessageForDisplay(item)
		testMsgID := smtp.GenerateTestSeriesMessageID(testNow, testTag, i+1, fromEmail)
		if i == 0 {
			testRootMsgID = testMsgID
		}

		testItem := *item
		testItem.RFCMessageID = testMsgID
		if !strings.HasPrefix(testItem.Subject, "[TEST]") {
			testItem.Subject = "[TEST] " + testItem.Subject
		}
		testSeries := *series
		testSeries.ToAddrs = []string{fromEmail}
		testSeries.CcAddrs = nil
		testSeries.InReplyTo = ""
		testItem.ExtraTo = nil
		testItem.ExtraCc = nil

		raw, _ := m.buildItemRawEmailWithMeta(
			&testSeries,
			&testItem,
			testRootMsgID,
			len(series.Items),
			body,
			false,
			testNow.Add(time.Duration(i)*time.Second),
		)
		if i > 0 && verifiedRootMsgID != "" {
			raw = replaceRootThreadHeaders(raw, testRootMsgID, verifiedRootMsgID)
		}
		newVerifiedRoot, sendErr := sendSeriesItemRaw(sender, seriesSendOpts{
			ctx:           context.Background(),
			raw:           raw,
			recipients:    []string{fromEmail},
			saveToSent:    false,
			isRoot:        i == 0,
			origRootMsgID: testRootMsgID,
		})
		if sendErr != nil {
			return sentCount, fmt.Errorf("test send item %d failed: %w", item.SeqIndex, sendErr)
		}
		if i == 0 && newVerifiedRoot != "" {
			verifiedRootMsgID = newVerifiedRoot
		}
		sentCount++
	}
	return sentCount, nil
}

func (m *Manager) collectBlockingWarnings(series *database.PatchSeriesDraft) []ValidationWarning {
	blockers := make([]ValidationWarning, 0)
	if series == nil {
		return blockers
	}
	for _, item := range series.Items {
		if item == nil || item.Status == database.SeriesItemStatusSent {
			continue
		}
		if item.IsCoverLetter || item.SeqIndex < 1 {
			continue
		}
		_, body := m.loadItemMessageForDisplay(item)
		for _, w := range ValidatePatchDiff(item.SeqIndex, body) {
			if w.Blocking {
				blockers = append(blockers, w)
			}
		}
	}
	return blockers
}

// StartSend starts or resumes sequential human-initiated mail transmission for remaining unsent items.
func (m *Manager) StartSend(seriesID string) error {
	if m.mailSender() == nil {
		return fmt.Errorf("%w: SMTP client not configured", ErrInvalidInput)
	}

	m.mu.Lock()
	if _, active := m.activeCancels[seriesID]; active || m.mutating[seriesID] {
		m.mu.Unlock()
		return ErrAlreadySending
	}
	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if series == nil {
		m.mu.Unlock()
		return ErrNotFound
	}

	hasUnsent := false
	for _, item := range series.Items {
		if item.Status != database.SeriesItemStatusSent {
			hasUnsent = true
			break
		}
	}
	if !hasUnsent {
		m.mu.Unlock()
		return ErrAlreadySent
	}

	if blockers := m.collectBlockingWarnings(series); len(blockers) > 0 {
		m.mu.Unlock()
		msgs := make([]string, 0, len(blockers))
		for _, b := range blockers {
			msgs = append(msgs, strings.TrimSuffix(b.Message, "."))
		}
		return fmt.Errorf("%w: cannot send series until blocking issues are fixed: %s", ErrInvalidInput, strings.Join(msgs, "; "))
	}

	ctx, cancel := context.WithCancel(context.Background())
	if m.activeCancels == nil {
		m.activeCancels = make(map[string]context.CancelFunc)
	}
	m.activeCancels[seriesID] = cancel
	m.wg.Add(1)
	m.mu.Unlock()

	if err := m.DB.UpdatePatchSeriesStatus(seriesID, database.SeriesStatusSending); err != nil {
		m.mu.Lock()
		delete(m.activeCancels, seriesID)
		m.mu.Unlock()
		cancel()
		m.wg.Done()
		return err
	}

	go m.runSequentialSend(ctx, seriesID)
	return nil
}

// CancelSend signals an active sequential send for seriesID to pause cleanly after the current item.
func (m *Manager) CancelSend(seriesID string) bool {
	m.mu.Lock()
	cancel, ok := m.activeCancels[seriesID]
	m.mu.Unlock()
	if ok && cancel != nil {
		cancel()
		return true
	}
	return false
}

func (m *Manager) runSequentialSend(ctx context.Context, seriesID string) {
	defer func() {
		m.mu.Lock()
		delete(m.activeCancels, seriesID)
		m.mu.Unlock()
		m.wg.Done()
	}()

	series, err := m.DB.GetPatchSeriesDraft(seriesID)
	if err != nil || series == nil {
		return
	}

	totalCount := len(series.Items)
	sentCount := 0
	for _, item := range series.Items {
		if item.Status == database.SeriesItemStatusSent {
			sentCount++
		}
	}

	rootMsgID := ""
	if totalCount > 0 {
		rootMsgID = series.Items[0].RFCMessageID
	}

	delay := time.Duration(series.SendDelaySec) * time.Second
	if delay <= 0 {
		delay = time.Duration(database.DefaultSeriesSendDelaySec) * time.Second
	}
	m.mu.Lock()
	if m.delayOverride != nil {
		delay = *m.delayOverride
	}
	m.mu.Unlock()

	markPaused := func(seqIndex int) {
		if err := m.DB.UpdatePatchSeriesStatus(seriesID, database.SeriesStatusPaused); err != nil {
			log.Printf("[series] failed to mark series %s paused: %v", seriesID, err)
		}
		m.publishEvent("series_send_progress", map[string]any{
			"series_id":   seriesID,
			"seq_index":   seqIndex,
			"status":      database.SeriesStatusPaused,
			"sent_count":  sentCount,
			"total_count": totalCount,
		})
	}

	var lastSentDate time.Time
	verifiedRootMsgID := ""
	rootItemAlreadySent := totalCount > 0 && series.Items[0].Status == database.SeriesItemStatusSent

	for idx, item := range series.Items {
		if item.Status == database.SeriesItemStatusSent {
			if idx == 0 {
				if clean := parser.CleanMsgID(item.RFCMessageID); clean != "" {
					verifiedRootMsgID = "<" + clean + ">"
				}
			}
			if item.SentAt != nil && *item.SentAt != "" {
				if parsed, parseErr := time.Parse(time.RFC3339Nano, *item.SentAt); parseErr == nil {
					if sentTrunc := parsed.Truncate(time.Second); sentTrunc.After(lastSentDate) {
						lastSentDate = sentTrunc
					}
				}
			}
			continue
		}

		if ctx.Err() != nil {
			markPaused(item.SeqIndex)
			return
		}

		if err := m.DB.UpdatePatchSeriesItemStatus(seriesID, item.SeqIndex, database.SeriesItemStatusSending, "", nil); err != nil {
			log.Printf("[series] failed to mark item %s[%d] sending: %v", seriesID, item.SeqIndex, err)
		}
		m.publishEvent("series_send_progress", map[string]any{
			"series_id":   seriesID,
			"seq_index":   item.SeqIndex,
			"status":      database.SeriesItemStatusSending,
			"sent_count":  sentCount,
			"total_count": totalCount,
		})

		sendDate := time.Now().Truncate(time.Second)
		if !lastSentDate.IsZero() && !sendDate.After(lastSentDate) {
			sendDate = lastSentDate.Add(time.Second)
		}

		msg, body := m.loadDraftMessage(item)
		var rawToSend string
		if msg != nil && msg.FilePath != "" {
			if diskBytes, readErr := os.ReadFile(msg.FilePath); readErr == nil && len(diskBytes) > 0 {
				rawToSend = replaceDateHeader(StripSeriesHeaders(string(diskBytes)), sendDate)
			}
		}
		if rawToSend == "" {
			rawToSend, _ = m.buildItemRawEmailWithMeta(series, item, rootMsgID, totalCount, body, false, sendDate)
		}
		if idx > 0 && verifiedRootMsgID != "" {
			rawToSend = rewriteFollowupRootHeaders(rawToSend, rootItemAlreadySent, rootMsgID, verifiedRootMsgID)
		}

		effTo := mergeUniqueAddrs(series.ToAddrs, item.ExtraTo)
		effCc := mergeUniqueAddrs(series.CcAddrs, item.ExtraCc)
		recipients := extractEnvelopeRecipients(effTo, effCc)

		sender := m.mailSender()
		var sendErr error
		if sender == nil {
			sendErr = errors.New("SMTP client not configured")
		} else {
			newVerifiedRoot, err := sendSeriesItemRaw(sender, seriesSendOpts{
				ctx:           ctx,
				raw:           rawToSend,
				recipients:    recipients,
				saveToSent:    true,
				isRoot:        idx == 0,
				origRootMsgID: rootMsgID,
			})
			sendErr = err
			if idx == 0 && sendErr == nil && newVerifiedRoot != "" {
				verifiedRootMsgID = newVerifiedRoot
				if dbErr := m.DB.UpdatePatchSeriesItemRFCMessageID(seriesID, item.SeqIndex, verifiedRootMsgID); dbErr != nil {
					log.Printf("[series] failed to persist verified root Message-ID for %s[%d]: %v", seriesID, item.SeqIndex, dbErr)
				}
			}
		}
		if sendErr != nil {
			if dbErr := m.DB.UpdatePatchSeriesItemStatus(seriesID, item.SeqIndex, database.SeriesItemStatusFailed, sendErr.Error(), nil); dbErr != nil {
				log.Printf("[series] failed to record item %s[%d] failure: %v", seriesID, item.SeqIndex, dbErr)
			}
			if dbErr := m.DB.UpdatePatchSeriesStatus(seriesID, database.SeriesStatusFailed); dbErr != nil {
				log.Printf("[series] failed to record series %s failure: %v", seriesID, dbErr)
			}
			m.publishEvent("series_send_progress", map[string]any{
				"series_id":     seriesID,
				"seq_index":     item.SeqIndex,
				"status":        database.SeriesItemStatusFailed,
				"error_message": sendErr.Error(),
				"sent_count":    sentCount,
				"total_count":   totalCount,
			})
			return
		}
		lastSentDate = sendDate

		// Remove the transmitted draft copy from Drafts (SendRawMessage stored the copy in Sent).
		if msg != nil {
			if msg.FilePath != "" {
				// Best-effort cleanup of transmitted draft file.
				_ = os.Remove(msg.FilePath)
			}
			// Best-effort removal of transmitted draft DB row.
			_ = m.DB.DeleteMessage(msg.ID)
		}

		sentAt := time.Now().UTC()
		if sendDate.UTC().After(sentAt) {
			sentAt = sendDate.UTC()
		}
		if dbErr := m.DB.UpdatePatchSeriesItemStatus(seriesID, item.SeqIndex, database.SeriesItemStatusSent, "", &sentAt); dbErr != nil {
			// Critical: halt immediately if persisting sent status fails to avoid risking duplicate sends.
			log.Printf("[series] CRITICAL: failed to persist sent status for %s[%d]: %v", seriesID, item.SeqIndex, dbErr)
			if stErr := m.DB.UpdatePatchSeriesStatus(seriesID, database.SeriesStatusFailed); stErr != nil {
				log.Printf("[series] failed to mark series %s failed after DB error: %v", seriesID, stErr)
			}
			m.publishEvent("series_send_progress", map[string]any{
				"series_id":     seriesID,
				"seq_index":     item.SeqIndex,
				"status":        database.SeriesItemStatusFailed,
				"error_message": fmt.Sprintf("sent over SMTP but failed to persist state: %v", dbErr),
				"sent_count":    sentCount,
				"total_count":   totalCount,
			})
			return
		}
		sentCount++

		m.publishEvent("series_send_progress", map[string]any{
			"series_id":   seriesID,
			"seq_index":   item.SeqIndex,
			"status":      database.SeriesItemStatusSent,
			"sent_count":  sentCount,
			"total_count": totalCount,
		})

		// Check whether there are more unsent items after this one.
		hasMore := false
		for j := idx + 1; j < totalCount; j++ {
			if series.Items[j].Status != database.SeriesItemStatusSent {
				hasMore = true
				break
			}
		}
		if hasMore {
			if ctx.Err() != nil {
				markPaused(item.SeqIndex)
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				markPaused(item.SeqIndex)
				return
			case <-timer.C:
			}
		}
	}

	removedFromDrafts := true
	if err := m.DB.DeletePatchSeriesDraft(seriesID); err != nil {
		log.Printf("[series] failed to remove completed series draft %s from Drafts: %v", seriesID, err)
		if stErr := m.DB.UpdatePatchSeriesStatus(seriesID, database.SeriesStatusSent); stErr != nil {
			log.Printf("[series] failed to mark series %s sent: %v", seriesID, stErr)
			removedFromDrafts = false
		}
	}
	m.publishEvent("series_send_progress", map[string]any{
		"series_id":   seriesID,
		"status":      database.SeriesStatusSent,
		"sent_count":  sentCount,
		"total_count": totalCount,
	})
	m.publishEvent("series_draft_updated", map[string]any{
		"series_id":  seriesID,
		"series_key": series.SeriesKey,
		"status":     database.SeriesStatusSent,
		"deleted":    removedFromDrafts,
	})
}
