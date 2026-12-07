package mailstore

import (
	"database/sql"
	"log"
	"os"
	"strings"

	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/parser"
)

// ReconcileOnStartup runs startup consistency checks that coordinate Maildir files,
// patch parsing, and SQLite state. Errors in individual passes are logged as warnings
// and collected so earlier passes do not block subsequent reconciliation steps.
func (s *Store) ReconcileOnStartup() error {
	if s == nil || s.DB == nil || s.DB.DB == nil {
		return nil
	}

	var firstErr error
	recordErr := func(step string, err error) {
		if err == nil {
			return
		}
		log.Printf("[mailstore] warning: failed to %s: %v", step, err)
		if firstErr == nil {
			firstErr = err
		}
	}

	recordErr("reconcile sent replies", s.reconcileSentReplies())
	recordErr("sanitize local folder messages", s.sanitizeLocalFolderMessages())
	recordErr("reconcile base-commit patches", s.reconcileBaseCommitPatches())
	recordErr("sync email_tags table", s.DB.SyncAllEmailTagsFromFlags())
	return firstErr
}

func (s *Store) reconcileBaseCommitPatches() error {
	rows, err := s.DB.DB.Query(`
		SELECT m.id, m.body_plain
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.is_patch = 0
		  AND f.name != ?
		  AND m.body_plain IS NOT NULL
		  AND (m.body_plain LIKE '%base-commit:%' OR m.body_plain LIKE '%prerequisite-patch-id:%' OR m.body_plain LIKE '%change-id:%')
		  AND (m.body_plain LIKE '%diff --git %' OR m.body_plain LIKE '%--- a/%');
	`, constants.FolderAIReviews)
	if err != nil {
		return err
	}
	defer rows.Close()

	var patchIDs []int64
	for rows.Next() {
		var id int64
		var bodyPlain string
		if err := rows.Scan(&id, &bodyPlain); err != nil {
			return err
		}
		if parser.DetectPatch(bodyPlain) {
			patchIDs = append(patchIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(patchIDs) == 0 {
		return nil
	}

	tx, err := s.DB.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare("UPDATE messages SET is_patch = 1 WHERE id = ?;")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, id := range patchIDs {
		if _, err := stmt.Exec(id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.DB.MarkInProcessWrite()
	return nil
}

func (s *Store) collectRepliedMessageIDs() (map[string]bool, error) {
	sentRows, err := s.DB.DB.Query(`
		SELECT m.in_reply_to
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE f.name = ? AND m.in_reply_to IS NOT NULL AND m.in_reply_to != '';
	`, constants.FolderSent)
	if err != nil {
		return nil, err
	}
	defer sentRows.Close()

	repliedMsgIDs := make(map[string]bool)
	for sentRows.Next() {
		var inReplyTo sql.NullString
		if err := sentRows.Scan(&inReplyTo); err != nil {
			return nil, err
		}
		if inReplyTo.String != "" {
			for _, id := range mailid.ExtractMsgIDs(inReplyTo.String) {
				if id != "" {
					repliedMsgIDs[id] = true
				}
			}
		}
	}
	if err := sentRows.Err(); err != nil {
		return nil, err
	}
	if err := sentRows.Close(); err != nil {
		return nil, err
	}
	return repliedMsgIDs, nil
}

func (s *Store) reconcileSentReplies() error {
	repliedMsgIDs, err := s.collectRepliedMessageIDs()
	if err != nil || len(repliedMsgIDs) == 0 {
		return err
	}

	msgRows, err := s.DB.DB.Query(`
		SELECT m.id, m.message_id, m.imap_uid, COALESCE(m.gmail_msg_id, ''), m.file_path, m.is_replied, m.flags
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE f.name NOT IN (?, ?);
	`, constants.FolderDrafts, constants.FolderSent)
	if err != nil {
		return err
	}
	defer msgRows.Close()

	type replyUpdate struct {
		id       int64
		filePath string
		flags    string
	}
	var updates []replyUpdate
	mdStore := s.Maildir
	if mdStore == nil {
		mdStore = maildir.NewMaildirStore("")
	}

	for msgRows.Next() {
		var id int64
		var msgID, gmailMsgID string
		var uid sql.NullInt64
		var filePath, flags sql.NullString
		var isReplied bool
		if err := msgRows.Scan(&id, &msgID, &uid, &gmailMsgID, &filePath, &isReplied, &flags); err != nil {
			return err
		}

		cleanID := mailid.CleanMsgID(msgID)
		if cleanID == "" || !repliedMsgIDs[cleanID] {
			continue
		}

		curPath := filePath.String
		newPath := curPath
		if curPath != "" && isMaildirFilePath(curPath) && !maildir.IsReplied(curPath) {
			updatedPath, flagErr := mdStore.AddFlag(curPath, constants.FlagReplied)
			if flagErr != nil {
				log.Printf("[mailstore] warning: failed to add R flag to %s: %v", curPath, flagErr)
			} else if updatedPath != "" {
				newPath = updatedPath
			}
		}

		newFlags := ensureRepliedFlagToken(flags.String, uid.Valid || gmailMsgID != "")
		if !isReplied || newPath != curPath || newFlags != flags.String {
			updates = append(updates, replyUpdate{
				id:       id,
				filePath: newPath,
				flags:    newFlags,
			})
		}
	}
	if err := msgRows.Err(); err != nil {
		return err
	}
	if err := msgRows.Close(); err != nil {
		return err
	}

	if len(updates) == 0 {
		return nil
	}

	tx, err := s.DB.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare("UPDATE messages SET is_replied = 1, file_path = ?, flags = ? WHERE id = ?;")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.Exec(u.filePath, u.flags, u.id); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.DB.MarkInProcessWrite()
	log.Printf("[mailstore] reconciled replied state on %d message(s) from Sent history", len(updates))
	return nil
}

func sanitizeLocalMessageFlags(currentFlags, filePath string) string {
	mdFlags := maildir.ExtractFlags(filePath)
	var out []string
	if mdFlags != "" {
		out = append(out, mdFlags)
	}
	for _, tok := range strings.Fields(currentFlags) {
		if !database.IsStandardSystemFlagToken(tok) {
			out = append(out, tok)
		}
	}
	return strings.Join(out, " ")
}

type localMsgSanitizeUpdate struct {
	id        int64
	isRead    int
	isReplied int
	flags     string
}

func (s *Store) collectLocalFolderUpdates() ([]localMsgSanitizeUpdate, error) {
	rows, err := s.DB.DB.Query(`
		SELECT m.id, m.imap_uid, COALESCE(m.gmail_msg_id, ''), COALESCE(m.gmail_thread_id, ''), m.file_path, m.is_read, m.is_replied, m.flags
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE f.name IN (?, ?, ?, ?, ?, ?, ?);
	`,
		constants.FolderB4Imports,
		constants.FolderDrafts,
		constants.FolderTODO,
		constants.FolderSent,
		constants.FolderAIReviews,
		constants.FolderTrash,
		constants.FolderOutbox,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var updates []localMsgSanitizeUpdate
	for rows.Next() {
		var id int64
		var uid sql.NullInt64
		var gmailMsgID, gmailThreadID string
		var filePath, flags sql.NullString
		var curRead, curReplied bool
		if err := rows.Scan(&id, &uid, &gmailMsgID, &gmailThreadID, &filePath, &curRead, &curReplied, &flags); err != nil {
			return nil, err
		}

		curFlags := flags.String
		hadIMAPUID := uid.Valid
		hadGmailMeta := gmailMsgID != "" || gmailThreadID != ""

		expectedRead := curRead
		expectedReplied := curReplied
		expectedFlags := curFlags

		if filePath.String != "" && (hadIMAPUID || hadGmailMeta || isMaildirFilePath(filePath.String)) {
			expectedRead = maildir.IsRead(filePath.String)
			expectedReplied = maildir.IsReplied(filePath.String)
			expectedFlags = sanitizeLocalMessageFlags(curFlags, filePath.String)
		}

		if hadIMAPUID || hadGmailMeta || expectedRead != curRead || expectedReplied != curReplied || expectedFlags != curFlags {
			readInt := 0
			if expectedRead {
				readInt = 1
			}
			repliedInt := 0
			if expectedReplied {
				repliedInt = 1
			}
			updates = append(updates, localMsgSanitizeUpdate{
				id:        id,
				isRead:    readInt,
				isReplied: repliedInt,
				flags:     expectedFlags,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return updates, nil
}

func (s *Store) collectStaleRemoteFileIDs() ([]int64, error) {
	remoteRows, err := s.DB.DB.Query(`
		SELECT m.id, m.file_path
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE f.name NOT IN (?, ?, ?, ?, ?, ?, ?)
		  AND (m.imap_uid IS NOT NULL OR COALESCE(m.gmail_msg_id, '') != '')
		  AND m.file_path != '';
	`,
		constants.FolderB4Imports,
		constants.FolderDrafts,
		constants.FolderTODO,
		constants.FolderSent,
		constants.FolderAIReviews,
		constants.FolderTrash,
		constants.FolderOutbox,
	)
	if err != nil {
		return nil, err
	}
	defer remoteRows.Close()

	var staleFileIDs []int64
	for remoteRows.Next() {
		var id int64
		var fp string
		if err := remoteRows.Scan(&id, &fp); err != nil {
			return nil, err
		}
		if fp != "" {
			if _, statErr := os.Stat(fp); os.IsNotExist(statErr) {
				staleFileIDs = append(staleFileIDs, id)
			}
		}
	}
	if err := remoteRows.Err(); err != nil {
		return nil, err
	}
	if err := remoteRows.Close(); err != nil {
		return nil, err
	}
	return staleFileIDs, nil
}

func (s *Store) sanitizeLocalFolderMessages() error {
	updates, err := s.collectLocalFolderUpdates()
	if err != nil {
		return err
	}
	staleFileIDs, err := s.collectStaleRemoteFileIDs()
	if err != nil {
		return err
	}

	if len(updates) == 0 && len(staleFileIDs) == 0 {
		return nil
	}

	tx, err := s.DB.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if len(updates) > 0 {
		stmt, err := tx.Prepare("UPDATE messages SET imap_uid = NULL, gmail_msg_id = '', gmail_thread_id = '', is_read = ?, is_replied = ?, flags = ? WHERE id = ?;")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, u := range updates {
			if _, err := stmt.Exec(u.isRead, u.isReplied, u.flags, u.id); err != nil {
				return err
			}
		}
	}

	for _, id := range staleFileIDs {
		if _, err := tx.Exec("UPDATE messages SET file_path = '' WHERE id = ?;", id); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.DB.MarkInProcessWrite()
	log.Printf("[mailstore] sanitized %d local folder message(s) and %d stale remote file path(s)", len(updates), len(staleFileIDs))
	return nil
}
