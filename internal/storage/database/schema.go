// Package database manages SQLite storage, safe migrations, and FTS5 indexing.
package database

const SchemaSQL = `
CREATE TABLE IF NOT EXISTS folders (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT UNIQUE NOT NULL,
    last_synced_uid INTEGER DEFAULT 0,
    sync_enabled BOOLEAN DEFAULT 1,
    sync_provider TEXT DEFAULT '',
    gmail_label_id TEXT DEFAULT '',
    gmail_history_id TEXT DEFAULT ''
);

CREATE TABLE IF NOT EXISTS messages (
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
);

CREATE TABLE IF NOT EXISTS review_commits (
    message_id TEXT PRIMARY KEY,
    commit_id TEXT NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS patch_comments (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id TEXT NOT NULL,
    message_db_id INTEGER REFERENCES messages(id) ON DELETE CASCADE,
    file_path TEXT NOT NULL,
    line_no INTEGER NOT NULL,
    side TEXT DEFAULT 'new',
    text TEXT NOT NULL,
    state TEXT DEFAULT 'draft',
    author TEXT DEFAULT 'user',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS known_addresses (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL DEFAULT '',
    address TEXT UNIQUE NOT NULL COLLATE NOCASE,
    frequency INTEGER NOT NULL DEFAULT 1,
    last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS patch_series_drafts (
    series_id       TEXT PRIMARY KEY,
    series_key      TEXT NOT NULL,
    branch          TEXT DEFAULT '',
    version         INTEGER DEFAULT 1,
    base_commit     TEXT DEFAULT '',
    to_addrs        TEXT NOT NULL,
    cc_addrs        TEXT NOT NULL,
    in_reply_to     TEXT DEFAULT '',
    status          TEXT NOT NULL,
    send_delay_sec  INTEGER DEFAULT 2,
    created_at      DATETIME NOT NULL,
    updated_at      DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS patch_series_items (
    series_id       TEXT NOT NULL REFERENCES patch_series_drafts(series_id) ON DELETE CASCADE,
    seq_index       INTEGER NOT NULL,
    is_cover_letter INTEGER NOT NULL DEFAULT 0,
    draft_msg_id    TEXT NOT NULL,
    rfc_message_id  TEXT NOT NULL,
    subject         TEXT NOT NULL,
    commit_sha      TEXT DEFAULT '',
    extra_to        TEXT DEFAULT '[]',
    extra_cc        TEXT DEFAULT '[]',
    status          TEXT NOT NULL,
    error_message   TEXT DEFAULT '',
    sent_at         DATETIME,
    PRIMARY KEY (series_id, seq_index)
);

CREATE TABLE IF NOT EXISTS email_tags (
    email_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    tag TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (email_id, tag)
);

CREATE TABLE IF NOT EXISTS imap_sync_queue (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    email_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    folder_id INTEGER NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
    folder_name TEXT NOT NULL,
    imap_uid INTEGER NOT NULL,
    gmail_msg_id TEXT DEFAULT '',
    add_tags TEXT NOT NULL DEFAULT '',
    remove_tags TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS gmail_tag_labels (
    tag_key TEXT PRIMARY KEY,
    gmail_label_id TEXT NOT NULL,
    gmail_label_name TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_messages_in_reply_to ON messages(in_reply_to);
CREATE INDEX IF NOT EXISTS idx_messages_folder ON messages(folder_id);
CREATE INDEX IF NOT EXISTS idx_messages_epoch ON messages(epoch_timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_msgid ON messages(message_id);
CREATE INDEX IF NOT EXISTS idx_messages_folder_msgid ON messages(folder_id, message_id);
CREATE INDEX IF NOT EXISTS idx_messages_imap_uid ON messages(folder_id, imap_uid);
CREATE INDEX IF NOT EXISTS idx_messages_gmail_id ON messages(folder_id, gmail_msg_id);
CREATE INDEX IF NOT EXISTS idx_messages_flags ON messages(flags);
CREATE INDEX IF NOT EXISTS idx_messages_is_replied ON messages(is_replied);
CREATE INDEX IF NOT EXISTS idx_messages_review_commit_id ON messages(review_commit_id);
CREATE INDEX IF NOT EXISTS idx_messages_has_notes ON messages(has_notes);

CREATE INDEX IF NOT EXISTS idx_patch_comments_msgid ON patch_comments(message_id);
CREATE INDEX IF NOT EXISTS idx_patch_comments_msg_db_id ON patch_comments(message_db_id);
CREATE INDEX IF NOT EXISTS idx_patch_comments_state ON patch_comments(state);
CREATE INDEX IF NOT EXISTS idx_patch_comments_file_line ON patch_comments(message_id, file_path, line_no);

CREATE INDEX IF NOT EXISTS idx_known_addresses_address ON known_addresses(address);
CREATE INDEX IF NOT EXISTS idx_known_addresses_name ON known_addresses(name);
CREATE INDEX IF NOT EXISTS idx_known_addresses_freq ON known_addresses(frequency DESC, last_seen DESC);

CREATE INDEX IF NOT EXISTS idx_patch_series_drafts_key ON patch_series_drafts(series_key);
CREATE INDEX IF NOT EXISTS idx_patch_series_drafts_status ON patch_series_drafts(status);
CREATE INDEX IF NOT EXISTS idx_patch_series_items_draft_msg_id ON patch_series_items(draft_msg_id);
CREATE INDEX IF NOT EXISTS idx_patch_series_items_rfc_msgid ON patch_series_items(rfc_message_id);

CREATE INDEX IF NOT EXISTS idx_email_tags_tag ON email_tags(tag, email_id);
CREATE INDEX IF NOT EXISTS idx_imap_sync_queue_status ON imap_sync_queue(status, id);
CREATE INDEX IF NOT EXISTS idx_gmail_tag_labels_id ON gmail_tag_labels(gmail_label_id);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    message_id UNINDEXED,
    subject,
    from_addr,
    body_plain,
    content='messages',
    content_rowid='id'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, message_id, subject, from_addr, body_plain)
  VALUES (new.id, new.message_id, new.subject, new.from_addr, new.body_plain);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, message_id, subject, from_addr, body_plain)
  VALUES('delete', old.id, old.message_id, old.subject, old.from_addr, old.body_plain);
END;

CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, message_id, subject, from_addr, body_plain)
  VALUES('delete', old.id, old.message_id, old.subject, old.from_addr, old.body_plain);
  INSERT INTO messages_fts(rowid, message_id, subject, from_addr, body_plain)
  VALUES (new.id, new.message_id, new.subject, new.from_addr, new.body_plain);
END;
`
