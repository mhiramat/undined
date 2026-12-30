package database

import (
	"database/sql"
	"fmt"
	"strings"

	"undined-go/internal/constants"
)

// Folder represents a Maildir/IMAP/Gmail folder record in SQLite.
type Folder struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	LastSyncedUID  uint32 `json:"last_synced_uid"`
	SyncEnabled    bool   `json:"sync_enabled"`
	SyncProvider   string `json:"sync_provider,omitempty"`
	GmailLabelID   string `json:"gmail_label_id,omitempty"`
	GmailHistoryID string `json:"gmail_history_id,omitempty"`
	IsIMAP         bool   `json:"is_imap"`
	IsVirtual      bool   `json:"is_virtual,omitempty"`
	UnreadCount    int    `json:"unread_count"`
	TotalCount     int    `json:"total_count"`
}

const folderSelectColumns = `
	id, name, last_synced_uid, sync_enabled,
	COALESCE(sync_provider, ''), COALESCE(gmail_label_id, ''), COALESCE(gmail_history_id, '')
`

func scanFolderRow(row interface {
	Scan(dest ...any) error
}, extraDest ...any) (*Folder, error) {
	var f Folder
	var syncVal any
	dest := make([]any, 0, 7+len(extraDest))
	dest = append(dest,
		&f.ID, &f.Name, &f.LastSyncedUID, &syncVal,
		&f.SyncProvider, &f.GmailLabelID, &f.GmailHistoryID,
	)
	dest = append(dest, extraDest...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	f.SyncEnabled = toBool(syncVal)
	f.IsIMAP = !IsStandardFolder(f.Name)
	return &f, nil
}

// IsStandardFolder checks if the folder is one of the built-in system folders.
func IsStandardFolder(name string) bool {
	for _, sf := range constants.StandardFolders {
		if strings.EqualFold(sf, name) {
			return true
		}
	}
	return false
}

func toBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case int64:
		return val == 1
	case int:
		return val == 1
	case string:
		return val == "1" || strings.EqualFold(val, "true")
	default:
		return false
	}
}

// GetOrCreateFolder retrieves a folder by name or creates it if it does not exist.
func (d *Database) GetOrCreateFolder(name string, syncEnabled bool) (*Folder, error) {
	return d.GetOrCreateProviderFolder(name, "", syncEnabled)
}

func (d *Database) backfillFolderSyncProvider(f *Folder, provider string) error {
	if f == nil || provider == "" || f.SyncProvider == provider {
		return nil
	}
	if _, err := d.DB.Exec("UPDATE folders SET sync_provider = ? WHERE id = ?;", provider, f.ID); err != nil {
		return fmt.Errorf("update folder sync_provider for %q: %w", f.Name, err)
	}
	f.SyncProvider = provider
	d.MarkInProcessWrite()
	return nil
}

// GetOrCreateProviderFolder retrieves a folder by name or creates it with the given sync provider.
// If the folder already exists with a different sync_provider and provider is non-empty, it updates sync_provider.
func (d *Database) GetOrCreateProviderFolder(name, provider string, syncEnabled bool) (*Folder, error) {
	query := "SELECT " + folderSelectColumns + " FROM folders WHERE name = ?;"
	f, err := scanFolderRow(d.DB.QueryRow(query, name))
	if err == nil {
		if bfErr := d.backfillFolderSyncProvider(f, provider); bfErr != nil {
			return nil, bfErr
		}
		return f, nil
	}
	if err != sql.ErrNoRows {
		return nil, err
	}

	res, err := d.DB.Exec(
		"INSERT INTO folders (name, last_synced_uid, sync_enabled, sync_provider) VALUES (?, 0, ?, ?);",
		name, syncEnabled, provider,
	)
	if err != nil {
		// Retry select in case of concurrent insert.
		f2, err2 := scanFolderRow(d.DB.QueryRow(query, name))
		if err2 == nil {
			if bfErr := d.backfillFolderSyncProvider(f2, provider); bfErr != nil {
				return nil, bfErr
			}
			return f2, nil
		}
		return nil, err
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	d.MarkInProcessWrite()

	return &Folder{
		ID:            id,
		Name:          name,
		LastSyncedUID: 0,
		SyncEnabled:   syncEnabled,
		SyncProvider:  provider,
		IsIMAP:        !IsStandardFolder(name),
	}, nil
}

// GetFolderByID retrieves a folder by its database ID.
func (d *Database) GetFolderByID(id int64) (*Folder, error) {
	query := "SELECT " + folderSelectColumns + " FROM folders WHERE id = ?;"
	return scanFolderRow(d.DB.QueryRow(query, id))
}

// GetFolderByName retrieves a folder by name.
func (d *Database) GetFolderByName(name string) (*Folder, error) {
	query := "SELECT " + folderSelectColumns + " FROM folders WHERE name = ?;"
	return scanFolderRow(d.DB.QueryRow(query, name))
}

// ListFolders lists all folders with unread and total message counts.
func (d *Database) ListFolders() ([]*Folder, error) {
	query := `
	SELECT
		f.id,
		f.name,
		f.last_synced_uid,
		f.sync_enabled,
		COALESCE(f.sync_provider, ''),
		COALESCE(f.gmail_label_id, ''),
		COALESCE(f.gmail_history_id, ''),
		COUNT(m.id) AS total_count,
		COALESCE(SUM(CASE WHEN m.is_read = 0 THEN 1 ELSE 0 END), 0) AS unread_count
	FROM folders f
	LEFT JOIN messages m ON f.id = m.folder_id
	GROUP BY f.id, f.name, f.last_synced_uid, f.sync_enabled, f.sync_provider, f.gmail_label_id, f.gmail_history_id
	ORDER BY f.id ASC;
	`
	rows, err := d.DB.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to query folders: %w", err)
	}
	defer rows.Close()

	folders := make([]*Folder, 0)
	for rows.Next() {
		var totalCount, unreadCount int
		f, err := scanFolderRow(rows, &totalCount, &unreadCount)
		if err != nil {
			return nil, err
		}
		f.TotalCount = totalCount
		f.UnreadCount = unreadCount
		folders = append(folders, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return folders, nil
}

// UpdateFolderLastSyncedUID updates the highest IMAP UID seen for this folder.
func (d *Database) UpdateFolderLastSyncedUID(folderID int64, uid uint32) error {
	_, err := d.DB.Exec(
		"UPDATE folders SET last_synced_uid = MAX(last_synced_uid, ?) WHERE id = ?;",
		uid, folderID,
	)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// ResetFolderLastSyncedUID unconditionally resets last_synced_uid to 0 for a folder (e.g. when the mailbox on the server is completely emptied).
func (d *Database) ResetFolderLastSyncedUID(folderID int64) error {
	_, err := d.DB.Exec(
		"UPDATE folders SET last_synced_uid = 0 WHERE id = ?;",
		folderID,
	)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// UpdateFolderGmailMeta updates non-empty Gmail label ID and history ID metadata on a folder.
func (d *Database) UpdateFolderGmailMeta(folderID int64, labelID, historyID string) error {
	if labelID == "" && historyID == "" {
		return nil
	}
	_, err := d.DB.Exec(`
		UPDATE folders
		SET gmail_label_id = CASE WHEN ? != '' THEN ? ELSE COALESCE(gmail_label_id, '') END,
		    gmail_history_id = CASE WHEN ? != '' THEN ? ELSE COALESCE(gmail_history_id, '') END
		WHERE id = ?;
	`, labelID, labelID, historyID, historyID, folderID)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}

// UpdateFolderGmailHistoryID updates the Gmail history ID checkpoint for a folder.
func (d *Database) UpdateFolderGmailHistoryID(folderID int64, historyID string) error {
	_, err := d.DB.Exec(
		"UPDATE folders SET gmail_history_id = ? WHERE id = ?;",
		historyID, folderID,
	)
	if err == nil {
		d.MarkInProcessWrite()
	}
	return err
}
