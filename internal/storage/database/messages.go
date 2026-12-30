package database

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/constants"
	"undined-go/internal/mailid"
)

// MessageTag represents a resolved custom color tag attached to an email.
type MessageTag struct {
	Key   string `json:"key"`
	Tag   string `json:"tag"`
	Color string `json:"color"`
}

// Message represents an indexed email row from the SQLite messages table.
type Message struct {
	ID                   int64   `json:"id"`
	MessageID            string  `json:"message_id"`
	FolderID             int64   `json:"folder_id"`
	FolderName           string  `json:"folder_name,omitempty"`
	IMAPUID              *uint32 `json:"imap_uid,omitempty"`
	GmailMsgID           string  `json:"gmail_msg_id,omitempty"`
	GmailThreadID        string  `json:"gmail_thread_id,omitempty"`
	FilePath             string  `json:"file_path"`
	Subject              string  `json:"subject"`
	FromName             string  `json:"from_name"`
	FromAddr             string  `json:"from_addr"`
	ToAddr               string  `json:"to_addr"`
	CcAddr               string  `json:"cc_addr"`
	Date                 string  `json:"date"`
	EpochTimestamp       int64   `json:"epoch_timestamp"`
	InReplyTo            string  `json:"in_reply_to"`
	ReferencesHeader     string  `json:"references_header"`
	BodyPlain            string  `json:"body_plain,omitempty"`
	IsPatch              bool    `json:"is_patch"`
	IsRead               bool    `json:"is_read"`
	IsReplied            bool    `json:"is_replied"`
	HasNotes             bool    `json:"has_notes"`
	Flags                string  `json:"flags"`
	ReviewCommitID       string  `json:"review_commit_id,omitempty"`
	ReviewCommitIDHyphen string  `json:"review-commit-id,omitempty"`
	CreatedAt            string  `json:"created_at"`

	TagKey   *string      `json:"tag_key"`
	TagName  *string      `json:"tag_name"`
	TagColor *string      `json:"tag_color"`
	Tags     []MessageTag `json:"tags"`

	ThreadDepth     int                  `json:"thread_depth"`
	ThreadPrefix    string               `json:"thread_prefix,omitempty"`
	HasChildren     bool                 `json:"has_children"`
	IsFromMe        bool                 `json:"is_from_me,omitempty"`
	IsAIReview      bool                 `json:"is_ai_review,omitempty"`
	ReviewedMessage *ReviewedMessage     `json:"reviewed_message,omitempty"`
	AIReviewMessage *ReviewedMessage     `json:"ai_review_message,omitempty"`
	HasAIReview     bool                 `json:"has_ai_review,omitempty"`
	Attachments     []*mailid.Attachment `json:"attachments,omitempty"`
}

// SearchResult represents full-text search match from FTS5.
type SearchResult struct {
	ID               int64        `json:"id"`
	MessageID        string       `json:"message_id"`
	FolderName       string       `json:"folder_name,omitempty"`
	Subject          string       `json:"subject"`
	FromName         string       `json:"from_name"`
	FromAddr         string       `json:"from_addr"`
	ToAddr           string       `json:"to_addr"`
	CcAddr           string       `json:"cc_addr"`
	Date             string       `json:"date"`
	IsPatch          bool         `json:"is_patch"`
	IsRead           bool         `json:"is_read"`
	IsReplied        bool         `json:"is_replied"`
	Flags            string       `json:"flags"`
	InReplyTo        string       `json:"in_reply_to"`
	ReferencesHeader string       `json:"references_header"`
	TagKey           *string      `json:"tag_key"`
	TagName          *string      `json:"tag_name"`
	TagColor         *string      `json:"tag_color"`
	Tags             []MessageTag `json:"tags"`
	Snippet          string       `json:"snippet"`
}

// MessageRecord holds normalized email metadata ready for SQLite persistence.
type MessageRecord struct {
	MessageID        string
	FolderID         int64
	IMAPUID          *uint32
	GmailMsgID       string
	GmailThreadID    string
	FilePath         string
	Subject          string
	FromName         string
	FromAddr         string
	ToAddr           string
	CcAddr           string
	Date             string
	EpochTimestamp   int64
	InReplyTo        string
	ReferencesHeader string
	BodyPlain        string
	IsPatch          bool
	IsRead           bool
	IsReplied        bool
	HasNotes         bool
	Flags            string
	ReviewCommitID   string
}

// HasRemoteRef reports whether the message is backed by a remote IMAP UID or Gmail message ID.
func (m *Message) HasRemoteRef() bool {
	return m != nil && ((m.IMAPUID != nil && *m.IMAPUID > 0) || m.GmailMsgID != "")
}

// InheritCustomTags merges custom color tag flags already set on other folder
// copies of msgID into currentFlags.
func (d *Database) InheritCustomTags(msgID, currentFlags string) string {
	return d.inheritCustomTags(msgID, currentFlags)
}

func (d *Database) inheritCustomTags(msgID, currentFlags string) string {
	if d == nil || d.DB == nil {
		return currentFlags
	}
	cleanID := mailid.CleanMsgID(msgID)
	if cleanID == "" {
		return currentFlags
	}
	rows, err := d.DB.Query(`
		SELECT m.flags
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE (m.message_id = ? OR m.message_id = ?)
		  AND m.flags IS NOT NULL
		  AND m.flags != ''
		  AND f.name NOT IN (?, ?);
	`, cleanID, "<"+cleanID+">", constants.FolderDrafts, constants.FolderAIReviews)
	if err != nil {
		return currentFlags
	}
	defer rows.Close()

	tokens := strings.Fields(currentFlags)
	seenLower := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		seenLower[strings.ToLower(t)] = true
	}

	for rows.Next() {
		var existingFlags string
		if err := rows.Scan(&existingFlags); err != nil {
			continue
		}
		for _, tok := range strings.Fields(existingFlags) {
			if !isStandardSystemFlagToken(tok) {
				lower := strings.ToLower(tok)
				if !seenLower[lower] {
					seenLower[lower] = true
					tokens = append(tokens, tok)
				}
			}
		}
	}
	return strings.Join(tokens, " ")
}

func (d *Database) finalizeUpsertMessage(folderID int64, msgID, toAddr, ccAddr, flags, contextLabel string) (int64, error) {
	if toAddr != "" || ccAddr != "" {
		// Best-effort address book enrichment; never fail message indexing if it errors.
		_ = d.RecordKnownAddressesFromHeaders(toAddr, ccAddr)
	}

	var id int64
	if err := d.DB.QueryRow(
		"SELECT id FROM messages WHERE folder_id = ? AND message_id = ?;",
		folderID, msgID,
	).Scan(&id); err != nil {
		d.MarkInProcessWrite()
		return 0, fmt.Errorf("failed to resolve %s id for %q: %w", contextLabel, msgID, err)
	}
	if syncErr := syncEmailTagsDB(d.DB, id, flags); syncErr != nil {
		d.MarkInProcessWrite()
		return id, fmt.Errorf("failed to sync email_tags for %s %d: %w", contextLabel, id, syncErr)
	}
	d.MarkInProcessWrite()
	return id, nil
}

// UpsertMessage inserts or updates a full indexed message row in SQLite.
func (d *Database) UpsertMessage(rec MessageRecord) (int64, error) {
	if d == nil || d.DB == nil {
		return 0, fmt.Errorf("database is not initialized")
	}
	query := `
	INSERT INTO messages (
		message_id, folder_id, imap_uid, gmail_msg_id, gmail_thread_id, file_path, subject, from_name, from_addr,
		to_addr, cc_addr, date, epoch_timestamp, in_reply_to, references_header,
		body_plain, is_patch, is_read, is_replied, has_notes, flags
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(folder_id, message_id) DO UPDATE SET
		file_path = excluded.file_path,
		imap_uid = COALESCE(excluded.imap_uid, messages.imap_uid),
		gmail_msg_id = CASE WHEN excluded.gmail_msg_id != '' THEN excluded.gmail_msg_id ELSE COALESCE(messages.gmail_msg_id, '') END,
		gmail_thread_id = CASE WHEN excluded.gmail_thread_id != '' THEN excluded.gmail_thread_id ELSE COALESCE(messages.gmail_thread_id, '') END,
		subject = excluded.subject,
		from_name = excluded.from_name,
		from_addr = excluded.from_addr,
		to_addr = excluded.to_addr,
		cc_addr = excluded.cc_addr,
		date = excluded.date,
		epoch_timestamp = excluded.epoch_timestamp,
		in_reply_to = excluded.in_reply_to,
		references_header = excluded.references_header,
		body_plain = excluded.body_plain,
		is_patch = excluded.is_patch,
		is_read = excluded.is_read,
		is_replied = CASE WHEN excluded.is_replied = 1 OR messages.is_replied = 1 THEN 1 ELSE 0 END,
		flags = excluded.flags;
	`

	_, err := d.DB.Exec(
		query,
		rec.MessageID,
		rec.FolderID,
		rec.IMAPUID,
		rec.GmailMsgID,
		rec.GmailThreadID,
		rec.FilePath,
		rec.Subject,
		rec.FromName,
		rec.FromAddr,
		rec.ToAddr,
		rec.CcAddr,
		rec.Date,
		rec.EpochTimestamp,
		rec.InReplyTo,
		rec.ReferencesHeader,
		rec.BodyPlain,
		rec.IsPatch,
		rec.IsRead,
		rec.IsReplied,
		rec.HasNotes,
		rec.Flags,
	)
	if err != nil {
		return 0, fmt.Errorf("failed to insert/update message in db: %w", err)
	}
	return d.finalizeUpsertMessage(rec.FolderID, rec.MessageID, rec.ToAddr, rec.CcAddr, rec.Flags, "message")
}

// UpsertHeaderSummary inserts or updates an unhydrated remote header summary row in SQLite.
func (d *Database) UpsertHeaderSummary(rec MessageRecord) (int64, error) {
	if d == nil || d.DB == nil {
		return 0, fmt.Errorf("database is not initialized")
	}
	readVal := 0
	if rec.IsRead {
		readVal = 1
	}
	repliedVal := 0
	if rec.IsReplied {
		repliedVal = 1
	}
	var revCommit sql.NullString
	if rec.ReviewCommitID != "" {
		revCommit = sql.NullString{String: rec.ReviewCommitID, Valid: true}
	}

	query := `
	INSERT INTO messages (
		message_id, folder_id, imap_uid, gmail_msg_id, gmail_thread_id, file_path, subject, from_name, from_addr,
		to_addr, cc_addr, date, epoch_timestamp, in_reply_to, references_header,
		body_plain, is_patch, is_read, is_replied, has_notes, flags, review_commit_id
	) VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?, 0, ?, ?)
	ON CONFLICT(folder_id, message_id) DO UPDATE SET
		imap_uid = CASE
			WHEN excluded.gmail_msg_id != '' AND excluded.imap_uid IS NULL THEN NULL
			ELSE COALESCE(excluded.imap_uid, messages.imap_uid)
		END,
		gmail_msg_id = CASE
			WHEN excluded.gmail_msg_id != '' THEN excluded.gmail_msg_id
			ELSE COALESCE(messages.gmail_msg_id, '')
		END,
		gmail_thread_id = CASE
			WHEN excluded.gmail_thread_id != '' THEN excluded.gmail_thread_id
			ELSE COALESCE(messages.gmail_thread_id, '')
		END,
		file_path = CASE
			WHEN (excluded.imap_uid IS NOT NULL AND messages.imap_uid IS NOT NULL AND excluded.imap_uid != messages.imap_uid)
			  OR (excluded.gmail_msg_id != '' AND COALESCE(messages.gmail_msg_id, '') != '' AND excluded.gmail_msg_id != messages.gmail_msg_id)
			THEN ''
			ELSE messages.file_path
		END,
		body_plain = CASE
			WHEN (excluded.imap_uid IS NOT NULL AND messages.imap_uid IS NOT NULL AND excluded.imap_uid != messages.imap_uid)
			  OR (excluded.gmail_msg_id != '' AND COALESCE(messages.gmail_msg_id, '') != '' AND excluded.gmail_msg_id != messages.gmail_msg_id)
			THEN ''
			ELSE messages.body_plain
		END,
		is_patch = CASE
			WHEN (excluded.imap_uid IS NOT NULL AND messages.imap_uid IS NOT NULL AND excluded.imap_uid != messages.imap_uid)
			  OR (excluded.gmail_msg_id != '' AND COALESCE(messages.gmail_msg_id, '') != '' AND excluded.gmail_msg_id != messages.gmail_msg_id)
			THEN 0
			ELSE messages.is_patch
		END,
		subject = excluded.subject,
		from_name = excluded.from_name,
		from_addr = excluded.from_addr,
		to_addr = excluded.to_addr,
		cc_addr = excluded.cc_addr,
		date = excluded.date,
		epoch_timestamp = excluded.epoch_timestamp,
		in_reply_to = excluded.in_reply_to,
		references_header = excluded.references_header,
		is_read = excluded.is_read,
		is_replied = CASE WHEN excluded.is_replied = 1 OR messages.is_replied = 1 THEN 1 ELSE 0 END,
		flags = excluded.flags,
		review_commit_id = COALESCE(excluded.review_commit_id, messages.review_commit_id)
	WHERE messages.imap_uid IS NULL OR excluded.imap_uid IS NULL OR excluded.imap_uid >= messages.imap_uid;
	`

	res, err := d.DB.Exec(
		query,
		rec.MessageID, rec.FolderID, rec.IMAPUID, rec.GmailMsgID, rec.GmailThreadID,
		rec.Subject, rec.FromName, rec.FromAddr,
		rec.ToAddr, rec.CcAddr, rec.Date, rec.EpochTimestamp, rec.InReplyTo,
		rec.ReferencesHeader, readVal, repliedVal, rec.Flags, revCommit,
	)
	if err != nil {
		return 0, fmt.Errorf("failed to insert header summary: %w", err)
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to inspect affected rows for header summary %q: %w", rec.MessageID, err)
	}
	if rowsAffected == 0 {
		var existingID int64
		if err := d.DB.QueryRow(
			"SELECT id FROM messages WHERE folder_id = ? AND message_id = ?;",
			rec.FolderID, rec.MessageID,
		).Scan(&existingID); err != nil {
			return 0, fmt.Errorf("failed to resolve skipped header summary id for %q: %w", rec.MessageID, err)
		}
		return existingID, nil
	}
	return d.finalizeUpsertMessage(rec.FolderID, rec.MessageID, rec.ToAddr, rec.CcAddr, rec.Flags, "header summary")
}

func scanMessage(row interface {
	Scan(dest ...any) error
}) (*Message, error) {
	return scanMessageWithExtras(row)
}

func scanMessageWithExtras(row interface {
	Scan(dest ...any) error
}, extraDest ...any) (*Message, error) {
	var m Message
	var uid sql.NullInt64
	var isPatch, isRead, isReplied, hasNotes any
	var gmailMsgID, gmailThreadID sql.NullString
	var subject, fromName, fromAddr, toAddr, ccAddr sql.NullString
	var date, inReplyTo, refsHdr, bodyPlain, flags, revCommit sql.NullString
	var epochTS sql.NullInt64

	dest := make([]any, 0, 25+len(extraDest))
	dest = append(dest,
		&m.ID, &m.MessageID, &m.FolderID, &m.FolderName, &uid,
		&gmailMsgID, &gmailThreadID, &m.FilePath,
		&subject, &fromName, &fromAddr, &toAddr, &ccAddr,
		&date, &epochTS, &inReplyTo, &refsHdr,
		&bodyPlain, &isPatch, &isRead, &isReplied, &hasNotes,
		&flags, &revCommit, &m.CreatedAt,
	)
	dest = append(dest, extraDest...)

	err := row.Scan(dest...)
	if err != nil {
		return nil, err
	}

	if uid.Valid {
		u := uint32(uid.Int64)
		m.IMAPUID = &u
	}
	m.GmailMsgID = gmailMsgID.String
	m.GmailThreadID = gmailThreadID.String
	m.Subject = subject.String
	m.FromName = fromName.String
	m.FromAddr = fromAddr.String
	m.ToAddr = toAddr.String
	m.CcAddr = ccAddr.String
	m.Date = date.String
	m.EpochTimestamp = epochTS.Int64
	m.InReplyTo = inReplyTo.String
	m.ReferencesHeader = refsHdr.String
	m.BodyPlain = bodyPlain.String
	m.Flags = flags.String
	if revCommit.Valid {
		m.ReviewCommitID = revCommit.String
	}
	m.IsPatch = toBool(isPatch)
	m.IsRead = toBool(isRead)
	m.IsReplied = toBool(isReplied)
	m.HasNotes = toBool(hasNotes)
	m.Tags = []MessageTag{}

	if m.FolderName == "AI-reviews" || m.FromName == "AI review" {
		m.IsAIReview = true
		m.MessageID = ""
		m.IsPatch = false
		m.HasNotes = false
		m.ReviewCommitID = ""
		m.ReviewCommitIDHyphen = ""
	} else if m.ReviewCommitID != "" {
		m.ReviewCommitIDHyphen = m.ReviewCommitID
	}

	return &m, nil
}

const messageSelectColumnsWithoutBody = `
	m.id, m.message_id, m.folder_id, f.name AS folder_name, m.imap_uid,
	COALESCE(m.gmail_msg_id, ''), COALESCE(m.gmail_thread_id, ''), m.file_path,
	m.subject, m.from_name, m.from_addr, m.to_addr, m.cc_addr,
	m.date, m.epoch_timestamp, m.in_reply_to, m.references_header,
	'' AS body_plain, m.is_patch, m.is_read, m.is_replied, m.has_notes,
	m.flags, m.review_commit_id, m.created_at
`

// RepliesCandidate represents a lightweight message row paired with folder origin
// and body hydration presence for virtual folder computation.
type RepliesCandidate struct {
	Message      *Message
	IsIMAP       bool
	HasBodyPlain bool
}

// ListMessagesForRepliesToMe retrieves all eligible message rows across IMAP,
// b4-imports, TODO, and Sent folders (excluding Drafts, Trash, AI-reviews, and Outbox).
func (d *Database) ListMessagesForRepliesToMe() ([]*RepliesCandidate, error) {
	if d == nil || d.DB == nil {
		return nil, fmt.Errorf("database is not initialized")
	}
	query := fmt.Sprintf(`
		SELECT %s,
		       CASE WHEN m.body_plain IS NOT NULL AND m.body_plain != '' THEN 1 ELSE 0 END AS has_body_plain
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE f.name NOT IN (?, ?, ?, ?)
		ORDER BY m.epoch_timestamp ASC, m.id ASC;
	`, messageSelectColumnsWithoutBody)

	rows, err := d.DB.Query(
		query,
		constants.FolderDrafts,
		constants.FolderTrash,
		constants.FolderAIReviews,
		constants.FolderOutbox,
	)
	if err != nil {
		return nil, fmt.Errorf("list candidates for replies-to-me: %w", err)
	}
	defer rows.Close()

	candidates := make([]*RepliesCandidate, 0)
	for rows.Next() {
		var hasBodyAny any
		m, scanErr := scanMessageWithExtras(rows, &hasBodyAny)
		if scanErr != nil {
			return nil, scanErr
		}
		isIMAP := !IsStandardFolder(m.FolderName) && !strings.EqualFold(m.FolderName, constants.FolderOutbox)
		candidates = append(candidates, &RepliesCandidate{
			Message:      m,
			IsIMAP:       isIMAP,
			HasBodyPlain: toBool(hasBodyAny),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

const messageSelectColumns = `
	m.id, m.message_id, m.folder_id, f.name AS folder_name, m.imap_uid,
	COALESCE(m.gmail_msg_id, ''), COALESCE(m.gmail_thread_id, ''), m.file_path,
	m.subject, m.from_name, m.from_addr, m.to_addr, m.cc_addr,
	m.date, m.epoch_timestamp, m.in_reply_to, m.references_header,
	m.body_plain, m.is_patch, m.is_read, m.is_replied, m.has_notes,
	m.flags, m.review_commit_id, m.created_at
`

// GetMessageByID retrieves a message by its primary database ID.
func (d *Database) GetMessageByID(id int64) (*Message, error) {
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.id = ?;
	`, messageSelectColumns)
	return scanMessage(d.DB.QueryRow(query, id))
}

// GetMessageByMsgID retrieves a message by its Message-ID (stripping angle brackets).
// Prefers hydrated messages (those with non-empty body_plain or file_path) over
// unhydrated IMAP header-only summaries when the same Message-ID exists in multiple folders.
func (d *Database) GetMessageByMsgID(msgID string) (*Message, error) {
	cleaned := mailid.CleanMsgID(msgID)
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.message_id = ? OR m.message_id = ?
		ORDER BY
			CASE WHEN m.body_plain IS NOT NULL AND m.body_plain != '' THEN 0 ELSE 1 END,
			CASE WHEN m.file_path IS NOT NULL AND m.file_path != '' THEN 0 ELSE 1 END,
			m.id DESC
		LIMIT 1;
	`, messageSelectColumns)
	return scanMessage(d.DB.QueryRow(query, cleaned, msgID))
}

// GetMessagesByMsgID retrieves all message rows across all folders matching the given Message-ID.
func (d *Database) GetMessagesByMsgID(msgID string) ([]*Message, error) {
	trimmed := strings.TrimSpace(msgID)
	cleaned := mailid.CleanMsgID(msgID)
	if cleaned == "" && trimmed == "" {
		return []*Message{}, nil
	}
	a, b, c := cleaned, "<"+cleaned+">", msgID
	if cleaned == "" {
		a, b = msgID, msgID
	}
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.message_id = ? OR m.message_id = ? OR m.message_id = ?
		ORDER BY m.id ASC;
	`, messageSelectColumns)
	rows, err := d.DB.Query(query, a, b, c)
	if err != nil {
		return []*Message{}, err
	}
	defer rows.Close()

	result := make([]*Message, 0)
	for rows.Next() {
		m, scanErr := scanMessage(rows)
		if scanErr != nil {
			return []*Message{}, scanErr
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return []*Message{}, err
	}
	return result, nil
}

// HasRepliedEvidence reports whether msgID already has replied evidence in the
// database (either another folder copy with is_replied = 1 or a Sent message
// whose In-Reply-To matches msgID).
func (d *Database) HasRepliedEvidence(msgID string) bool {
	return d.hasRepliedEvidence(msgID)
}

func (d *Database) hasRepliedEvidence(msgID string) bool {
	if d == nil || d.DB == nil {
		return false
	}
	cleaned := mailid.CleanMsgID(msgID)
	if cleaned == "" {
		return false
	}
	bracketed := "<" + cleaned + ">"
	var count int
	err := d.DB.QueryRow(`
		SELECT COUNT(1) FROM (
			SELECT 1 FROM messages WHERE (message_id = ? OR message_id = ?) AND is_replied = 1
			UNION ALL
			SELECT 1 FROM messages m
			JOIN folders f ON m.folder_id = f.id
			WHERE f.name = ? AND (m.in_reply_to = ? OR m.in_reply_to = ?)
		);
	`, cleaned, bracketed, constants.FolderSent, cleaned, bracketed).Scan(&count)
	return err == nil && count > 0
}

// GetMessageByFolderAndMsgID retrieves a message within a specific folder.
func (d *Database) GetMessageByFolderAndMsgID(folderID int64, msgID string) (*Message, error) {
	cleaned := mailid.CleanMsgID(msgID)
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.folder_id = ? AND (m.message_id = ? OR m.message_id = ?);
	`, messageSelectColumns)
	return scanMessage(d.DB.QueryRow(query, folderID, cleaned, msgID))
}

// ListMessagesWithOptions lists messages filtered by folder, with limit, offset, sorting and optional threading.
func (d *Database) ListMessagesWithOptions(folderID *int64, limit, offset int, sortBy, sortOrder string, threaded bool) ([]*Message, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("SELECT %s FROM messages m JOIN folders f ON m.folder_id = f.id ", messageSelectColumns))

	var args []any
	if folderID != nil {
		sb.WriteString("WHERE m.folder_id = ? ")
		args = append(args, *folderID)
	}

	if !threaded {
		sqlCol := "m.epoch_timestamp"
		switch strings.ToLower(sortBy) {
		case "subject":
			sqlCol = "m.subject"
		case "from":
			sqlCol = "m.from_name"
		}
		sqlOrder := "DESC"
		if strings.ToLower(sortOrder) == "asc" {
			sqlOrder = "ASC"
		}
		sb.WriteString(fmt.Sprintf("ORDER BY %s %s, m.id DESC ", sqlCol, sqlOrder))
	} else {
		sb.WriteString("ORDER BY m.epoch_timestamp DESC, m.id DESC ")
	}

	if limit > 0 {
		sb.WriteString("LIMIT ? ")
		args = append(args, limit)
	} else if offset > 0 {
		sb.WriteString("LIMIT -1 ")
	}
	if offset > 0 {
		sb.WriteString("OFFSET ? ")
		args = append(args, offset)
	}

	rows, err := d.DB.Query(sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list messages: %w", err)
	}
	defer rows.Close()

	var messages []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}

	if threaded {
		return ThreadMessages(messages, sortBy, sortOrder), nil
	}
	if strings.EqualFold(sortBy, "tag") {
		isDesc := strings.ToLower(sortOrder) != "asc"
		SortMessagesByTagPriority(messages, isDesc)
	}
	return messages, nil
}

// ListMessages lists messages optionally filtered by folder, with limit and offset.
func (d *Database) ListMessages(folderID *int64, limit, offset int) ([]*Message, error) {
	return d.ListMessagesWithOptions(folderID, limit, offset, "date", "desc", false)
}

// SetMessageRead marks a message as read or unread.
func (d *Database) SetMessageRead(id int64, read bool) error {
	val := 0
	if read {
		val = 1
	}
	_, err := d.DB.Exec("UPDATE messages SET is_read = ? WHERE id = ?;", val, id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// SetMessageReplied marks a message as replied.
func (d *Database) SetMessageReplied(id int64, replied bool) error {
	val := 0
	if replied {
		val = 1
	}
	_, err := d.DB.Exec("UPDATE messages SET is_replied = ? WHERE id = ?;", val, id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// SetMessageFlags atomically updates the flags column and synchronizes email_tags for a message.
func (d *Database) SetMessageFlags(id int64, flags string) error {
	tx, err := d.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin set flags transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec("UPDATE messages SET flags = ? WHERE id = ?;", flags, id); err != nil {
		return fmt.Errorf("update flags for message %d: %w", id, err)
	}
	if err := syncEmailTagsTx(tx, id, ExtractUserTagsFromFlags(flags), time.Now().Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set flags transaction: %w", err)
	}
	d.MarkInProcessWrite()
	return nil
}

// SetMessageIsPatch updates the is_patch flag for a message.
func (d *Database) SetMessageIsPatch(id int64, isPatch bool) error {
	val := 0
	if isPatch {
		val = 1
	}
	_, err := d.DB.Exec("UPDATE messages SET is_patch = ? WHERE id = ?;", val, id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// SetMessageNotes updates has_notes flag for a message.
func (d *Database) SetMessageNotes(id int64, hasNotes bool) error {
	val := 0
	if hasNotes {
		val = 1
	}
	_, err := d.DB.Exec("UPDATE messages SET has_notes = ? WHERE id = ?;", val, id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// SetMessageFilePath updates the file path (e.g. after Maildir rename or move).
func (d *Database) SetMessageFilePath(id int64, path string) error {
	_, err := d.DB.Exec("UPDATE messages SET file_path = ? WHERE id = ?;", path, id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// UpdateMessageSubjectAndBody updates subject and body_plain for a message (used by review updates).
func (d *Database) UpdateMessageSubjectAndBody(id int64, subject, body string) error {
	_, err := d.DB.Exec("UPDATE messages SET subject = ?, body_plain = ? WHERE id = ?;", subject, body, id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// SetMessageReviewCommit associates a git review commit ID with a message ID.
func (d *Database) SetMessageReviewCommit(msgID, commitID string) error {
	cleaned := mailid.CleanMsgID(msgID)
	_, err := d.DB.Exec(`
		INSERT INTO review_commits (message_id, commit_id) VALUES (?, ?)
		ON CONFLICT(message_id) DO UPDATE SET commit_id = excluded.commit_id;
	`, cleaned, commitID)
	if err != nil {
		return err
	}
	d.MarkInProcessWrite()
	_, err = d.DB.Exec("UPDATE messages SET review_commit_id = ? WHERE message_id = ?;", commitID, cleaned)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// GetReviewCommit retrieves the review commit ID for a message if one exists.
func (d *Database) GetReviewCommit(msgID string) (string, error) {
	cleaned := mailid.CleanMsgID(msgID)
	var commitID string
	err := d.DB.QueryRow("SELECT commit_id FROM review_commits WHERE message_id = ?;", cleaned).Scan(&commitID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return commitID, err
}

// DeleteMessage deletes a message from the database.
func (d *Database) DeleteMessage(id int64) error {
	_, err := d.DB.Exec("DELETE FROM messages WHERE id = ?;", id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// Search performs full-text search using SQLite FTS5 with matched snippets.
func (d *Database) Search(query string, limit int) ([]*SearchResult, error) {
	return d.SearchWithOptions(query, SearchOptions{Limit: limit})
}

// HydrateMessageBody updates a message row with its downloaded file path, plain body text, and patch status.
func (d *Database) HydrateMessageBody(id int64, filePath, bodyPlain string, isPatch bool) error {
	patchVal := 0
	if isPatch {
		patchVal = 1
	}
	_, err := d.DB.Exec(
		"UPDATE messages SET file_path = ?, body_plain = ?, is_patch = ? WHERE id = ?;",
		filePath, bodyPlain, patchVal, id,
	)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// GetFolderIMAPUIDs retrieves all known IMAP UIDs for a folder.
func (d *Database) GetFolderIMAPUIDs(folderID int64) ([]uint32, error) {
	rows, err := d.DB.Query("SELECT imap_uid FROM messages WHERE folder_id = ? AND imap_uid IS NOT NULL;", folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var uids []uint32
	for rows.Next() {
		var uid uint32
		if err := rows.Scan(&uid); err == nil {
			uids = append(uids, uid)
		}
	}
	return uids, nil
}

// DeleteMessagesByIMAPUIDs removes messages from the database matching the given IMAP UIDs, returning the deleted records.
func (d *Database) DeleteMessagesByIMAPUIDs(folderID int64, uids []uint32) ([]*Message, error) {
	if len(uids) == 0 {
		return []*Message{}, nil
	}

	tx, err := d.DB.Begin()
	if err != nil {
		return []*Message{}, fmt.Errorf("failed to begin delete transaction: %w", err)
	}
	defer tx.Rollback()

	deleted := make([]*Message, 0, len(uids))
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.folder_id = ? AND m.imap_uid = ?;
	`, messageSelectColumns)

	var anyDeleted bool
	for _, uid := range uids {
		msg, scanErr := scanMessage(tx.QueryRow(query, folderID, uid))
		res, delErr := tx.Exec("DELETE FROM messages WHERE folder_id = ? AND imap_uid = ?;", folderID, uid)
		if delErr != nil {
			return []*Message{}, delErr
		}
		rowsAffected, _ := res.RowsAffected()
		if rowsAffected > 0 {
			anyDeleted = true
			if scanErr == nil && msg != nil {
				deleted = append(deleted, msg)
			} else {
				u := uid
				deleted = append(deleted, &Message{
					FolderID: folderID,
					IMAPUID:  &u,
				})
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return []*Message{}, fmt.Errorf("failed to commit delete transaction: %w", err)
	}

	if anyDeleted {
		d.MarkInProcessWrite()
	}

	return deleted, nil
}

// deleteMessagesByFolderCondition removes messages in folderID matching wherePredicate, returning deleted records.
func (d *Database) deleteMessagesByFolderCondition(folderID int64, wherePredicate string) ([]*Message, error) {
	tx, err := d.DB.Begin()
	if err != nil {
		return []*Message{}, fmt.Errorf("failed to begin delete transaction: %w", err)
	}
	defer tx.Rollback()

	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.folder_id = ? AND (%s);
	`, messageSelectColumns, wherePredicate)

	rows, err := tx.Query(query, folderID)
	if err != nil {
		return []*Message{}, err
	}
	defer rows.Close()

	deleted := make([]*Message, 0)
	for rows.Next() {
		msg, scanErr := scanMessage(rows)
		if scanErr == nil && msg != nil {
			deleted = append(deleted, msg)
		}
	}
	if err := rows.Err(); err != nil {
		return []*Message{}, err
	}
	if err := rows.Close(); err != nil {
		return []*Message{}, err
	}

	delSQL := fmt.Sprintf("DELETE FROM messages WHERE folder_id = ? AND (%s);", wherePredicate)
	res, delErr := tx.Exec(delSQL, folderID)
	if delErr != nil {
		return []*Message{}, delErr
	}
	rowsAffected, raErr := res.RowsAffected()
	if raErr != nil {
		return []*Message{}, fmt.Errorf("failed to inspect affected rows: %w", raErr)
	}

	if err := tx.Commit(); err != nil {
		return []*Message{}, fmt.Errorf("failed to commit delete transaction: %w", err)
	}

	if rowsAffected > 0 {
		d.MarkInProcessWrite()
	}
	return deleted, nil
}

// DeleteMessagesWithoutIMAPUID removes any messages in the specified folder that do not have an IMAP UID.
func (d *Database) DeleteMessagesWithoutIMAPUID(folderID int64) ([]*Message, error) {
	return d.deleteMessagesByFolderCondition(folderID, "imap_uid IS NULL OR imap_uid = 0")
}

// DeleteMessagesWithoutRemoteRef removes any messages in the specified folder that lack both an IMAP UID and a Gmail message ID.
func (d *Database) DeleteMessagesWithoutRemoteRef(folderID int64) ([]*Message, error) {
	return d.deleteMessagesByFolderCondition(folderID, "(imap_uid IS NULL OR imap_uid = 0) AND COALESCE(gmail_msg_id, '') = ''")
}

// CountFolderIMAPOnlyMessages returns the number of messages in folderID that still carry
// an IMAP UID without a Gmail message ID (used to detect folders migrated from IMAP to Gmail).
func (d *Database) CountFolderIMAPOnlyMessages(folderID int64) (int64, error) {
	if d == nil || d.DB == nil {
		return 0, fmt.Errorf("database is not initialized")
	}
	var count int64
	err := d.DB.QueryRow(
		"SELECT COUNT(*) FROM messages WHERE folder_id = ? AND imap_uid IS NOT NULL AND imap_uid > 0 AND COALESCE(gmail_msg_id, '') = '';",
		folderID,
	).Scan(&count)
	return count, err
}

// ClearFolderIMAPUIDs clears legacy imap_uid values across folderID and resets its
// last_synced_uid checkpoint after migrating a folder from IMAP to Gmail.
func (d *Database) ClearFolderIMAPUIDs(folderID int64) (int64, error) {
	if d == nil || d.DB == nil {
		return 0, fmt.Errorf("database is not initialized")
	}
	res, err := d.DB.Exec(
		"UPDATE messages SET imap_uid = NULL WHERE folder_id = ? AND imap_uid IS NOT NULL;",
		folderID,
	)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if affected > 0 {
		d.MarkInProcessWrite()
	}
	folderRes, err := d.DB.Exec("UPDATE folders SET last_synced_uid = 0 WHERE id = ? AND last_synced_uid != 0;", folderID)
	if err != nil {
		return affected, err
	}
	if folderAffected, rErr := folderRes.RowsAffected(); rErr == nil && folderAffected > 0 {
		d.MarkInProcessWrite()
	}
	return affected, nil
}

// SetMessageGmailIDs associates a resolved Gmail message/thread ID with an existing message row
// and clears any legacy imap_uid so future hydrations route through Gmail.
func (d *Database) SetMessageGmailIDs(id int64, gmailMsgID, gmailThreadID string) error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	_, err := d.DB.Exec(
		"UPDATE messages SET gmail_msg_id = ?, gmail_thread_id = CASE WHEN ? != '' THEN ? ELSE gmail_thread_id END, imap_uid = NULL WHERE id = ?;",
		gmailMsgID, gmailThreadID, gmailThreadID, id,
	)
	if err != nil {
		return err
	}
	d.MarkInProcessWrite()
	return nil
}

// GetFolderGmailMsgIDs retrieves all known Gmail message IDs for a folder.
func (d *Database) GetFolderGmailMsgIDs(folderID int64) ([]string, error) {
	rows, err := d.DB.Query(
		"SELECT gmail_msg_id FROM messages WHERE folder_id = ? AND gmail_msg_id IS NOT NULL AND gmail_msg_id != '';",
		folderID,
	)
	if err != nil {
		return []string{}, err
	}
	defer rows.Close()

	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return []string{}, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return []string{}, err
	}
	return ids, nil
}

// GetMessagesByGmailMsgID retrieves all message rows across all folders matching the given Gmail message ID.
func (d *Database) GetMessagesByGmailMsgID(gmailMsgID string) ([]*Message, error) {
	if gmailMsgID == "" {
		return []*Message{}, nil
	}
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.gmail_msg_id = ?
		ORDER BY m.id ASC;
	`, messageSelectColumns)
	rows, err := d.DB.Query(query, gmailMsgID)
	if err != nil {
		return []*Message{}, err
	}
	defer rows.Close()

	result := make([]*Message, 0)
	for rows.Next() {
		m, scanErr := scanMessage(rows)
		if scanErr != nil {
			return []*Message{}, scanErr
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return []*Message{}, err
	}
	return result, nil
}

// DeleteMessagesByGmailMsgIDs removes messages in folderID matching the given Gmail message IDs, returning deleted records.
func (d *Database) DeleteMessagesByGmailMsgIDs(folderID int64, ids []string) ([]*Message, error) {
	if len(ids) == 0 {
		return []*Message{}, nil
	}

	tx, err := d.DB.Begin()
	if err != nil {
		return []*Message{}, fmt.Errorf("failed to begin delete transaction: %w", err)
	}
	defer tx.Rollback()

	deleted := make([]*Message, 0, len(ids))
	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.folder_id = ? AND m.gmail_msg_id = ?;
	`, messageSelectColumns)

	var anyDeleted bool
	for _, gid := range ids {
		if gid == "" {
			continue
		}
		msg, scanErr := scanMessage(tx.QueryRow(query, folderID, gid))
		res, delErr := tx.Exec("DELETE FROM messages WHERE folder_id = ? AND gmail_msg_id = ?;", folderID, gid)
		if delErr != nil {
			return []*Message{}, delErr
		}
		rowsAffected, raErr := res.RowsAffected()
		if raErr != nil {
			return []*Message{}, fmt.Errorf("failed to inspect affected rows: %w", raErr)
		}
		if rowsAffected > 0 {
			anyDeleted = true
			if scanErr == nil && msg != nil {
				deleted = append(deleted, msg)
			} else {
				deleted = append(deleted, &Message{
					FolderID:   folderID,
					GmailMsgID: gid,
				})
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return []*Message{}, fmt.Errorf("failed to commit delete transaction: %w", err)
	}
	if anyDeleted {
		d.MarkInProcessWrite()
	}
	return deleted, nil
}

// DeleteGmailSyncedCopiesByGmailMsgID deletes all remote-synced message rows matching gmailMsgID
// in non-local-only folders, preserving copies in local-only folders (e.g. TODO, b4-imports, Sent).
func (d *Database) DeleteGmailSyncedCopiesByGmailMsgID(gmailMsgID string) ([]*Message, error) {
	if gmailMsgID == "" {
		return []*Message{}, nil
	}

	tx, err := d.DB.Begin()
	if err != nil {
		return []*Message{}, fmt.Errorf("failed to begin delete transaction: %w", err)
	}
	defer tx.Rollback()

	query := fmt.Sprintf(`
		SELECT %s
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.gmail_msg_id = ?
		ORDER BY m.id ASC;
	`, messageSelectColumns)

	rows, err := tx.Query(query, gmailMsgID)
	if err != nil {
		return []*Message{}, err
	}
	defer rows.Close()

	deleted := make([]*Message, 0)
	for rows.Next() {
		msg, scanErr := scanMessage(rows)
		if scanErr != nil {
			return []*Message{}, scanErr
		}
		if !IsLocalOnlyFolder(msg.FolderName) {
			deleted = append(deleted, msg)
		}
	}
	if err := rows.Err(); err != nil {
		return []*Message{}, err
	}
	if err := rows.Close(); err != nil {
		return []*Message{}, err
	}

	for _, msg := range deleted {
		if _, delErr := tx.Exec("DELETE FROM messages WHERE id = ?;", msg.ID); delErr != nil {
			return []*Message{}, delErr
		}
	}

	if err := tx.Commit(); err != nil {
		return []*Message{}, fmt.Errorf("failed to commit delete transaction: %w", err)
	}
	if len(deleted) > 0 {
		d.MarkInProcessWrite()
	}
	return deleted, nil
}

// GmailTagLabel maps a local Undine tag key to its Gmail label ID and display name.
type GmailTagLabel struct {
	TagKey         string `json:"tag_key"`
	GmailLabelID   string `json:"gmail_label_id"`
	GmailLabelName string `json:"gmail_label_name"`
	UpdatedAt      int64  `json:"updated_at"`
}

// UpsertGmailTagLabel inserts or updates a tag-key to Gmail-label mapping.
func (d *Database) UpsertGmailTagLabel(tagKey, labelID, labelName string) error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	_, err := d.DB.Exec(`
		INSERT INTO gmail_tag_labels (tag_key, gmail_label_id, gmail_label_name, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(tag_key) DO UPDATE SET
			gmail_label_id = excluded.gmail_label_id,
			gmail_label_name = excluded.gmail_label_name,
			updated_at = excluded.updated_at;
	`, tagKey, labelID, labelName, time.Now().Unix())
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// ListGmailTagLabels returns all persisted tag-to-Gmail-label mappings ordered by tag key.
func (d *Database) ListGmailTagLabels() ([]GmailTagLabel, error) {
	if d == nil || d.DB == nil {
		return []GmailTagLabel{}, fmt.Errorf("database is not initialized")
	}
	rows, err := d.DB.Query(`
		SELECT tag_key, gmail_label_id, gmail_label_name, updated_at
		FROM gmail_tag_labels
		ORDER BY tag_key ASC;
	`)
	if err != nil {
		return []GmailTagLabel{}, err
	}
	defer rows.Close()

	labels := make([]GmailTagLabel, 0)
	for rows.Next() {
		var l GmailTagLabel
		if err := rows.Scan(&l.TagKey, &l.GmailLabelID, &l.GmailLabelName, &l.UpdatedAt); err != nil {
			return []GmailTagLabel{}, err
		}
		labels = append(labels, l)
	}
	if err := rows.Err(); err != nil {
		return []GmailTagLabel{}, err
	}
	return labels, nil
}

// ReviewedMessage represents the original patch email or AI review linked to an email.
type ReviewedMessage struct {
	ID         int64  `json:"id"`
	MessageID  string `json:"message_id"`
	FolderID   int64  `json:"folder_id"`
	FolderName string `json:"folder_name"`
	Subject    string `json:"subject"`
	CommitID   string `json:"commit_id,omitempty"`
}

// FindReviewedMessage locates the original email reviewed by an AI-review message.
func (d *Database) FindReviewedMessage(msg *Message) (*ReviewedMessage, error) {
	if msg == nil {
		return nil, nil
	}

	var orig *Message

	// 1. Resolve from InReplyTo
	if msg.InReplyTo != "" {
		cleanedRef := mailid.CleanMsgID(msg.InReplyTo)
		if strings.HasPrefix(cleanedRef, "id-") {
			if idNum, err := strconv.ParseInt(cleanedRef[3:], 10, 64); err == nil && idNum > 0 {
				orig, _ = d.GetMessageByID(idNum)
			}
		} else if idNum, err := strconv.ParseInt(cleanedRef, 10, 64); err == nil && idNum > 0 {
			orig, _ = d.GetMessageByID(idNum)
		}
		if orig == nil && cleanedRef != "" {
			orig, _ = d.GetMessageByMsgID(cleanedRef)
		}
	}

	// 2. Fallback: Parse headers from the raw message file if available
	if orig == nil && msg.FilePath != "" {
		if content, err := os.ReadFile(msg.FilePath); err == nil {
			rawHeaders := string(content)
			if idx := strings.Index(rawHeaders, "\n\n"); idx != -1 {
				rawHeaders = rawHeaders[:idx]
			} else if idx := strings.Index(rawHeaders, "\r\n\r\n"); idx != -1 {
				rawHeaders = rawHeaders[:idx]
			}

			// Check X-Reviewed-Message-DB-ID
			for _, line := range strings.Split(rawHeaders, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(strings.ToLower(line), "x-reviewed-message-db-id:") {
					val := strings.TrimSpace(line[len("x-reviewed-message-db-id:"):])
					if idNum, err := strconv.ParseInt(val, 10, 64); err == nil && idNum > 0 {
						orig, _ = d.GetMessageByID(idNum)
						if orig != nil {
							break
						}
					}
				}
			}

			// Check X-Reviewed-Message-ID
			if orig == nil {
				for _, line := range strings.Split(rawHeaders, "\n") {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(strings.ToLower(line), "x-reviewed-message-id:") {
						val := strings.TrimSpace(line[len("x-reviewed-message-id:"):])
						cleaned := mailid.CleanMsgID(val)
						if cleaned != "" {
							orig, _ = d.GetMessageByMsgID(cleaned)
							if orig != nil {
								break
							}
						}
					}
				}
			}
		}
	}

	// 3. Fallback: Subject matching ("AI review: <subject>", "AI review (failed): <subject>", etc.)
	if orig == nil && msg.Subject != "" {
		subj := strings.TrimSpace(msg.Subject)
		var origSubj string
		if strings.HasPrefix(subj, "AI review:") {
			origSubj = strings.TrimSpace(strings.TrimPrefix(subj, "AI review:"))
		} else if strings.HasPrefix(subj, "AI review (failed):") {
			origSubj = strings.TrimSpace(strings.TrimPrefix(subj, "AI review (failed):"))
		} else if strings.HasPrefix(subj, "AI review (cancelled):") {
			origSubj = strings.TrimSpace(strings.TrimPrefix(subj, "AI review (cancelled):"))
		}

		if origSubj != "" {
			row := d.DB.QueryRow(`
				SELECT id FROM messages
				WHERE subject = ? AND (from_name != 'AI review' OR from_name IS NULL)
				ORDER BY epoch_timestamp DESC LIMIT 1
			`, origSubj)
			var targetID int64
			if err := row.Scan(&targetID); err == nil && targetID > 0 {
				orig, _ = d.GetMessageByID(targetID)
			}
		}
	}

	if orig == nil {
		return nil, nil
	}

	fName := orig.FolderName
	if fName == "" && orig.FolderID > 0 {
		if folder, _ := d.GetFolderByID(orig.FolderID); folder != nil {
			fName = folder.Name
		}
	}

	return &ReviewedMessage{
		ID:         orig.ID,
		MessageID:  orig.MessageID,
		FolderID:   orig.FolderID,
		FolderName: fName,
		Subject:    orig.Subject,
	}, nil
}

// FindAIReviewMessage locates the AI-review email associated with a patch message or commit.
func (d *Database) FindAIReviewMessage(msg *Message) (*ReviewedMessage, error) {
	if msg == nil {
		return nil, nil
	}

	aiFolder, err := d.GetFolderByName(constants.FolderAIReviews)
	if err != nil || aiFolder == nil {
		return nil, nil
	}

	cleanedMid := mailid.CleanMsgID(msg.MessageID)
	commitID := msg.ReviewCommitID
	if commitID == "" && cleanedMid != "" {
		commitID, _ = d.GetReviewCommit(cleanedMid)
	}

	var aiMsg *Message

	// 1. Check by review_commit_id in AI-reviews folder if present
	if commitID != "" {
		row := d.DB.QueryRow(`
			SELECT id FROM messages
			WHERE folder_id = ? AND review_commit_id = ?
			ORDER BY id DESC LIMIT 1;
		`, aiFolder.ID, commitID)
		var revID int64
		if err := row.Scan(&revID); err == nil && revID > 0 {
			aiMsg, _ = d.GetMessageByID(revID)
		}
	}

	// 2. Check by in_reply_to or references_header matching msg.MessageID
	if aiMsg == nil && cleanedMid != "" {
		refPattern := "%" + cleanedMid + "%"
		row := d.DB.QueryRow(`
			SELECT id FROM messages
			WHERE folder_id = ? AND (in_reply_to LIKE ? OR references_header LIKE ?)
			ORDER BY id DESC LIMIT 1;
		`, aiFolder.ID, refPattern, refPattern)
		var revID int64
		if err := row.Scan(&revID); err == nil && revID > 0 {
			aiMsg, _ = d.GetMessageByID(revID)
		}
	}

	// 3. Check by in_reply_to matching "id-<dbID>"
	if aiMsg == nil && msg.ID > 0 {
		idPattern := fmt.Sprintf("%%id-%d%%", msg.ID)
		row := d.DB.QueryRow(`
			SELECT id FROM messages
			WHERE folder_id = ? AND in_reply_to LIKE ?
			ORDER BY id DESC LIMIT 1;
		`, aiFolder.ID, idPattern)
		var revID int64
		if err := row.Scan(&revID); err == nil && revID > 0 {
			aiMsg, _ = d.GetMessageByID(revID)
		}
	}

	// 4. Fallback: Check header files in AI-reviews folder for X-Reviewed-Commit-ID,
	// X-Reviewed-Message-ID, or X-Reviewed-Message-DB-ID
	if aiMsg == nil {
		rows, err := d.DB.Query(`SELECT id, file_path FROM messages WHERE folder_id = ? ORDER BY id DESC`, aiFolder.ID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var fid int64
				var fpath string
				if err := rows.Scan(&fid, &fpath); err == nil && fpath != "" {
					if content, err := os.ReadFile(fpath); err == nil {
						rawHeaders := string(content)
						if idx := strings.Index(rawHeaders, "\n\n"); idx != -1 {
							rawHeaders = rawHeaders[:idx]
						} else if idx := strings.Index(rawHeaders, "\r\n\r\n"); idx != -1 {
							rawHeaders = rawHeaders[:idx]
						}
						matched := false
						for _, line := range strings.Split(rawHeaders, "\n") {
							line = strings.TrimSpace(line)
							lower := strings.ToLower(line)
							if commitID != "" && strings.HasPrefix(lower, "x-reviewed-commit-id:") {
								cVal := strings.TrimSpace(line[len("x-reviewed-commit-id:"):])
								if cVal == commitID {
									matched = true
									break
								}
							}
							if cleanedMid != "" && strings.HasPrefix(lower, "x-reviewed-message-id:") {
								mVal := mailid.CleanMsgID(line[len("x-reviewed-message-id:"):])
								if mVal == cleanedMid {
									matched = true
									break
								}
							}
							if msg.ID > 0 && strings.HasPrefix(lower, "x-reviewed-message-db-id:") {
								idVal := strings.TrimSpace(line[len("x-reviewed-message-db-id:"):])
								if idVal == fmt.Sprintf("%d", msg.ID) {
									matched = true
									break
								}
							}
						}
						if matched {
							aiMsg, _ = d.GetMessageByID(fid)
							if commitID != "" && aiMsg != nil {
								_, _ = d.DB.Exec("UPDATE messages SET review_commit_id = ? WHERE id = ?", commitID, fid)
								d.MarkInProcessWrite()
							}
							break
						}
					}
				}
			}
		}
	}

	if aiMsg == nil {
		return nil, nil
	}

	return &ReviewedMessage{
		ID:         aiMsg.ID,
		MessageID:  aiMsg.MessageID,
		FolderID:   aiFolder.ID,
		FolderName: aiFolder.Name,
		Subject:    aiMsg.Subject,
		CommitID:   commitID,
	}, nil
}
