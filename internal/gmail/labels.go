package gmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/storage/database"
)

// MailboxMapping describes a resolved mapping between a local Undine mailbox folder
// and its corresponding Gmail label ID and display name.
type MailboxMapping struct {
	LocalFolder    string
	GmailLabel     string
	GmailLabelID   string
	GmailLabelType string
	FolderID       int64
}

// LabelRegistry coordinates bidirectional Gmail mailbox-folder and color-tag label
// mappings across in-memory caches, SQLite persistence, and the Gmail REST API.
type LabelRegistry struct {
	client         *Client
	db             *database.Database
	tagLabelPrefix string
	tags           map[string]config.TagDefinition

	opMu sync.Mutex // serializes remote label sync/create operations
	mu   sync.RWMutex

	syncedOnce         bool
	syncLabelConfigs   []config.GmailLabelMapping
	mailboxByFolder    map[string]MailboxMapping
	mailboxByLabelID   map[string]MailboxMapping
	mailboxOrder       []string
	tagKeyToLabelID    map[string]string
	labelIDToTagKey    map[string]string
	tagKeyToLabelName  map[string]string
	tagKeyLowerToCanon map[string]string
	tagNameLowerToKeys map[string][]string
}

// NewLabelRegistry constructs a LabelRegistry and loads any persisted tag-label mappings from db.
func NewLabelRegistry(client *Client, db *database.Database, cfg *config.Config) (*LabelRegistry, error) {
	prefix := constants.DefaultGmailTagLabelPrefix
	var syncEntries []string
	var rawTags map[string]config.TagDefinition

	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.Gmail.TagLabelPrefix); trimmed != "" {
			prefix = trimmed
		}
		syncEntries = cfg.Gmail.SyncLabels
		rawTags = cfg.Tags
	}
	if rawTags == nil {
		rawTags = config.DefaultTags()
	}

	parsedMailboxes, err := config.ParseGmailSyncLabels(syncEntries)
	if err != nil {
		return nil, fmt.Errorf("parse gmail sync labels: %w", err)
	}

	tagsCopy := make(map[string]config.TagDefinition, len(rawTags))
	tagKeyLower := make(map[string]string, len(rawTags))
	tagNameLower := make(map[string][]string, len(rawTags))
	for k, v := range rawTags {
		canon := strings.TrimSpace(k)
		if canon == "" {
			continue
		}
		tagsCopy[canon] = v
		tagKeyLower[strings.ToLower(canon)] = canon
		if disp := strings.TrimSpace(v.Tag); disp != "" {
			lowerDisp := strings.ToLower(disp)
			tagNameLower[lowerDisp] = append(tagNameLower[lowerDisp], canon)
		}
	}
	for disp, keys := range tagNameLower {
		sortTagKeysByPriority(keys)
		tagNameLower[disp] = keys
	}

	reg := &LabelRegistry{
		client:             client,
		db:                 db,
		tagLabelPrefix:     prefix,
		tags:               tagsCopy,
		syncLabelConfigs:   parsedMailboxes,
		mailboxByFolder:    make(map[string]MailboxMapping, len(parsedMailboxes)),
		mailboxByLabelID:   make(map[string]MailboxMapping, len(parsedMailboxes)),
		mailboxOrder:       make([]string, 0, len(parsedMailboxes)),
		tagKeyToLabelID:    make(map[string]string),
		labelIDToTagKey:    make(map[string]string),
		tagKeyToLabelName:  make(map[string]string),
		tagKeyLowerToCanon: tagKeyLower,
		tagNameLowerToKeys: tagNameLower,
	}

	for _, m := range parsedMailboxes {
		lowerFolder := strings.ToLower(m.LocalFolder)
		reg.mailboxByFolder[lowerFolder] = MailboxMapping{
			LocalFolder: m.LocalFolder,
			GmailLabel:  m.GmailLabel,
		}
		reg.mailboxOrder = append(reg.mailboxOrder, lowerFolder)
	}

	if db != nil {
		persisted, err := db.ListGmailTagLabels()
		if err != nil {
			return nil, fmt.Errorf("load persisted gmail tag labels: %w", err)
		}
		for _, item := range persisted {
			canonKey := strings.TrimSpace(item.TagKey)
			if mapped, ok := reg.tagKeyLowerToCanon[strings.ToLower(canonKey)]; ok {
				canonKey = mapped
			}
			if canonKey == "" || strings.TrimSpace(item.GmailLabelID) == "" {
				continue
			}
			reg.tagKeyToLabelID[canonKey] = item.GmailLabelID
			reg.labelIDToTagKey[item.GmailLabelID] = canonKey
			reg.tagKeyToLabelName[canonKey] = item.GmailLabelName
		}
	}

	return reg, nil
}

// SyncLabels fetches all Gmail labels and reconciles both mailbox mappings and color-tag mappings.
func (r *LabelRegistry) SyncLabels(ctx context.Context) error {
	if r == nil {
		return fmt.Errorf("gmail label registry is nil")
	}
	if r.client == nil {
		return fmt.Errorf("gmail client is nil")
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	labels, err := r.client.ListLabels(ctx)
	if err != nil {
		return err
	}
	return r.reconcileAllLocked(labels)
}

// SyncMailboxMappings fetches Gmail labels and resolves configured sync_labels to Gmail label IDs,
// persisting gmail_label_id on matching SQLite folder records.
func (r *LabelRegistry) SyncMailboxMappings(ctx context.Context) error {
	if r == nil {
		return fmt.Errorf("gmail label registry is nil")
	}
	if r.client == nil {
		return fmt.Errorf("gmail client is nil")
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	labels, err := r.client.ListLabels(ctx)
	if err != nil {
		return err
	}
	return r.reconcileMailboxesLocked(labels)
}

func (r *LabelRegistry) reconcileAllLocked(labels []Label) error {
	if err := r.reconcileMailboxesLocked(labels); err != nil {
		return err
	}
	return r.reconcileTagLabelsLocked(labels)
}

func (r *LabelRegistry) reconcileMailboxesLocked(labels []Label) error {
	r.mu.RLock()
	configs := append([]config.GmailLabelMapping(nil), r.syncLabelConfigs...)
	r.mu.RUnlock()

	resolved := make([]MailboxMapping, 0, len(configs))
	for _, cfgMap := range configs {
		mm := MailboxMapping{
			LocalFolder: cfgMap.LocalFolder,
			GmailLabel:  cfgMap.GmailLabel,
		}
		if matched, ok := matchRemoteMailboxLabel(labels, cfgMap.GmailLabel); ok {
			mm.GmailLabelID = matched.ID
			mm.GmailLabelType = matched.Type
			if matched.Name != "" {
				mm.GmailLabel = matched.Name
			}
		}

		if r.db != nil && mm.GmailLabelID != "" {
			folder, err := r.db.GetOrCreateProviderFolder(mm.LocalFolder, constants.SyncProviderGmail, true)
			if err != nil {
				return fmt.Errorf("resolve folder %q for gmail label %q: %w", mm.LocalFolder, mm.GmailLabel, err)
			}
			mm.FolderID = folder.ID
			canUpdate := folder.SyncProvider == "" || strings.EqualFold(folder.SyncProvider, constants.SyncProviderGmail)
			if canUpdate && folder.GmailLabelID != mm.GmailLabelID {
				if err := r.db.UpdateFolderGmailMeta(folder.ID, mm.GmailLabelID, ""); err != nil {
					return fmt.Errorf("persist gmail_label_id for folder %q: %w", mm.LocalFolder, err)
				}
			}
		}
		resolved = append(resolved, mm)
	}

	r.mu.Lock()
	r.mailboxByFolder = make(map[string]MailboxMapping, len(resolved))
	r.mailboxByLabelID = make(map[string]MailboxMapping, len(resolved))
	r.mailboxOrder = make([]string, 0, len(resolved))
	for _, mm := range resolved {
		lowerFolder := strings.ToLower(mm.LocalFolder)
		r.mailboxByFolder[lowerFolder] = mm
		r.mailboxOrder = append(r.mailboxOrder, lowerFolder)
		if mm.GmailLabelID != "" {
			r.mailboxByLabelID[mm.GmailLabelID] = mm
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *LabelRegistry) reconcileTagLabelsLocked(labels []Label) error {
	r.mu.RLock()
	sortedKeys := make([]string, 0, len(r.tags))
	for k := range r.tags {
		sortedKeys = append(sortedKeys, k)
	}
	sortTagKeysByPriority(sortedKeys)
	prefix := r.tagLabelPrefix
	tagsSnapshot := make(map[string]config.TagDefinition, len(r.tags))
	for k, v := range r.tags {
		tagsSnapshot[k] = v
	}
	r.mu.RUnlock()

	newTagToID := make(map[string]string)
	newIDToTag := make(map[string]string)
	newTagToName := make(map[string]string)

	for _, tagKey := range sortedKeys {
		def := tagsSnapshot[tagKey]
		disp := strings.TrimSpace(def.Tag)
		if disp == "" {
			continue
		}
		wantName := prefix + disp
		matched, ok := matchRemoteUserTagLabel(labels, wantName)
		if !ok {
			continue
		}
		newTagToID[tagKey] = matched.ID
		newIDToTag[matched.ID] = tagKey
		newTagToName[tagKey] = matched.Name

		if r.db != nil {
			if err := r.db.UpsertGmailTagLabel(tagKey, matched.ID, matched.Name); err != nil {
				return fmt.Errorf("persist gmail tag label %q -> %q: %w", tagKey, matched.ID, err)
			}
		}
	}

	r.mu.Lock()
	r.tagKeyToLabelID = newTagToID
	r.labelIDToTagKey = newIDToTag
	r.tagKeyToLabelName = newTagToName
	r.syncedOnce = true
	r.mu.Unlock()
	return nil
}

// EnsureLabelIDForTag resolves or creates the remote Gmail user label for tagKey (or display name).
func (r *LabelRegistry) EnsureLabelIDForTag(ctx context.Context, tagKey string) (string, error) {
	if r == nil {
		return "", fmt.Errorf("gmail label registry is nil")
	}
	if r.client == nil {
		return "", fmt.Errorf("gmail client is nil")
	}

	canonKey, tagDef, ok := r.resolveConfiguredTag(tagKey)
	if !ok {
		return "", fmt.Errorf("unknown gmail tag %q", tagKey)
	}
	disp := strings.TrimSpace(tagDef.Tag)
	if disp == "" {
		return "", fmt.Errorf("gmail tag %q has empty display name", canonKey)
	}

	if id, found := r.cachedTagLabelID(canonKey); found {
		return id, nil
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	if id, found := r.cachedTagLabelID(canonKey); found {
		return id, nil
	}

	// Refresh remote labels once before attempting creation.
	labels, err := r.client.ListLabels(ctx)
	if err != nil {
		return "", err
	}
	if err := r.reconcileAllLocked(labels); err != nil {
		return "", err
	}
	if id, found := r.cachedTagLabelID(canonKey); found {
		return id, nil
	}

	labelName := r.tagLabelPrefix + disp
	created, createErr := r.client.CreateLabel(ctx, labelName, tagDef.Color)
	if createErr != nil {
		if isHTTPConflictError(createErr) {
			refreshed, listErr := r.client.ListLabels(ctx)
			if listErr != nil {
				return "", listErr
			}
			if recErr := r.reconcileAllLocked(refreshed); recErr != nil {
				return "", recErr
			}
			if id, found := r.cachedTagLabelID(canonKey); found {
				return id, nil
			}
		}
		return "", createErr
	}
	if created == nil || strings.TrimSpace(created.ID) == "" {
		return "", fmt.Errorf("gmail create label for %q returned empty label id", labelName)
	}

	storedName := strings.TrimSpace(created.Name)
	if storedName == "" {
		storedName = labelName
	}
	if r.db != nil {
		if err := r.db.UpsertGmailTagLabel(canonKey, created.ID, storedName); err != nil {
			return "", fmt.Errorf("persist created gmail tag label %q: %w", canonKey, err)
		}
	}

	r.mu.Lock()
	if oldID, hadOld := r.tagKeyToLabelID[canonKey]; hadOld && oldID != created.ID {
		delete(r.labelIDToTagKey, oldID)
	}
	r.tagKeyToLabelID[canonKey] = created.ID
	r.labelIDToTagKey[created.ID] = canonKey
	r.tagKeyToLabelName[canonKey] = storedName
	r.mu.Unlock()

	return created.ID, nil
}

// LabelsToState converts Gmail message label IDs into read state and sorted canonical Undine tag keys.
func (r *LabelRegistry) LabelsToState(labelIDs []string) (isRead bool, tagKeys []string) {
	isRead = true
	tagKeys = make([]string, 0)
	if len(labelIDs) == 0 {
		return isRead, tagKeys
	}

	if r == nil {
		for _, id := range labelIDs {
			if strings.EqualFold(id, "UNREAD") {
				isRead = false
			}
		}
		return isRead, tagKeys
	}

	func() {
		r.mu.RLock()
		defer r.mu.RUnlock()
		seen := make(map[string]struct{})
		for _, id := range labelIDs {
			if strings.EqualFold(id, "UNREAD") {
				isRead = false
				continue
			}
			if tagKey, ok := r.labelIDToTagKey[id]; ok {
				lower := strings.ToLower(tagKey)
				if _, dup := seen[lower]; !dup {
					seen[lower] = struct{}{}
					tagKeys = append(tagKeys, tagKey)
				}
			}
		}
	}()

	sortTagKeysByPriority(tagKeys)
	return isRead, tagKeys
}

// TagChangesToLabelIDs converts local Undine tag additions and removals into Gmail label IDs,
// auto-creating missing labels for addTags and ignoring uncreated labels for removeTags.
func (r *LabelRegistry) TagChangesToLabelIDs(ctx context.Context, addTags, removeTags []string) (addLabelIDs, removeLabelIDs []string, err error) {
	if r == nil {
		return nil, nil, fmt.Errorf("gmail label registry is nil")
	}

	addLabelIDs = make([]string, 0, len(addTags))
	removeLabelIDs = make([]string, 0, len(removeTags))
	seenAdd := make(map[string]struct{}, len(addTags))
	seenRemove := make(map[string]struct{}, len(removeTags))

	for _, tag := range addTags {
		trimmed := strings.TrimSpace(tag)
		if trimmed == "" {
			continue
		}
		labelID, ensureErr := r.EnsureLabelIDForTag(ctx, trimmed)
		if ensureErr != nil {
			return nil, nil, ensureErr
		}
		if _, dup := seenAdd[labelID]; !dup {
			seenAdd[labelID] = struct{}{}
			addLabelIDs = append(addLabelIDs, labelID)
		}
	}

	for _, tag := range removeTags {
		canonKey, _, ok := r.resolveConfiguredTag(tag)
		if !ok {
			continue
		}
		labelID, found := r.cachedTagLabelID(canonKey)
		if !found && !r.hasSyncedOnce() && r.client != nil {
			if syncErr := r.SyncLabels(ctx); syncErr != nil {
				return nil, nil, syncErr
			}
			labelID, found = r.cachedTagLabelID(canonKey)
		}
		if !found || labelID == "" {
			continue
		}
		if _, dup := seenRemove[labelID]; !dup {
			seenRemove[labelID] = struct{}{}
			removeLabelIDs = append(removeLabelIDs, labelID)
		}
	}

	return addLabelIDs, removeLabelIDs, nil
}

// MailboxMappings returns a snapshot of all configured Gmail mailbox mappings in config order.
func (r *LabelRegistry) MailboxMappings() []MailboxMapping {
	if r == nil {
		return []MailboxMapping{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]MailboxMapping, 0, len(r.mailboxOrder))
	for _, key := range r.mailboxOrder {
		if mm, ok := r.mailboxByFolder[key]; ok {
			out = append(out, mm)
		}
	}
	return out
}

// MailboxByLocalFolder looks up a configured mailbox mapping by local Undine folder name.
func (r *LabelRegistry) MailboxByLocalFolder(localFolder string) (MailboxMapping, bool) {
	if r == nil {
		return MailboxMapping{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	mm, ok := r.mailboxByFolder[strings.ToLower(strings.TrimSpace(localFolder))]
	return mm, ok
}

// MailboxByLabelID looks up a resolved mailbox mapping by remote Gmail label ID.
func (r *LabelRegistry) MailboxByLabelID(labelID string) (MailboxMapping, bool) {
	if r == nil {
		return MailboxMapping{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	mm, ok := r.mailboxByLabelID[strings.TrimSpace(labelID)]
	return mm, ok
}

// TagLabelID returns the cached Gmail label ID for tagKey (or display name), if known.
func (r *LabelRegistry) TagLabelID(tagKey string) (string, bool) {
	if r == nil {
		return "", false
	}
	canonKey, _, ok := r.resolveConfiguredTag(tagKey)
	if !ok {
		return "", false
	}
	return r.cachedTagLabelID(canonKey)
}

// TagKeyForLabelID returns the canonical Undine tag key associated with a Gmail label ID, if known.
func (r *LabelRegistry) TagKeyForLabelID(labelID string) (string, bool) {
	if r == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(labelID)
	if trimmed == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	tagKey, ok := r.labelIDToTagKey[trimmed]
	return tagKey, ok && tagKey != ""
}

func (r *LabelRegistry) cachedTagLabelID(canonKey string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.tagKeyToLabelID[canonKey]
	return id, ok && id != ""
}

func (r *LabelRegistry) hasSyncedOnce() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.syncedOnce
}

func (r *LabelRegistry) resolveConfiguredTag(raw string) (string, config.TagDefinition, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || r == nil {
		return "", config.TagDefinition{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if def, ok := r.tags[trimmed]; ok {
		return trimmed, def, true
	}
	lower := strings.ToLower(trimmed)
	if canon, ok := r.tagKeyLowerToCanon[lower]; ok {
		return canon, r.tags[canon], true
	}
	if keys := r.tagNameLowerToKeys[lower]; len(keys) > 0 {
		canon := keys[0]
		return canon, r.tags[canon], true
	}
	return "", config.TagDefinition{}, false
}

func matchRemoteMailboxLabel(labels []Label, target string) (Label, bool) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return Label{}, false
	}
	// Pass 1: exact ID or Name match.
	for _, lbl := range labels {
		if lbl.ID == trimmed || lbl.Name == trimmed {
			return lbl, true
		}
	}
	// Pass 2: case-insensitive match for system labels (ID or Name) and user labels (Name).
	for _, lbl := range labels {
		if strings.EqualFold(lbl.Type, "system") {
			if strings.EqualFold(lbl.ID, trimmed) || strings.EqualFold(lbl.Name, trimmed) {
				return lbl, true
			}
			continue
		}
		if strings.EqualFold(lbl.Name, trimmed) {
			return lbl, true
		}
	}
	return Label{}, false
}

func matchRemoteUserTagLabel(labels []Label, targetName string) (Label, bool) {
	for _, lbl := range labels {
		if strings.EqualFold(lbl.Type, "system") {
			continue
		}
		if lbl.Name == targetName {
			return lbl, true
		}
	}
	for _, lbl := range labels {
		if strings.EqualFold(lbl.Type, "system") {
			continue
		}
		if strings.EqualFold(lbl.Name, targetName) {
			return lbl, true
		}
	}
	return Label{}, false
}

func isHTTPConflictError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

func sortTagKeysByPriority(keys []string) {
	sort.SliceStable(keys, func(i, j int) bool {
		ri := config.TagPriorityRank(keys[i])
		rj := config.TagPriorityRank(keys[j])
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(keys[i]) < strings.ToLower(keys[j])
	})
}
