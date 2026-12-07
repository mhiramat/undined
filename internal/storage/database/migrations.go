package database

import (
	"database/sql"
	"fmt"
	"log"
	"strings"

	"undined-go/internal/constants"
	"undined-go/internal/mailid"
)

type columnMigration struct {
	name string
	ddl  string
}

func ensureTableColumns(db *sql.DB, tableName string, migrations []columnMigration) error {
	var count int
	err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?;",
		tableName,
	).Scan(&count)
	if err != nil {
		return fmt.Errorf("failed to check %s table: %w", tableName, err)
	}
	if count == 0 {
		return nil
	}

	cols, err := getTableColumns(db, tableName)
	if err != nil {
		return fmt.Errorf("failed to get %s table columns: %w", tableName, err)
	}

	for _, col := range migrations {
		if _, exists := cols[col.name]; !exists {
			if _, err := db.Exec(col.ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
				return fmt.Errorf("migration failed for %s.%s: %w", tableName, col.name, err)
			}
		}
	}
	return nil
}

// initDB runs safe schema migrations, creates tables and indexes, and seeds standard folders.
func initDB(db *sql.DB) error {
	// 1. Safe Migration Ordering: Inspect existing tables and add missing columns BEFORE SchemaSQL
	if err := ensureTableColumns(db, "folders", []columnMigration{
		{name: "sync_provider", ddl: "ALTER TABLE folders ADD COLUMN sync_provider TEXT DEFAULT '';"},
		{name: "gmail_label_id", ddl: "ALTER TABLE folders ADD COLUMN gmail_label_id TEXT DEFAULT '';"},
		{name: "gmail_history_id", ddl: "ALTER TABLE folders ADD COLUMN gmail_history_id TEXT DEFAULT '';"},
	}); err != nil {
		return err
	}

	if err := ensureTableColumns(db, "messages", []columnMigration{
		{name: "imap_uid", ddl: "ALTER TABLE messages ADD COLUMN imap_uid INTEGER;"},
		{name: "gmail_msg_id", ddl: "ALTER TABLE messages ADD COLUMN gmail_msg_id TEXT DEFAULT '';"},
		{name: "gmail_thread_id", ddl: "ALTER TABLE messages ADD COLUMN gmail_thread_id TEXT DEFAULT '';"},
		{name: "flags", ddl: "ALTER TABLE messages ADD COLUMN flags TEXT DEFAULT '';"},
		{name: "review_commit_id", ddl: "ALTER TABLE messages ADD COLUMN review_commit_id TEXT;"},
		{name: "has_notes", ddl: "ALTER TABLE messages ADD COLUMN has_notes BOOLEAN DEFAULT 0;"},
		{name: "is_replied", ddl: "ALTER TABLE messages ADD COLUMN is_replied BOOLEAN DEFAULT 0;"},
	}); err != nil {
		return err
	}

	if err := ensureTableColumns(db, "imap_sync_queue", []columnMigration{
		{name: "gmail_msg_id", ddl: "ALTER TABLE imap_sync_queue ADD COLUMN gmail_msg_id TEXT DEFAULT '';"},
	}); err != nil {
		return err
	}

	var msgTableCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='messages';").Scan(&msgTableCount); err != nil {
		return fmt.Errorf("failed to check messages table: %w", err)
	}
	if msgTableCount > 0 {
		// 2. Check for legacy single-column UNIQUE(message_id) constraint
		hasLegacyUnique, err := hasSingleColumnUniqueMsgID(db)
		if err != nil {
			return fmt.Errorf("failed to inspect unique constraints: %w", err)
		}

		if hasLegacyUnique {
			if err := migrateToCompositeUnique(db); err != nil {
				return fmt.Errorf("failed to migrate to composite unique constraint: %w", err)
			}
		}
	}

	// 3. Execute SchemaSQL (creates tables, indexes, FTS5 virtual table, triggers)
	if _, err := db.Exec(SchemaSQL); err != nil {
		return fmt.Errorf("failed to execute schema SQL: %w", err)
	}

	// Ensure messages_fts is synchronized if legacy or existing messages exist
	_, _ = db.Exec("INSERT INTO messages_fts(messages_fts) VALUES('rebuild');")

	// 4. Seed standard mailboxes
	for _, folderName := range constants.StandardFolders {
		_, err := db.Exec(
			"INSERT OR IGNORE INTO folders (name, last_synced_uid, sync_enabled) VALUES (?, 0, ?);",
			folderName,
			folderName != constants.FolderDrafts && folderName != constants.FolderTrash && folderName != constants.FolderAIReviews,
		)
		if err != nil {
			return fmt.Errorf("failed to seed folder %s: %w", folderName, err)
		}
	}

	// 5. Migrate deprecated Outbox to TODO if present
	var outboxID, todoID sql.NullInt64
	_ = db.QueryRow("SELECT id FROM folders WHERE name = ?;", constants.FolderOutbox).Scan(&outboxID)
	_ = db.QueryRow("SELECT id FROM folders WHERE name = ?;", constants.FolderTODO).Scan(&todoID)
	if outboxID.Valid && todoID.Valid {
		_, _ = db.Exec("UPDATE messages SET folder_id = ? WHERE folder_id = ?;", todoID.Int64, outboxID.Int64)
		_, _ = db.Exec("DELETE FROM folders WHERE id = ?;", outboxID.Int64)
	} else if outboxID.Valid && !todoID.Valid {
		_, _ = db.Exec("UPDATE folders SET name = ? WHERE id = ?;", constants.FolderTODO, outboxID.Int64)
	}

	// 6. Seed known_addresses from existing messages if table is empty
	var addrCount int
	_ = db.QueryRow("SELECT COUNT(*) FROM known_addresses;").Scan(&addrCount)
	if addrCount == 0 {
		if err := seedKnownAddresses(db); err != nil {
			log.Printf("[database] migration failed to seed known addresses: %v", err)
		}
	}

	// 7. Migrate legacy comments erroneously saved as 'submitted' to 'draft'
	_, _ = db.Exec("UPDATE patch_comments SET state = 'draft' WHERE state = 'submitted';")

	// 8. Clean up completed patch series drafts and reconcile tag indices
	if err := cleanupCompletedPatchSeriesDrafts(db); err != nil {
		log.Printf("[database] warning: failed to clean up completed patch series drafts: %v", err)
	}
	if err := reconcileCrossFolderTags(db); err != nil {
		log.Printf("[database] warning: failed to reconcile cross-folder tags: %v", err)
	}
	if err := syncAllEmailTagsFromFlags(db); err != nil {
		log.Printf("[database] warning: failed to sync email_tags table: %v", err)
	}

	return nil
}

func reconcileCrossFolderTags(db *sql.DB) error {
	rows, err := db.Query(`
		SELECT m.id, m.message_id, COALESCE(m.flags, '')
		FROM messages m
		JOIN folders f ON m.folder_id = f.id
		WHERE m.message_id IS NOT NULL
		  AND m.message_id != ''
		  AND f.name NOT IN (?, ?);
	`, constants.FolderDrafts, constants.FolderAIReviews)
	if err != nil {
		return err
	}

	type msgRow struct {
		id      int64
		cleanID string
		flags   string
	}
	var allRows []msgRow
	tagsByMsgID := make(map[string][]string)
	seenByMsgID := make(map[string]map[string]bool)

	for rows.Next() {
		var id int64
		var rawMid, flags string
		if err := rows.Scan(&id, &rawMid, &flags); err != nil {
			continue
		}
		cleanID := mailid.CleanMsgID(rawMid)
		if cleanID == "" {
			continue
		}
		allRows = append(allRows, msgRow{id: id, cleanID: cleanID, flags: flags})
		for _, tok := range strings.Fields(flags) {
			if !isStandardSystemFlagToken(tok) {
				lower := strings.ToLower(tok)
				if seenByMsgID[cleanID] == nil {
					seenByMsgID[cleanID] = make(map[string]bool)
				}
				if !seenByMsgID[cleanID][lower] {
					seenByMsgID[cleanID][lower] = true
					tagsByMsgID[cleanID] = append(tagsByMsgID[cleanID], tok)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close() // Safe to ignore close error when returning prior iteration error.
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	type flagUpdate struct {
		id    int64
		flags string
	}
	var updates []flagUpdate
	for _, r := range allRows {
		sharedTags := tagsByMsgID[r.cleanID]
		if len(sharedTags) == 0 {
			continue
		}
		curTokens := strings.Fields(r.flags)
		hasLower := make(map[string]bool, len(curTokens))
		for _, t := range curTokens {
			hasLower[strings.ToLower(t)] = true
		}
		changed := false
		for _, st := range sharedTags {
			if !hasLower[strings.ToLower(st)] {
				curTokens = append(curTokens, st)
				changed = true
			}
		}
		if changed {
			updates = append(updates, flagUpdate{id: r.id, flags: strings.Join(curTokens, " ")})
		}
	}

	if len(updates) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare("UPDATE messages SET flags = ? WHERE id = ?;")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.Exec(u.flags, u.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// IsStandardSystemFlagToken reports whether tok is a standard IMAP or Maildir
// system flag token (e.g. \Seen, Seen, S, R, D, F, P, T, or combinations thereof).
func IsStandardSystemFlagToken(tok string) bool {
	return isStandardSystemFlagToken(tok)
}

func isStandardSystemFlagToken(tok string) bool {
	switch strings.ToLower(tok) {
	case `\seen`, "seen", `\answered`, "answered", `\flagged`, "flagged",
		`\deleted`, "deleted", `\draft`, "draft", `\recent`, "recent":
		return true
	}
	if tok == "" {
		return true
	}
	for _, r := range tok {
		switch r {
		case 'D', 'F', 'P', 'R', 'S', 'T':
		default:
			return false
		}
	}
	return true
}

func cleanupCompletedPatchSeriesDrafts(db *sql.DB) error {
	_, err := db.Exec(`
		DELETE FROM patch_series_drafts
		WHERE status = ?
		   OR (
				EXISTS (
					SELECT 1 FROM patch_series_items i
					WHERE i.series_id = patch_series_drafts.series_id
				)
				AND NOT EXISTS (
					SELECT 1 FROM patch_series_items i
					WHERE i.series_id = patch_series_drafts.series_id
					  AND i.status != ?
				)
		   );
	`, SeriesStatusSent, SeriesItemStatusSent)
	return err
}

func seedKnownAddresses(db *sql.DB) error {
	rows, err := db.Query("SELECT to_addr, cc_addr FROM messages WHERE (to_addr IS NOT NULL AND to_addr != '') OR (cc_addr IS NOT NULL AND cc_addr != '');")
	if err != nil {
		return err
	}
	defer rows.Close()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
	INSERT INTO known_addresses (name, address, frequency, last_seen)
	VALUES (?, ?, 1, CURRENT_TIMESTAMP)
	ON CONFLICT(address) DO UPDATE SET
		frequency = known_addresses.frequency + 1,
		last_seen = CURRENT_TIMESTAMP,
		name = CASE WHEN excluded.name != '' THEN excluded.name ELSE known_addresses.name END;
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for rows.Next() {
		var toAddr, ccAddr sql.NullString
		if err := rows.Scan(&toAddr, &ccAddr); err != nil {
			continue
		}
		addrs := mailid.ExtractAddresses(toAddr.String, ccAddr.String)
		for _, a := range addrs {
			_, _ = stmt.Exec(a.Name, a.Address)
		}
	}

	return tx.Commit()
}

func getTableColumns(db *sql.DB, tableName string) (map[string]struct{}, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s);", tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dfltValue *string
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return nil, err
		}
		cols[name] = struct{}{}
	}
	return cols, nil
}

func hasSingleColumnUniqueMsgID(db *sql.DB) (bool, error) {
	rows, err := db.Query("PRAGMA index_list('messages');")
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var seq int
		var name string
		var unique int
		var origin, partial string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			return false, err
		}
		if unique == 1 {
			infoRows, err := db.Query(fmt.Sprintf("PRAGMA index_info('%s');", name))
			if err != nil {
				continue
			}
			var indexedCols []string
			for infoRows.Next() {
				var seqno, cid int
				var colName string
				if err := infoRows.Scan(&seqno, &cid, &colName); err == nil {
					indexedCols = append(indexedCols, colName)
				}
			}
			infoRows.Close()

			if len(indexedCols) == 1 && indexedCols[0] == "message_id" {
				return true, nil
			}
		}
	}
	return false, nil
}

func migrateToCompositeUnique(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmts := []string{
		"PRAGMA foreign_keys = OFF;",
		`CREATE TABLE messages_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id TEXT NOT NULL,
			folder_id INTEGER NOT NULL REFERENCES folders(id),
			imap_uid INTEGER,
			gmail_msg_id TEXT DEFAULT '',
			gmail_thread_id TEXT DEFAULT '',
			file_path TEXT NOT NULL,
			subject TEXT,
			from_name TEXT,
			from_addr TEXT,
			to_addr TEXT,
			cc_addr TEXT,
			date TEXT,
			epoch_timestamp INTEGER,
			in_reply_to TEXT,
			references_header TEXT,
			body_plain TEXT,
			is_patch BOOLEAN DEFAULT 0,
			is_read BOOLEAN DEFAULT 0,
			is_replied BOOLEAN DEFAULT 0,
			has_notes BOOLEAN DEFAULT 0,
			flags TEXT DEFAULT '',
			review_commit_id TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(folder_id, message_id)
		);`,
		`INSERT INTO messages_new (
			id, message_id, folder_id, imap_uid, gmail_msg_id, gmail_thread_id, file_path, subject, from_name, from_addr,
			to_addr, cc_addr, date, epoch_timestamp, in_reply_to, references_header,
			body_plain, is_patch, is_read, is_replied, has_notes, flags, review_commit_id, created_at
		)
		SELECT
			id, message_id, folder_id, imap_uid, COALESCE(gmail_msg_id, ''), COALESCE(gmail_thread_id, ''), file_path, subject, from_name, from_addr,
			to_addr, cc_addr, date, epoch_timestamp, in_reply_to, references_header,
			body_plain, is_patch, is_read, is_replied, has_notes, flags, review_commit_id, created_at
		FROM messages;`,
		"DROP TRIGGER IF EXISTS messages_ai;",
		"DROP TRIGGER IF EXISTS messages_ad;",
		"DROP TRIGGER IF EXISTS messages_au;",
		"DROP TABLE messages;",
		"ALTER TABLE messages_new RENAME TO messages;",
		"PRAGMA foreign_keys = ON;",
	}

	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("failed executing %s: %w", stmt, err)
		}
	}

	return tx.Commit()
}
