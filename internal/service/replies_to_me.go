package service

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
)

// RepliesToMeSubtree represents one self-authored message together with all
// reply descendants triggered by at least one reply from another sender.
type RepliesToMeSubtree struct {
	Root             *database.Message
	RootCleanMsgID   string
	Messages         []*database.Message
	UnreadReplyCount int
	ReplyCount       int
	HasMyFollowUp    bool
	HasUnhydrated    bool
	LatestEpoch      int64
	LatestDate       string
}

// RepliesToMeResult captures the extracted "Replies to Me" virtual folder view
// shared across REST API handlers and MCP tools.
type RepliesToMeResult struct {
	Messages      []*database.Message
	Subtrees      []*RepliesToMeSubtree
	UnreadCount   int
	TotalCount    int
	IncludedDBIDs map[int64]struct{}
	HydratedByID  map[int64]bool
}

type repliesNode struct {
	key             string
	cand            *database.RepliesCandidate
	isSelf          bool
	tier            int
	hasLocalContent bool
}

// SelfAddressSet returns the lowercase email addresses belonging to the configured user.
func (s *MessageService) SelfAddressSet() map[string]struct{} {
	set := make(map[string]struct{})
	for _, addr := range s.SelfAddresses() {
		set[addr] = struct{}{}
	}
	return set
}

// SelfAddresses returns a deterministic, deduplicated, lowercase slice of email
// addresses belonging to the configured user (primary email first, followed by
// sorted aliases). Always returns a non-nil slice.
func (s *MessageService) SelfAddresses() []string {
	out := make([]string, 0)
	if s == nil || s.cfg == nil {
		return out
	}
	seen := make(map[string]struct{})
	id := s.cfg.UserIdentity()
	if p := strings.ToLower(strings.TrimSpace(id.PrimaryEmail)); p != "" {
		seen[p] = struct{}{}
		out = append(out, p)
	}
	aliases := make([]string, 0, len(id.Aliases))
	for _, alias := range id.Aliases {
		if clean := strings.ToLower(strings.TrimSpace(alias)); clean != "" {
			if _, ok := seen[clean]; !ok {
				seen[clean] = struct{}{}
				aliases = append(aliases, clean)
			}
		}
	}
	sort.Strings(aliases)
	out = append(out, aliases...)
	return out
}

func candidateDedupKey(m *database.Message) string {
	if clean := mailid.CleanMsgID(m.MessageID); clean != "" {
		return clean
	}
	return fmt.Sprintf("id-%d", m.ID)
}

func candidateTier(c *database.RepliesCandidate) int {
	if c.IsIMAP {
		return 3
	}
	if strings.EqualFold(c.Message.FolderName, constants.FolderSent) {
		return 1
	}
	return 2
}

func isCandidateSelf(c *database.RepliesCandidate, selfAddrs map[string]struct{}) bool {
	if strings.EqualFold(c.Message.FolderName, constants.FolderSent) {
		return true
	}
	if len(selfAddrs) == 0 {
		return false
	}
	addr := strings.ToLower(strings.TrimSpace(c.Message.FromAddr))
	_, ok := selfAddrs[addr]
	return ok
}

func deduplicateRepliesCandidates(candidates []*database.RepliesCandidate, selfAddrs map[string]struct{}) ([]string, map[string]*repliesNode) {
	orderedKeys := make([]string, 0, len(candidates))
	nodes := make(map[string]*repliesNode, len(candidates))

	for _, c := range candidates {
		if c == nil || c.Message == nil || c.Message.IsAIReview {
			continue
		}
		key := candidateDedupKey(c.Message)
		tier := candidateTier(c)
		hasContent := c.HasBodyPlain || c.Message.FilePath != ""
		selfFlag := isCandidateSelf(c, selfAddrs)

		existing, exists := nodes[key]
		if !exists {
			orderedKeys = append(orderedKeys, key)
			nodes[key] = &repliesNode{
				key:             key,
				cand:            c,
				isSelf:          selfFlag,
				tier:            tier,
				hasLocalContent: hasContent,
			}
			continue
		}

		// Preserve self-authorship evidence across all copies sharing this Message-ID.
		if selfFlag {
			existing.isSelf = true
		}

		replace := false
		switch {
		case tier > existing.tier:
			replace = true
		case tier == existing.tier && !existing.hasLocalContent && hasContent:
			replace = true
		case tier == existing.tier && existing.hasLocalContent == hasContent && c.Message.ID > existing.cand.Message.ID:
			replace = true
		}
		if replace {
			existing.cand = c
			existing.tier = tier
			existing.hasLocalContent = hasContent
		}
	}

	return orderedKeys, nodes
}

func buildRepliesGraph(orderedKeys []string, nodes map[string]*repliesNode) (map[string]string, map[string][]string) {
	repMsgMap := make(map[string]*database.Message, len(nodes))
	for key, node := range nodes {
		repMsgMap[key] = node.cand.Message
	}

	parentOf := make(map[string]string, len(nodes))
	children := make(map[string][]string)

	for _, key := range orderedKeys {
		msg := repMsgMap[key]
		pKey := database.FindParentID(msg, repMsgMap)
		if pKey == "" || pKey == key {
			continue
		}
		if _, ok := nodes[pKey]; !ok {
			continue
		}
		// Reject parent links that would introduce a cycle.
		isCycle := false
		for curr := pKey; curr != ""; curr = parentOf[curr] {
			if curr == key {
				isCycle = true
				break
			}
		}
		if isCycle {
			continue
		}
		parentOf[key] = pKey
		children[pKey] = append(children[pKey], key)
	}

	return parentOf, children
}

func extractIncludedNodes(
	orderedKeys []string,
	nodes map[string]*repliesNode,
	parentOf map[string]string,
	children map[string][]string,
) map[string]bool {
	included := make(map[string]bool)
	descendantsVisited := make(map[string]bool)

	var markDescendants func(k string)
	markDescendants = func(k string) {
		if descendantsVisited[k] {
			return
		}
		descendantsVisited[k] = true
		included[k] = true
		for _, ch := range children[k] {
			markDescendants(ch)
		}
	}

	for _, key := range orderedKeys {
		node := nodes[key]
		if node.isSelf {
			continue
		}
		parentKey := parentOf[key]
		if parentKey == "" {
			continue
		}
		parentNode := nodes[parentKey]
		if parentNode == nil || !parentNode.isSelf {
			continue
		}
		// Include only the replied-to self parent and descendants of the external reply,
		// so unreplied sibling messages under parentKey stay excluded.
		included[parentKey] = true
		markDescendants(key)
	}

	return included
}

func isCandidateHydrated(c *database.RepliesCandidate) bool {
	if c == nil || c.Message == nil {
		return false
	}
	if c.HasBodyPlain {
		return true
	}
	if c.Message.FilePath != "" {
		if _, err := os.Stat(c.Message.FilePath); err == nil {
			return true
		}
	}
	return false
}

func isReplyMessageInSubtree(m *database.Message, isRoot bool) bool {
	if isRoot || m == nil {
		return false
	}
	if !m.IsFromMe {
		return true
	}
	trimmedSubj := strings.ToLower(strings.TrimSpace(m.Subject))
	return strings.HasPrefix(trimmedSubj, "re:") || !m.IsPatch
}

func collectRepliesSubtree(
	rootKey string,
	children map[string][]string,
	included map[string]bool,
	msgByKey map[string]*database.Message,
	hydratedByID map[int64]bool,
) *RepliesToMeSubtree {
	rootMsg := msgByKey[rootKey]
	sub := &RepliesToMeSubtree{
		Root:           rootMsg,
		RootCleanMsgID: rootKey,
		Messages:       make([]*database.Message, 0),
	}

	visited := make(map[string]bool)
	var walk func(k string, isRoot bool)
	walk = func(k string, isRoot bool) {
		if visited[k] || !included[k] {
			return
		}
		visited[k] = true
		m := msgByKey[k]
		if m == nil {
			return
		}
		sub.Messages = append(sub.Messages, m)
		if m.EpochTimestamp > sub.LatestEpoch || (sub.LatestEpoch == 0 && sub.LatestDate == "") {
			sub.LatestEpoch = m.EpochTimestamp
			sub.LatestDate = m.Date
		}
		if !m.IsFromMe && !m.IsRead {
			sub.UnreadReplyCount++
		}
		if isReplyMessageInSubtree(m, isRoot) {
			sub.ReplyCount++
			if !hydratedByID[m.ID] {
				sub.HasUnhydrated = true
			}
		}
		if (isReplyMessageInSubtree(m, isRoot) && m.IsFromMe) || (!m.IsFromMe && m.IsReplied) {
			sub.HasMyFollowUp = true
		}
		for _, ch := range children[k] {
			walk(ch, false)
		}
	}

	walk(rootKey, true)
	return sub
}

// ComputeRepliesToMe computes all subtrees rooted at user-authored messages that
// have received at least one reply from another sender across eligible folders.
func (s *MessageService) ComputeRepliesToMe() (*RepliesToMeResult, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}

	empty := &RepliesToMeResult{
		Messages:      make([]*database.Message, 0),
		Subtrees:      make([]*RepliesToMeSubtree, 0),
		IncludedDBIDs: make(map[int64]struct{}),
		HydratedByID:  make(map[int64]bool),
	}

	candidates, err := s.db.ListMessagesForRepliesToMe()
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return empty, nil
	}

	orderedKeys, nodes := deduplicateRepliesCandidates(candidates, s.SelfAddressSet())
	if len(orderedKeys) == 0 {
		return empty, nil
	}

	parentOf, children := buildRepliesGraph(orderedKeys, nodes)
	included := extractIncludedNodes(orderedKeys, nodes, parentOf, children)
	if len(included) == 0 {
		return empty, nil
	}

	result := &RepliesToMeResult{
		Messages:      make([]*database.Message, 0, len(included)),
		Subtrees:      make([]*RepliesToMeSubtree, 0),
		IncludedDBIDs: make(map[int64]struct{}, len(included)),
		HydratedByID:  make(map[int64]bool, len(included)),
	}

	msgByKey := make(map[string]*database.Message, len(included))
	includedKeys := make([]string, 0, len(included))
	for _, key := range orderedKeys {
		if !included[key] {
			continue
		}
		node := nodes[key]
		msgCopy := *node.cand.Message
		msgCopy.IsFromMe = node.isSelf
		s.AttachTagInfo(&msgCopy)

		includedKeys = append(includedKeys, key)
		msgByKey[key] = &msgCopy
		result.Messages = append(result.Messages, &msgCopy)
		result.IncludedDBIDs[msgCopy.ID] = struct{}{}
		result.HydratedByID[msgCopy.ID] = isCandidateHydrated(node.cand)
		if !msgCopy.IsFromMe && !msgCopy.IsRead {
			result.UnreadCount++
		}
	}

	result.TotalCount = len(result.Messages)

	for _, key := range includedKeys {
		pKey := parentOf[key]
		if pKey != "" && included[pKey] {
			continue
		}
		sub := collectRepliesSubtree(key, children, included, msgByKey, result.HydratedByID)
		if len(sub.Messages) > 0 {
			result.Subtrees = append(result.Subtrees, sub)
		}
	}

	return result, nil
}

// ListFoldersWithVirtual returns the "Replies to Me" virtual folder followed by
// all SQLite folders with non-nil slices.
func (s *MessageService) ListFoldersWithVirtual() ([]*database.Folder, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}

	realFolders, err := s.db.ListFolders()
	if err != nil {
		return nil, err
	}

	replies, err := s.ComputeRepliesToMe()
	if err != nil {
		return nil, err
	}

	folders := make([]*database.Folder, 0, 1+len(realFolders))
	folders = append(folders, &database.Folder{
		ID:          constants.VirtualFolderIDRepliesToMe,
		Name:        constants.FolderRepliesToMe,
		IsIMAP:      false,
		IsVirtual:   true,
		UnreadCount: replies.UnreadCount,
		TotalCount:  replies.TotalCount,
	})
	folders = append(folders, realFolders...)
	return folders, nil
}

func sortFlatRepliesMessages(msgs []*database.Message, sortBy, sortOrder string) {
	isDesc := strings.ToLower(sortOrder) != "asc"
	if strings.EqualFold(sortBy, "tag") {
		database.SortMessagesByTagPriority(msgs, isDesc)
		return
	}

	sort.SliceStable(msgs, func(i, j int) bool {
		mI := msgs[i]
		mJ := msgs[j]
		var cmp int
		switch strings.ToLower(sortBy) {
		case "subject":
			sI := strings.ToLower(mI.Subject)
			sJ := strings.ToLower(mJ.Subject)
			cmp = strings.Compare(sI, sJ)
		case "from":
			fI := strings.ToLower(mI.FromName)
			if fI == "" {
				fI = strings.ToLower(mI.FromAddr)
			}
			fJ := strings.ToLower(mJ.FromName)
			if fJ == "" {
				fJ = strings.ToLower(mJ.FromAddr)
			}
			cmp = strings.Compare(fI, fJ)
		default: // "date"
			switch {
			case mI.EpochTimestamp < mJ.EpochTimestamp:
				cmp = -1
			case mI.EpochTimestamp > mJ.EpochTimestamp:
				cmp = 1
			}
		}
		if cmp == 0 {
			if mI.EpochTimestamp != mJ.EpochTimestamp {
				if isDesc {
					return mI.EpochTimestamp > mJ.EpochTimestamp
				}
				return mI.EpochTimestamp < mJ.EpochTimestamp
			}
			return mI.ID > mJ.ID
		}
		if isDesc {
			return cmp > 0
		}
		return cmp < 0
	})
}

func (s *MessageService) listRepliesToMeMessages(limit, offset int, sortBy, sortOrder string, threaded bool) ([]*database.Message, error) {
	res, err := s.ComputeRepliesToMe()
	if err != nil {
		return nil, err
	}
	if len(res.Messages) == 0 {
		return []*database.Message{}, nil
	}

	var ordered []*database.Message
	if threaded {
		ordered = database.ThreadMessages(res.Messages, sortBy, sortOrder)
	} else {
		ordered = make([]*database.Message, len(res.Messages))
		copy(ordered, res.Messages)
		sortFlatRepliesMessages(ordered, sortBy, sortOrder)
	}
	if ordered == nil {
		ordered = make([]*database.Message, 0)
	}

	if offset > 0 {
		if offset >= len(ordered) {
			return []*database.Message{}, nil
		}
		ordered = ordered[offset:]
	}
	if limit > 0 && limit < len(ordered) {
		ordered = ordered[:limit]
	}
	return ordered, nil
}
