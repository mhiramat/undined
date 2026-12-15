package database

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"undined-go/internal/constants"
)

// IsLocalOnlyFolder reports whether folderName is an UndineD local-only mailbox
// (not backed by a remote IMAP folder).
func IsLocalOnlyFolder(folderName string) bool {
	switch folderName {
	case constants.FolderB4Imports,
		constants.FolderDrafts,
		constants.FolderTODO,
		constants.FolderOutbox,
		constants.FolderSent,
		constants.FolderAIReviews,
		constants.FolderTrash:
		return true
	default:
		return false
	}
}

// ExtractUserTagsFromFlags parses a space/comma-separated flags column value and
// returns all non-system user keyword tags sorted by priority rank (never nil).
func ExtractUserTagsFromFlags(flags string) []string {
	tags := make([]string, 0)
	if strings.TrimSpace(flags) == "" {
		return tags
	}
	cleaned := strings.ReplaceAll(flags, ",", " ")
	seen := make(map[string]struct{})
	for _, tok := range strings.Fields(cleaned) {
		if tok == "" || strings.HasPrefix(tok, `\`) || isStandardSystemFlagToken(tok) {
			continue
		}
		lower := strings.ToLower(tok)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		tags = append(tags, tok)
	}
	sort.SliceStable(tags, func(i, j int) bool {
		ri := flagTokenPriorityRank(tags[i])
		rj := flagTokenPriorityRank(tags[j])
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(tags[i]) < strings.ToLower(tags[j])
	})
	return tags
}

// ExtractSystemFlagsFromFlags returns all IMAP/Maildir system flag tokens from flags,
// preserving order and deduplicating case-insensitively (never nil).
func ExtractSystemFlagsFromFlags(flags string) []string {
	sys := make([]string, 0)
	if strings.TrimSpace(flags) == "" {
		return sys
	}
	cleaned := strings.ReplaceAll(flags, ",", " ")
	seen := make(map[string]struct{})
	for _, tok := range strings.Fields(cleaned) {
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, `\`) || isStandardSystemFlagToken(tok) {
			lower := strings.ToLower(tok)
			if _, dup := seen[lower]; dup {
				continue
			}
			seen[lower] = struct{}{}
			sys = append(sys, tok)
		}
	}
	return sys
}

func syncEmailTagsTx(tx *sql.Tx, emailID int64, tags []string, nowUnix int64) error {
	if _, err := tx.Exec("DELETE FROM email_tags WHERE email_id = ?;", emailID); err != nil {
		return fmt.Errorf("clear email_tags for %d: %w", emailID, err)
	}
	if len(tags) == 0 {
		return nil
	}
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO email_tags (email_id, tag, updated_at) VALUES (?, ?, ?);")
	if err != nil {
		return fmt.Errorf("prepare email_tags insert: %w", err)
	}
	defer stmt.Close()

	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		t := strings.TrimSpace(tag)
		if t == "" {
			continue
		}
		lower := strings.ToLower(t)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		if _, err := stmt.Exec(emailID, t, nowUnix); err != nil {
			return fmt.Errorf("insert email_tag %q for %d: %w", t, emailID, err)
		}
	}
	return nil
}

func syncEmailTagsDB(db *sql.DB, emailID int64, flags string) error {
	tags := ExtractUserTagsFromFlags(flags)
	now := time.Now().Unix()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := syncEmailTagsTx(tx, emailID, tags, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SyncAllEmailTagsFromFlags rebuilds the normalized email_tags index from
// messages.flags across all rows.
func (d *Database) SyncAllEmailTagsFromFlags() error {
	if d == nil || d.DB == nil {
		return nil
	}
	if err := syncAllEmailTagsFromFlags(d.DB); err != nil {
		return err
	}
	d.MarkInProcessWrite()
	return nil
}

func syncAllEmailTagsFromFlags(db *sql.DB) error {
	rows, err := db.Query("SELECT id, COALESCE(flags, '') FROM messages;")
	if err != nil {
		return err
	}
	defer rows.Close()

	type msgTags struct {
		id   int64
		tags []string
	}
	var items []msgTags
	for rows.Next() {
		var id int64
		var flags string
		if err := rows.Scan(&id, &flags); err != nil {
			return fmt.Errorf("scan message flags for email_tags sync: %w", err)
		}
		items = append(items, msgTags{
			id:   id,
			tags: ExtractUserTagsFromFlags(flags),
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec("DELETE FROM email_tags;"); err != nil {
		return err
	}

	stmt, err := tx.Prepare("INSERT OR IGNORE INTO email_tags (email_id, tag, updated_at) VALUES (?, ?, ?);")
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().Unix()
	for _, item := range items {
		for _, tag := range item.tags {
			if _, err := stmt.Exec(item.id, tag, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// TagUpdateOp describes an atomic tag mutation for a single message copy.
type TagUpdateOp struct {
	EmailID          int64
	FolderID         int64
	FolderName       string
	IMAPUID          uint32
	GmailMsgID       string
	NewFlags         string
	AfterTags        []string
	AddTags          []string
	RemoveTags       []string
	EnqueueIMAPSync  bool
	EnqueueGmailSync bool
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertRemoteTagSyncQueue(ex sqlExecer, emailID, folderID int64, folderName string, imapUID uint32, gmailMsgID string, addTags, removeTags []string, now int64) error {
	_, err := ex.Exec(`
		INSERT INTO imap_sync_queue (
			email_id, folder_id, folder_name, imap_uid, gmail_msg_id,
			add_tags, remove_tags, status, attempts, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', 0, '', ?, ?);
	`,
		emailID,
		folderID,
		folderName,
		imapUID,
		gmailMsgID,
		strings.Join(addTags, " "),
		strings.Join(removeTags, " "),
		now,
		now,
	)
	if err != nil {
		return fmt.Errorf("enqueue remote tag sync for message %d: %w", emailID, err)
	}
	return nil
}

func shouldEnqueueIMAPTagSync(folderName string, imapUID uint32, addTags, removeTags []string) bool {
	return strings.TrimSpace(folderName) != "" &&
		imapUID > 0 &&
		!IsLocalOnlyFolder(folderName) &&
		(len(addTags) > 0 || len(removeTags) > 0)
}

func shouldEnqueueGmailTagSync(folderName, gmailMsgID string, addTags, removeTags []string) bool {
	return strings.TrimSpace(folderName) != "" &&
		strings.TrimSpace(gmailMsgID) != "" &&
		!IsLocalOnlyFolder(folderName) &&
		(len(addTags) > 0 || len(removeTags) > 0)
}

// EnqueueIMAPTagSync records a pending IMAP custom keyword flag synchronization job
// in imap_sync_queue for asynchronous execution by the daemon poller.
func (d *Database) EnqueueIMAPTagSync(emailID, folderID int64, folderName string, imapUID uint32, addTags, removeTags []string) error {
	if d == nil || d.DB == nil {
		return nil
	}
	if !shouldEnqueueIMAPTagSync(folderName, imapUID, addTags, removeTags) {
		return nil
	}
	if err := insertRemoteTagSyncQueue(d.DB, emailID, folderID, folderName, imapUID, "", addTags, removeTags, time.Now().Unix()); err != nil {
		return err
	}
	d.MarkInProcessWrite()
	return nil
}

// EnqueueGmailTagSync records a pending Gmail label synchronization job
// in imap_sync_queue for asynchronous execution by the Gmail poller.
func (d *Database) EnqueueGmailTagSync(emailID, folderID int64, folderName, gmailMsgID string, addTags, removeTags []string) error {
	if d == nil || d.DB == nil {
		return nil
	}
	trimmedID := strings.TrimSpace(gmailMsgID)
	if !shouldEnqueueGmailTagSync(folderName, trimmedID, addTags, removeTags) {
		return nil
	}
	if err := insertRemoteTagSyncQueue(d.DB, emailID, folderID, folderName, 0, trimmedID, addTags, removeTags, time.Now().Unix()); err != nil {
		return err
	}
	d.MarkInProcessWrite()
	return nil
}

// BatchUpdateEmailTags applies all provided tag updates inside a single SQLite
// transaction, updating messages.flags, email_tags, and conditionally enqueueing
// remote IMAP/Gmail tag synchronization jobs in imap_sync_queue.
func (d *Database) BatchUpdateEmailTags(ops []TagUpdateOp) (int, error) {
	if len(ops) == 0 {
		return 0, nil
	}

	tx, err := d.DB.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin tag update transaction: %w", err)
	}
	defer tx.Rollback()

	now := time.Now().Unix()
	queuedCount := 0

	for _, op := range ops {
		if _, err := tx.Exec("UPDATE messages SET flags = ? WHERE id = ?;", op.NewFlags, op.EmailID); err != nil {
			return 0, fmt.Errorf("update flags for message %d: %w", op.EmailID, err)
		}
		if err := syncEmailTagsTx(tx, op.EmailID, op.AfterTags, now); err != nil {
			return 0, err
		}
		enqueuedIMAP := false
		if op.EnqueueIMAPSync && shouldEnqueueIMAPTagSync(op.FolderName, op.IMAPUID, op.AddTags, op.RemoveTags) {
			if err := insertRemoteTagSyncQueue(tx, op.EmailID, op.FolderID, op.FolderName, op.IMAPUID, "", op.AddTags, op.RemoveTags, now); err != nil {
				return 0, err
			}
			queuedCount++
			enqueuedIMAP = true
		}
		wantGmail := op.EnqueueGmailSync || (op.EnqueueIMAPSync && !enqueuedIMAP)
		if wantGmail && shouldEnqueueGmailTagSync(op.FolderName, op.GmailMsgID, op.AddTags, op.RemoveTags) {
			if err := insertRemoteTagSyncQueue(tx, op.EmailID, op.FolderID, op.FolderName, 0, strings.TrimSpace(op.GmailMsgID), op.AddTags, op.RemoveTags, now); err != nil {
				return 0, err
			}
			queuedCount++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit tag update transaction: %w", err)
	}
	d.MarkInProcessWrite()
	return queuedCount, nil
}

// GetTagCounts returns the message count per tag stored in email_tags,
// optionally restricted to a specific folder name.
func (d *Database) GetTagCounts(folderName string) (map[string]int, error) {
	counts := make(map[string]int)
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(folderName) != "" {
		rows, err = d.DB.Query(`
			SELECT et.tag, COUNT(*)
			FROM email_tags et
			JOIN messages m ON et.email_id = m.id
			JOIN folders f ON m.folder_id = f.id
			WHERE f.name = ?
			GROUP BY et.tag;
		`, folderName)
	} else {
		rows, err = d.DB.Query(`
			SELECT tag, COUNT(*)
			FROM email_tags
			GROUP BY tag;
		`)
	}
	if err != nil {
		return counts, err
	}
	defer rows.Close()

	for rows.Next() {
		var tag string
		var cnt int
		if err := rows.Scan(&tag, &cnt); err != nil {
			return counts, err
		}
		counts[tag] = cnt
	}
	return counts, rows.Err()
}

// IMAPSyncQueueItem represents a queued remote IMAP or Gmail tag sync operation.
type IMAPSyncQueueItem struct {
	ID         int64
	EmailID    int64
	FolderID   int64
	FolderName string
	IMAPUID    uint32
	GmailMsgID string
	AddTags    []string
	RemoveTags []string
	Status     string
	Attempts   int
	LastError  string
	CreatedAt  int64
	UpdatedAt  int64
}

func (d *Database) listPendingSyncQueue(whereClause string, limit int, extraArgs ...any) ([]IMAPSyncQueueItem, error) {
	if limit <= 0 {
		limit = 100
	}
	query := fmt.Sprintf(`
		SELECT id, email_id, folder_id, folder_name, imap_uid, COALESCE(gmail_msg_id, ''),
		       add_tags, remove_tags, status, attempts, last_error, created_at, updated_at
		FROM imap_sync_queue
		WHERE %s
		ORDER BY id ASC
		LIMIT ?;
	`, whereClause)
	args := make([]any, 0, len(extraArgs)+1)
	args = append(args, extraArgs...)
	args = append(args, limit)
	rows, err := d.DB.Query(query, args...)
	if err != nil {
		return []IMAPSyncQueueItem{}, err
	}
	defer rows.Close()

	items := make([]IMAPSyncQueueItem, 0)
	for rows.Next() {
		var item IMAPSyncQueueItem
		var uid int64
		var addStr, removeStr string
		if err := rows.Scan(
			&item.ID, &item.EmailID, &item.FolderID, &item.FolderName, &uid, &item.GmailMsgID,
			&addStr, &removeStr, &item.Status, &item.Attempts, &item.LastError,
			&item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			return []IMAPSyncQueueItem{}, err
		}
		item.IMAPUID = uint32(uid)
		item.AddTags = strings.Fields(addStr)
		item.RemoveTags = strings.Fields(removeStr)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return []IMAPSyncQueueItem{}, err
	}
	return items, nil
}

// ListPendingIMAPSyncQueue returns pending IMAP tag sync jobs ordered FIFO.
func (d *Database) ListPendingIMAPSyncQueue(limit int) ([]*IMAPSyncQueueItem, error) {
	raw, err := d.listPendingSyncQueue("status = 'pending' AND imap_uid > 0 AND COALESCE(gmail_msg_id, '') = ''", limit)
	if err != nil {
		return []*IMAPSyncQueueItem{}, err
	}
	items := make([]*IMAPSyncQueueItem, len(raw))
	for i := range raw {
		item := raw[i]
		items[i] = &item
	}
	return items, nil
}

// ListPendingGmailSyncQueue returns pending Gmail label sync jobs ordered FIFO.
func (d *Database) ListPendingGmailSyncQueue(limit int) ([]IMAPSyncQueueItem, error) {
	return d.listPendingSyncQueue("status = 'pending' AND COALESCE(gmail_msg_id, '') != ''", limit)
}

// ListPendingGmailSyncQueueAfter returns pending Gmail label sync jobs with id > afterID ordered FIFO.
func (d *Database) ListPendingGmailSyncQueueAfter(afterID int64, limit int) ([]IMAPSyncQueueItem, error) {
	return d.listPendingSyncQueue("status = 'pending' AND COALESCE(gmail_msg_id, '') != '' AND id > ?", limit, afterID)
}

// MarkIMAPSyncQueueDone marks a queued IMAP tag sync job as completed.
func (d *Database) MarkIMAPSyncQueueDone(id int64) error {
	_, err := d.DB.Exec(
		"UPDATE imap_sync_queue SET status = 'done', last_error = '', updated_at = ? WHERE id = ?;",
		time.Now().Unix(), id,
	)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// MarkGmailSyncQueueDone marks a queued Gmail label sync job as completed.
func (d *Database) MarkGmailSyncQueueDone(id int64) error {
	return d.MarkIMAPSyncQueueDone(id)
}

// MarkIMAPSyncQueueFailed increments attempts and records an error on a pending queued job,
// transitioning it to 'failed' once attempts reach maxAttempts.
func (d *Database) MarkIMAPSyncQueueFailed(id int64, errMsg string, maxAttempts int) error {
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	_, err := d.DB.Exec(`
		UPDATE imap_sync_queue
		SET attempts = attempts + 1,
		    last_error = ?,
		    status = CASE WHEN attempts + 1 >= ? THEN 'failed' ELSE 'pending' END,
		    updated_at = ?
		WHERE id = ? AND status = 'pending';
	`, errMsg, maxAttempts, time.Now().Unix(), id)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// CountPendingIMAPSyncQueue returns the number of pending IMAP tag sync items.
func (d *Database) CountPendingIMAPSyncQueue() (int, error) {
	var cnt int
	err := d.DB.QueryRow(
		"SELECT COUNT(*) FROM imap_sync_queue WHERE status = 'pending' AND imap_uid > 0 AND COALESCE(gmail_msg_id, '') = '';",
	).Scan(&cnt)
	return cnt, err
}

// CountPendingGmailSyncQueue returns the number of pending Gmail label sync items.
func (d *Database) CountPendingGmailSyncQueue() (int, error) {
	var cnt int
	err := d.DB.QueryRow(
		"SELECT COUNT(*) FROM imap_sync_queue WHERE status = 'pending' AND COALESCE(gmail_msg_id, '') != '';",
	).Scan(&cnt)
	return cnt, err
}

// MessageFilterOptions specifies filter parameters for ListMessagesFiltered.
type MessageFilterOptions struct {
	FolderID    *int64
	Limit       int
	Offset      int
	From        []string
	To          []string
	Cc          []string
	Recipient   []string
	ExcludeFrom []string
	HasTags     []string
	WithoutTags []string
	IsPatch     *bool
}

func appendAddressFilterClause(sb *strings.Builder, args []any, columns, terms []string) []any {
	cleaned := make([]string, 0, len(terms))
	for _, t := range terms {
		if lower := strings.ToLower(strings.TrimSpace(t)); lower != "" {
			cleaned = append(cleaned, lower)
		}
	}
	if len(cleaned) == 0 || len(columns) == 0 {
		return args
	}
	sb.WriteString("AND (")
	clauseIdx := 0
	for _, term := range cleaned {
		for _, col := range columns {
			if clauseIdx > 0 {
				sb.WriteString(" OR ")
			}
			sb.WriteString("INSTR(LOWER(COALESCE(")
			sb.WriteString(col)
			sb.WriteString(", '')), ?) > 0")
			args = append(args, term)
			clauseIdx++
		}
	}
	sb.WriteString(") ")
	return args
}

func makePlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ", ")
}

// ListMessagesFiltered lists messages using SQLite filters backed by email_tags.
func (d *Database) ListMessagesFiltered(opts MessageFilterOptions) ([]*Message, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("SELECT %s FROM messages m JOIN folders f ON m.folder_id = f.id WHERE 1=1 ", messageSelectColumns))

	var args []any
	if opts.FolderID != nil {
		sb.WriteString("AND m.folder_id = ? ")
		args = append(args, *opts.FolderID)
	}
	if opts.IsPatch != nil {
		if *opts.IsPatch {
			sb.WriteString("AND m.is_patch = 1 ")
		} else {
			sb.WriteString("AND m.is_patch = 0 ")
		}
	}
	args = appendAddressFilterClause(&sb, args, []string{"m.from_name", "m.from_addr"}, opts.From)
	args = appendAddressFilterClause(&sb, args, []string{"m.to_addr"}, opts.To)
	args = appendAddressFilterClause(&sb, args, []string{"m.cc_addr"}, opts.Cc)
	args = appendAddressFilterClause(&sb, args, []string{"m.to_addr", "m.cc_addr"}, opts.Recipient)
	if len(opts.ExcludeFrom) > 0 {
		sb.WriteString(fmt.Sprintf("AND LOWER(COALESCE(m.from_addr, '')) NOT IN (%s) ", makePlaceholders(len(opts.ExcludeFrom))))
		for _, addr := range opts.ExcludeFrom {
			args = append(args, strings.ToLower(strings.TrimSpace(addr)))
		}
	}
	if len(opts.HasTags) > 0 {
		sb.WriteString(fmt.Sprintf("AND EXISTS (SELECT 1 FROM email_tags t WHERE t.email_id = m.id AND LOWER(t.tag) IN (%s)) ", makePlaceholders(len(opts.HasTags))))
		for _, tag := range opts.HasTags {
			args = append(args, strings.ToLower(strings.TrimSpace(tag)))
		}
	}
	if len(opts.WithoutTags) > 0 {
		sb.WriteString(fmt.Sprintf("AND NOT EXISTS (SELECT 1 FROM email_tags t WHERE t.email_id = m.id AND LOWER(t.tag) IN (%s)) ", makePlaceholders(len(opts.WithoutTags))))
		for _, tag := range opts.WithoutTags {
			args = append(args, strings.ToLower(strings.TrimSpace(tag)))
		}
	}

	sb.WriteString("ORDER BY m.epoch_timestamp DESC, m.id DESC ")
	if opts.Limit > 0 {
		sb.WriteString("LIMIT ? ")
		args = append(args, opts.Limit)
	} else if opts.Offset > 0 {
		sb.WriteString("LIMIT -1 ")
	}
	if opts.Offset > 0 {
		sb.WriteString("OFFSET ? ")
		args = append(args, opts.Offset)
	}

	rows, err := d.DB.Query(sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list filtered messages: %w", err)
	}
	defer rows.Close()

	messages := make([]*Message, 0)
	for rows.Next() {
		m, scanErr := scanMessage(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// SearchOptions specifies optional folder, address, tag, and message DB ID filters for SearchWithOptions.
type SearchOptions struct {
	Limit              int
	FolderName         string
	From               []string
	To                 []string
	Cc                 []string
	Recipient          []string
	HasTags            []string
	WithoutTags        []string
	RestrictMessageIDs bool
	AllowedMessageIDs  map[int64]struct{}
}

// SearchWithOptions performs FTS5 search with optional folder and email_tags filters.
func (d *Database) SearchWithOptions(query string, opts SearchOptions) ([]*SearchResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}

	cleanQuery := strings.TrimSpace(query)
	if cleanQuery == "" {
		return []*SearchResult{}, nil
	}
	if opts.RestrictMessageIDs && len(opts.AllowedMessageIDs) == 0 {
		return []*SearchResult{}, nil
	}

	const maxSQLAllowedIDs = 400
	useSQLAllowedIDs := opts.RestrictMessageIDs && len(opts.AllowedMessageIDs) <= maxSQLAllowedIDs
	postFilterAllowedIDs := opts.RestrictMessageIDs && !useSQLAllowedIDs

	var sortedAllowedIDs []int64
	if useSQLAllowedIDs {
		sortedAllowedIDs = make([]int64, 0, len(opts.AllowedMessageIDs))
		for id := range opts.AllowedMessageIDs {
			sortedAllowedIDs = append(sortedAllowedIDs, id)
		}
		sort.Slice(sortedAllowedIDs, func(i, j int) bool { return sortedAllowedIDs[i] < sortedAllowedIDs[j] })
	}

	buildSQL := func() (string, []any) {
		var sb strings.Builder
		sb.WriteString(`
		SELECT
			m.id,
			m.message_id,
			f.name AS folder_name,
			m.subject,
			COALESCE(m.from_name, ''),
			m.from_addr,
			COALESCE(m.to_addr, ''),
			COALESCE(m.cc_addr, ''),
			m.date,
			m.is_patch,
			m.is_read,
			m.is_replied,
			COALESCE(m.flags, ''),
			COALESCE(m.in_reply_to, ''),
			COALESCE(m.references_header, ''),
			snippet(messages_fts, 3, '<mark>', '</mark>', '...', 32) AS matched_snippet
		FROM messages_fts
		JOIN messages m ON messages_fts.rowid = m.id
		JOIN folders f ON m.folder_id = f.id
		WHERE messages_fts MATCH ? `)

		args := []any{cleanQuery}
		if strings.TrimSpace(opts.FolderName) != "" {
			sb.WriteString("AND f.name = ? ")
			args = append(args, strings.TrimSpace(opts.FolderName))
		}
		args = appendAddressFilterClause(&sb, args, []string{"m.from_name", "m.from_addr"}, opts.From)
		args = appendAddressFilterClause(&sb, args, []string{"m.to_addr"}, opts.To)
		args = appendAddressFilterClause(&sb, args, []string{"m.cc_addr"}, opts.Cc)
		args = appendAddressFilterClause(&sb, args, []string{"m.to_addr", "m.cc_addr"}, opts.Recipient)
		if useSQLAllowedIDs {
			sb.WriteString(fmt.Sprintf("AND m.id IN (%s) ", makePlaceholders(len(sortedAllowedIDs))))
			for _, id := range sortedAllowedIDs {
				args = append(args, id)
			}
		}
		if len(opts.HasTags) > 0 {
			sb.WriteString(fmt.Sprintf("AND EXISTS (SELECT 1 FROM email_tags t WHERE t.email_id = m.id AND LOWER(t.tag) IN (%s)) ", makePlaceholders(len(opts.HasTags))))
			for _, tag := range opts.HasTags {
				args = append(args, strings.ToLower(strings.TrimSpace(tag)))
			}
		}
		if len(opts.WithoutTags) > 0 {
			sb.WriteString(fmt.Sprintf("AND NOT EXISTS (SELECT 1 FROM email_tags t WHERE t.email_id = m.id AND LOWER(t.tag) IN (%s)) ", makePlaceholders(len(opts.WithoutTags))))
			for _, tag := range opts.WithoutTags {
				args = append(args, strings.ToLower(strings.TrimSpace(tag)))
			}
		}
		if postFilterAllowedIDs {
			sb.WriteString("ORDER BY rank;")
		} else {
			sb.WriteString("ORDER BY rank LIMIT ?;")
			args = append(args, limit)
		}
		return sb.String(), args
	}

	sqlQuery, args := buildSQL()
	rows, err := d.DB.Query(sqlQuery, args...)
	if err != nil {
		escaped := fmt.Sprintf(`"%s"`, strings.ReplaceAll(cleanQuery, `"`, `""`))
		args[0] = escaped
		rows, err = d.DB.Query(sqlQuery, args...)
		if err != nil {
			return nil, fmt.Errorf("FTS5 search error: %w", err)
		}
	}
	defer rows.Close()

	results := make([]*SearchResult, 0)
	for rows.Next() {
		var r SearchResult
		var isPatch, isRead, isReplied any
		if err := rows.Scan(
			&r.ID,
			&r.MessageID,
			&r.FolderName,
			&r.Subject,
			&r.FromName,
			&r.FromAddr,
			&r.ToAddr,
			&r.CcAddr,
			&r.Date,
			&isPatch,
			&isRead,
			&isReplied,
			&r.Flags,
			&r.InReplyTo,
			&r.ReferencesHeader,
			&r.Snippet,
		); err != nil {
			return nil, err
		}
		if postFilterAllowedIDs {
			if _, ok := opts.AllowedMessageIDs[r.ID]; !ok {
				continue
			}
		}
		r.IsPatch = toBool(isPatch)
		r.IsRead = toBool(isRead)
		r.IsReplied = toBool(isReplied)
		r.Tags = []MessageTag{}
		results = append(results, &r)
		if postFilterAllowedIDs && len(results) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// ThreadMessageMeta is a lightweight projection of a message row without body_plain,
// used to aggregate threads quickly without loading large patch diffs into memory.
type ThreadMessageMeta struct {
	ID               int64
	MessageID        string
	FolderID         int64
	FolderName       string
	FilePath         string
	Subject          string
	FromName         string
	FromAddr         string
	Date             string
	EpochTimestamp   int64
	InReplyTo        string
	ReferencesHeader string
	IsPatch          bool
	IsReplied        bool
	Flags            string
	HasBodyPlain     bool
}

// ListAllMessagesMeta returns lightweight metadata for all non-AI-review messages across folders.
func (d *Database) ListAllMessagesMeta() ([]*ThreadMessageMeta, error) {
	rows, err := d.DB.Query(`
		SELECT
			m.id,
			COALESCE(m.message_id, ''),
			m.folder_id,
			f.name,
			COALESCE(m.file_path, ''),
			COALESCE(m.subject, ''),
			COALESCE(m.from_name, ''),
			COALESCE(m.from_addr, ''),
			COALESCE(m.date, ''),
			COALESCE(m.epoch_timestamp, 0),
			COALESCE(m.in_reply_to, ''),
			COALESCE(m.references_header, ''),
			m.is_patch,
			m.is_replied,
			COALESCE(m.flags, ''),
			CASE WHEN m.body_plain IS NOT NULL AND m.body_plain != '' THEN 1 ELSE 0 END AS has_body
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE f.name != ?
		ORDER BY m.epoch_timestamp ASC, m.id ASC;
	`, constants.FolderAIReviews)
	if err != nil {
		return nil, fmt.Errorf("list thread message metadata: %w", err)
	}
	defer rows.Close()

	res := make([]*ThreadMessageMeta, 0)
	for rows.Next() {
		var m ThreadMessageMeta
		var isPatch, isReplied, hasBody any
		if err := rows.Scan(
			&m.ID, &m.MessageID, &m.FolderID, &m.FolderName, &m.FilePath,
			&m.Subject, &m.FromName, &m.FromAddr, &m.Date, &m.EpochTimestamp,
			&m.InReplyTo, &m.ReferencesHeader, &isPatch, &isReplied, &m.Flags, &hasBody,
		); err != nil {
			return nil, err
		}
		m.IsPatch = toBool(isPatch)
		m.IsReplied = toBool(isReplied)
		m.HasBodyPlain = toBool(hasBody)
		res = append(res, &m)
	}
	return res, rows.Err()
}
