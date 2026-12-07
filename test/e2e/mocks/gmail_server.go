package mocks

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"undined-go/internal/gmail"
)

// CapturedGmailSent records an outbound email delivered through MockGmailServer's messages.send endpoint.
type CapturedGmailSent struct {
	ID                 string
	ThreadID           string
	RequestedThreadID  string
	OriginalMessageID  string
	DeliveredMessageID string
	Raw                string
}

type mockAuthCodeEntry struct {
	Code                string
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
}

type mockGmailMessage struct {
	ID           string
	ThreadID     string
	LabelIDs     map[string]bool
	Raw          []byte
	HistoryID    string
	InternalDate string
	Seq          uint64
}

// MockGmailServer is a thread-safe in-memory mock Google OAuth2 + Gmail REST API v1 server for E2E tests.
type MockGmailServer struct {
	server *httptest.Server
	URL    string

	mu                   sync.Mutex
	clientID             string
	clientSecret         string
	email                string
	historyID            uint64
	nextMsgSeq           uint64
	nextLabelSeq         uint64
	nextThreadSeq        uint64
	nextAuthSeq          uint64
	nextTokenSeq         uint64
	labels               map[string]*gmail.Label
	labelNameToID        map[string]string
	messages             map[string]*mockGmailMessage
	msgOrder             []string
	history              []gmail.HistoryRecord
	authCodes            map[string]mockAuthCodeEntry
	validAccessTokens    map[string]bool
	validRefreshTokens   map[string]bool
	revokedTokens        []string
	sentMessages         []CapturedGmailSent
	forceInvalidGrant    bool
	forceHistoryExpired  bool
	rewriteSentMessageID bool
}

// NewMockGmailServer starts an httptest.Server emulating Google OAuth2 and Gmail REST API v1.
func NewMockGmailServer(clientID, clientSecret, email string) *MockGmailServer {
	if strings.TrimSpace(email) == "" {
		email = "dev@kernel.org"
	}
	m := &MockGmailServer{
		clientID:           clientID,
		clientSecret:       clientSecret,
		email:              email,
		historyID:          100,
		labels:             make(map[string]*gmail.Label),
		labelNameToID:      make(map[string]string),
		messages:           make(map[string]*mockGmailMessage),
		authCodes:          make(map[string]mockAuthCodeEntry),
		validAccessTokens:  make(map[string]bool),
		validRefreshTokens: make(map[string]bool),
	}

	for _, sys := range []string{"INBOX", "UNREAD", "SENT", "TRASH", "SPAM", "DRAFT"} {
		lbl := &gmail.Label{
			ID:   sys,
			Name: sys,
			Type: "system",
		}
		m.labels[sys] = lbl
		m.labelNameToID[strings.ToLower(sys)] = sys
	}

	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	m.URL = m.server.URL
	return m
}

// Close shuts down the mock HTTP server.
func (m *MockGmailServer) Close() {
	if m != nil && m.server != nil {
		m.server.Close()
	}
}

// Client returns an HTTP client configured for this test server.
func (m *MockGmailServer) Client() *http.Client {
	return m.server.Client()
}

// Endpoints returns the OAuth2 and Gmail profile endpoints targeting this mock server.
func (m *MockGmailServer) Endpoints() gmail.Endpoints {
	return gmail.Endpoints{
		AuthURL:    m.URL + "/oauth/auth",
		TokenURL:   m.URL + "/oauth/token",
		RevokeURL:  m.URL + "/oauth/revoke",
		ProfileURL: m.URL + "/gmail/v1/users/me/profile",
	}
}

// APIBaseURL returns the Gmail REST v1 base URL for gmail.Client.SetBaseURL.
func (m *MockGmailServer) APIBaseURL() string {
	return m.URL + "/gmail/v1"
}

// Email returns the mock account email address.
func (m *MockGmailServer) Email() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.email
}

// SeedValidToken registers pre-seeded OAuth tokens as active in the mock OAuth server.
func (m *MockGmailServer) SeedValidToken(accessToken, refreshToken string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if accessToken != "" {
		m.validAccessTokens[accessToken] = true
	}
	if refreshToken != "" {
		m.validRefreshTokens[refreshToken] = true
	}
}

// SetForceInvalidGrant toggles simulated invalid_grant failures on /oauth/token.
func (m *MockGmailServer) SetForceInvalidGrant(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forceInvalidGrant = v
}

// SetForceHistoryExpired toggles simulated HTTP 404 expiration on /users/me/history.
func (m *MockGmailServer) SetForceHistoryExpired(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forceHistoryExpired = v
}

// SetRewriteSentMessageID toggles simulated Gmail Message-ID rewriting on /users/me/messages/send.
func (m *MockGmailServer) SetRewriteSentMessageID(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rewriteSentMessageID = v
}

// EnsureUserLabel ensures a user label with name exists on the mock Gmail account and returns its ID.
func (m *MockGmailServer) EnsureUserLabel(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureLabelLocked(name, nil)
}

func (m *MockGmailServer) ensureLabelLocked(nameOrID string, color *gmail.LabelColor) string {
	trimmed := strings.TrimSpace(nameOrID)
	if trimmed == "" {
		return ""
	}
	if lbl, ok := m.labels[trimmed]; ok {
		return lbl.ID
	}
	if id, ok := m.labelNameToID[strings.ToLower(trimmed)]; ok {
		return id
	}
	m.nextLabelSeq++
	id := fmt.Sprintf("Label_%d", m.nextLabelSeq)
	lbl := &gmail.Label{
		ID:                    id,
		Name:                  trimmed,
		Type:                  "user",
		LabelListVisibility:   "labelShow",
		MessageListVisibility: "show",
		Color:                 color,
	}
	m.labels[id] = lbl
	m.labelNameToID[strings.ToLower(trimmed)] = id
	return id
}

// SeedMessage adds a raw RFC 5322 email with the specified label names/IDs and returns its Gmail message ID.
func (m *MockGmailServer) SeedMessage(rawRFC5322 []byte, labelNamesOrIDs []string, threadID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.nextMsgSeq++
	msgID := fmt.Sprintf("gmsg-%d", m.nextMsgSeq)
	if strings.TrimSpace(threadID) == "" {
		m.nextThreadSeq++
		threadID = fmt.Sprintf("gthread-%d", m.nextThreadSeq)
	}

	labelSet := make(map[string]bool, len(labelNamesOrIDs))
	labelSlice := make([]string, 0, len(labelNamesOrIDs))
	for _, rawLbl := range labelNamesOrIDs {
		lid := m.ensureLabelLocked(rawLbl, nil)
		if lid != "" && !labelSet[lid] {
			labelSet[lid] = true
			labelSlice = append(labelSlice, lid)
		}
	}
	sort.Strings(labelSlice)

	m.historyID++
	hid := strconv.FormatUint(m.historyID, 10)
	msg := &mockGmailMessage{
		ID:           msgID,
		ThreadID:     threadID,
		LabelIDs:     labelSet,
		Raw:          append([]byte(nil), rawRFC5322...),
		HistoryID:    hid,
		InternalDate: strconv.FormatInt(time.Now().UnixMilli(), 10),
		Seq:          m.nextMsgSeq,
	}
	m.messages[msgID] = msg
	m.msgOrder = append(m.msgOrder, msgID)

	m.history = append(m.history, gmail.HistoryRecord{
		ID: hid,
		MessagesAdded: []gmail.HistoryMessageEvent{
			{
				Message: gmail.MessageResource{
					ID:        msgID,
					ThreadID:  threadID,
					LabelIDs:  labelSlice,
					HistoryID: hid,
				},
			},
		},
	})
	return msgID
}

// AddMessageLabels adds label names or IDs to msgID and appends a LabelsAdded history event.
func (m *MockGmailServer) AddMessageLabels(msgID string, labelNamesOrIDs ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[msgID]
	if !ok {
		return
	}
	added := make([]string, 0, len(labelNamesOrIDs))
	for _, raw := range labelNamesOrIDs {
		lid := m.ensureLabelLocked(raw, nil)
		if lid != "" && !msg.LabelIDs[lid] {
			msg.LabelIDs[lid] = true
			added = append(added, lid)
		}
	}
	if len(added) == 0 {
		return
	}
	m.historyID++
	hid := strconv.FormatUint(m.historyID, 10)
	msg.HistoryID = hid
	m.history = append(m.history, gmail.HistoryRecord{
		ID: hid,
		LabelsAdded: []gmail.HistoryLabelEvent{
			{
				Message: gmail.MessageResource{
					ID:       msg.ID,
					ThreadID: msg.ThreadID,
					LabelIDs: sortedKeys(msg.LabelIDs),
				},
				LabelIDs: added,
			},
		},
	})
}

// RemoveMessageLabels removes label names or IDs from msgID and appends a LabelsRemoved history event.
func (m *MockGmailServer) RemoveMessageLabels(msgID string, labelNamesOrIDs ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[msgID]
	if !ok {
		return
	}
	removed := make([]string, 0, len(labelNamesOrIDs))
	for _, raw := range labelNamesOrIDs {
		lid := m.resolveExistingLabelIDLocked(raw)
		if lid != "" && msg.LabelIDs[lid] {
			delete(msg.LabelIDs, lid)
			removed = append(removed, lid)
		}
	}
	if len(removed) == 0 {
		return
	}
	m.historyID++
	hid := strconv.FormatUint(m.historyID, 10)
	msg.HistoryID = hid
	m.history = append(m.history, gmail.HistoryRecord{
		ID: hid,
		LabelsRemoved: []gmail.HistoryLabelEvent{
			{
				Message: gmail.MessageResource{
					ID:       msg.ID,
					ThreadID: msg.ThreadID,
					LabelIDs: sortedKeys(msg.LabelIDs),
				},
				LabelIDs: removed,
			},
		},
	})
}

func (m *MockGmailServer) resolveExistingLabelIDLocked(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if _, ok := m.labels[trimmed]; ok {
		return trimmed
	}
	if id, ok := m.labelNameToID[strings.ToLower(trimmed)]; ok {
		return id
	}
	return ""
}

// MessageLabels returns the sorted label names (or IDs) currently attached to msgID.
func (m *MockGmailServer) MessageLabels(msgID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[msgID]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(msg.LabelIDs))
	for lid := range msg.LabelIDs {
		if lbl, exists := m.labels[lid]; exists {
			out = append(out, lbl.Name)
		} else {
			out = append(out, lid)
		}
	}
	sort.Strings(out)
	return out
}

// IsTrashed reports whether msgID currently carries the TRASH label.
func (m *MockGmailServer) IsTrashed(msgID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[msgID]
	return ok && msg.LabelIDs["TRASH"]
}

// SentMessages returns a snapshot of all outbound messages captured by messages.send.
func (m *MockGmailServer) SentMessages() []CapturedGmailSent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CapturedGmailSent, len(m.sentMessages))
	copy(out, m.sentMessages)
	return out
}

// RevokedTokens returns a copy of all tokens sent to /oauth/revoke.
func (m *MockGmailServer) RevokedTokens() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.revokedTokens))
	copy(out, m.revokedTokens)
	return out
}

func (m *MockGmailServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/oauth/auth":
		m.handleOAuthAuthorize(w, r)
		return
	case "/oauth/token":
		m.handleOAuthToken(w, r)
		return
	case "/oauth/revoke":
		m.handleOAuthRevoke(w, r)
		return
	}

	if !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me") {
		http.NotFound(w, r)
		return
	}
	if !m.authorizeBearer(r) {
		writeGmailAPIError(w, http.StatusUnauthorized, "authError", "Invalid Credentials")
		return
	}

	subPath := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me")
	switch {
	case subPath == "/profile" && r.Method == http.MethodGet:
		m.handleGetProfile(w)
	case subPath == "/labels" && r.Method == http.MethodGet:
		m.handleListLabels(w)
	case subPath == "/labels" && r.Method == http.MethodPost:
		m.handleCreateLabel(w, r)
	case subPath == "/messages" && r.Method == http.MethodGet:
		m.handleListMessages(w, r)
	case subPath == "/messages/batchModify" && r.Method == http.MethodPost:
		m.handleBatchModify(w, r)
	case subPath == "/messages/send" && r.Method == http.MethodPost:
		m.handleSendMessage(w, r)
	case subPath == "/history" && r.Method == http.MethodGet:
		m.handleListHistory(w, r)
	case strings.HasPrefix(subPath, "/messages/"):
		m.handleMessageSubroute(w, r, strings.TrimPrefix(subPath, "/messages/"))
	default:
		http.NotFound(w, r)
	}
}

func (m *MockGmailServer) authorizeBearer(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return false
	}
	tok := strings.TrimSpace(auth[7:])
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.validAccessTokens[tok]
}

func (m *MockGmailServer) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	state := strings.TrimSpace(q.Get("state"))
	challenge := strings.TrimSpace(q.Get("code_challenge"))
	method := strings.TrimSpace(q.Get("code_challenge_method"))

	m.mu.Lock()
	expectedCID := m.clientID
	m.mu.Unlock()

	if expectedCID != "" && clientID != expectedCID {
		http.Error(w, "invalid client_id", http.StatusBadRequest)
		return
	}
	if redirectURI == "" || state == "" || challenge == "" || method != "S256" {
		http.Error(w, "invalid oauth request parameters", http.StatusBadRequest)
		return
	}

	m.mu.Lock()
	m.nextAuthSeq++
	code := fmt.Sprintf("mock-code-%d", m.nextAuthSeq)
	m.authCodes[code] = mockAuthCodeEntry{
		Code:                code,
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		CodeChallenge:       challenge,
		CodeChallengeMethod: method,
	}
	m.mu.Unlock()

	target := fmt.Sprintf("%s?code=%s&state=%s", redirectURI, url.QueryEscape(code), url.QueryEscape(state))
	http.Redirect(w, r, target, http.StatusFound)
}

func (m *MockGmailServer) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "malformed form")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.forceInvalidGrant {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Token has been expired or revoked.")
		return
	}

	if m.clientID != "" && r.FormValue("client_id") != m.clientID {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "client_id mismatch")
		return
	}
	if m.clientSecret != "" && r.FormValue("client_secret") != m.clientSecret {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "client_secret mismatch")
		return
	}

	grantType := r.FormValue("grant_type")
	switch grantType {
	case "authorization_code":
		code := r.FormValue("code")
		entry, ok := m.authCodes[code]
		if !ok {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown authorization code")
			return
		}
		delete(m.authCodes, code)
		if entry.RedirectURI != r.FormValue("redirect_uri") {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
			return
		}
		verifier := r.FormValue("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if gotChallenge != entry.CodeChallenge {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier mismatch")
			return
		}
		m.nextTokenSeq++
		atok := fmt.Sprintf("ya29.mock-access-%d", m.nextTokenSeq)
		rtok := fmt.Sprintf("1//mock-refresh-%d", m.nextTokenSeq)
		m.validAccessTokens[atok] = true
		m.validRefreshTokens[rtok] = true
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"access_token":  atok,
			"refresh_token": rtok,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         gmail.DefaultOAuthScope,
		})

	case "refresh_token":
		rtok := r.FormValue("refresh_token")
		if !m.validRefreshTokens[rtok] {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown refresh token")
			return
		}
		m.nextTokenSeq++
		atok := fmt.Sprintf("ya29.mock-refreshed-%d", m.nextTokenSeq)
		m.validAccessTokens[atok] = true
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"access_token": atok,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        gmail.DefaultOAuthScope,
		})

	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", grantType)
	}
}

func (m *MockGmailServer) handleOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err == nil {
		tok := strings.TrimSpace(r.PostForm.Get("token"))
		if tok == "" {
			tok = strings.TrimSpace(r.FormValue("token"))
		}
		m.mu.Lock()
		delete(m.validAccessTokens, tok)
		delete(m.validRefreshTokens, tok)
		m.revokedTokens = append(m.revokedTokens, tok)
		m.mu.Unlock()
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{})
}

func (m *MockGmailServer) handleGetProfile(w http.ResponseWriter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	writeJSONResponse(w, http.StatusOK, gmail.Profile{
		EmailAddress:  m.email,
		HistoryID:     strconv.FormatUint(m.historyID, 10),
		MessagesTotal: int64(len(m.messages)),
	})
}

func (m *MockGmailServer) handleListLabels(w http.ResponseWriter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]gmail.Label, 0, len(m.labels))
	for _, lbl := range m.labels {
		out = append(out, *lbl)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSONResponse(w, http.StatusOK, map[string]any{"labels": out})
}

func (m *MockGmailServer) handleCreateLabel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name                  string            `json:"name"`
		LabelListVisibility   string            `json:"labelListVisibility"`
		MessageListVisibility string            `json:"messageListVisibility"`
		Color                 *gmail.LabelColor `json:"color"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeGmailAPIError(w, http.StatusBadRequest, "invalid", "bad json")
		return
	}
	trimmed := strings.TrimSpace(req.Name)
	if trimmed == "" {
		writeGmailAPIError(w, http.StatusBadRequest, "invalid", "empty label name")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.labelNameToID[strings.ToLower(trimmed)]; exists {
		writeGmailAPIError(w, http.StatusConflict, "duplicate", "Label name exists")
		return
	}
	id := m.ensureLabelLocked(trimmed, req.Color)
	writeJSONResponse(w, http.StatusOK, m.labels[id])
}

func (m *MockGmailServer) handleListMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	requiredLabels := q["labelIds"]
	includeTrash := strings.EqualFold(q.Get("includeSpamTrash"), "true")
	maxResults := 500
	if mr := q.Get("maxResults"); mr != "" {
		if n, err := strconv.Atoi(mr); err == nil && n > 0 {
			maxResults = n
		}
	}
	offset := 0
	if pt := q.Get("pageToken"); pt != "" {
		if n, err := strconv.Atoi(pt); err == nil && n >= 0 {
			offset = n
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	matched := make([]gmail.MessageRef, 0)
	for i := len(m.msgOrder) - 1; i >= 0; i-- {
		msg := m.messages[m.msgOrder[i]]
		if msg == nil {
			continue
		}
		if !includeTrash && (msg.LabelIDs["TRASH"] || msg.LabelIDs["SPAM"]) {
			continue
		}
		allMatch := true
		for _, reqLbl := range requiredLabels {
			lid := m.resolveExistingLabelIDLocked(reqLbl)
			if lid == "" || !msg.LabelIDs[lid] {
				allMatch = false
				break
			}
		}
		if allMatch {
			matched = append(matched, gmail.MessageRef{ID: msg.ID, ThreadID: msg.ThreadID})
		}
	}

	if offset >= len(matched) {
		writeJSONResponse(w, http.StatusOK, gmail.ListMessagesResponse{Messages: []gmail.MessageRef{}})
		return
	}
	end := offset + maxResults
	nextToken := ""
	if end < len(matched) {
		nextToken = strconv.Itoa(end)
	} else {
		end = len(matched)
	}
	writeJSONResponse(w, http.StatusOK, gmail.ListMessagesResponse{
		Messages:           matched[offset:end],
		NextPageToken:      nextToken,
		ResultSizeEstimate: int64(len(matched)),
	})
}

func (m *MockGmailServer) handleMessageSubroute(w http.ResponseWriter, r *http.Request, tail string) {
	if strings.HasSuffix(tail, "/modify") && r.Method == http.MethodPost {
		msgID := strings.TrimSuffix(tail, "/modify")
		m.handleModifyMessage(w, r, msgID)
		return
	}
	if strings.HasSuffix(tail, "/trash") && r.Method == http.MethodPost {
		msgID := strings.TrimSuffix(tail, "/trash")
		m.handleTrashMessage(w, msgID)
		return
	}
	if !strings.Contains(tail, "/") && r.Method == http.MethodGet {
		m.handleGetMessage(w, r, tail)
		return
	}
	http.NotFound(w, r)
}

func (m *MockGmailServer) handleGetMessage(w http.ResponseWriter, r *http.Request, msgID string) {
	m.mu.Lock()
	msg, ok := m.messages[msgID]
	if !ok {
		m.mu.Unlock()
		writeGmailAPIError(w, http.StatusNotFound, "notFound", "Message not found")
		return
	}
	rawCopy := append([]byte(nil), msg.Raw...)
	labelsCopy := sortedKeys(msg.LabelIDs)
	tid := msg.ThreadID
	hid := msg.HistoryID
	idate := msg.InternalDate
	m.mu.Unlock()

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "raw" {
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"id":           msgID,
			"threadId":     tid,
			"labelIds":     labelsCopy,
			"historyId":    hid,
			"internalDate": idate,
			"sizeEstimate": len(rawCopy),
			"raw":          base64.RawURLEncoding.EncodeToString(rawCopy),
		})
		return
	}

	wanted := make(map[string]bool)
	for _, h := range r.URL.Query()["metadataHeaders"] {
		wanted[strings.ToLower(strings.TrimSpace(h))] = true
	}
	hdrs := extractMockHeaders(rawCopy, wanted)
	writeJSONResponse(w, http.StatusOK, gmail.MessageResource{
		ID:           msgID,
		ThreadID:     tid,
		LabelIDs:     labelsCopy,
		HistoryID:    hid,
		InternalDate: idate,
		SizeEstimate: int64(len(rawCopy)),
		Payload:      gmail.MessagePayload{Headers: hdrs},
	})
}

func (m *MockGmailServer) handleModifyMessage(w http.ResponseWriter, r *http.Request, msgID string) {
	var req struct {
		AddLabelIDs    []string `json:"addLabelIds"`
		RemoveLabelIDs []string `json:"removeLabelIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeGmailAPIError(w, http.StatusBadRequest, "invalid", "bad json")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[msgID]
	if !ok {
		writeGmailAPIError(w, http.StatusNotFound, "notFound", "Message not found")
		return
	}
	m.applyLabelModifyLocked(msg, req.AddLabelIDs, req.RemoveLabelIDs)
	writeJSONResponse(w, http.StatusOK, gmail.MessageResource{
		ID:        msg.ID,
		ThreadID:  msg.ThreadID,
		LabelIDs:  sortedKeys(msg.LabelIDs),
		HistoryID: msg.HistoryID,
	})
}

func (m *MockGmailServer) handleBatchModify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs            []string `json:"ids"`
		AddLabelIDs    []string `json:"addLabelIds"`
		RemoveLabelIDs []string `json:"removeLabelIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeGmailAPIError(w, http.StatusBadRequest, "invalid", "bad json")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range req.IDs {
		if msg, ok := m.messages[id]; ok {
			m.applyLabelModifyLocked(msg, req.AddLabelIDs, req.RemoveLabelIDs)
		}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{})
}

func (m *MockGmailServer) applyLabelModifyLocked(msg *mockGmailMessage, addIDs, removeIDs []string) {
	var added, removed []string
	for _, lid := range addIDs {
		if lid != "" && !msg.LabelIDs[lid] {
			msg.LabelIDs[lid] = true
			added = append(added, lid)
		}
	}
	for _, lid := range removeIDs {
		if lid != "" && msg.LabelIDs[lid] {
			delete(msg.LabelIDs, lid)
			removed = append(removed, lid)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return
	}
	m.historyID++
	hid := strconv.FormatUint(m.historyID, 10)
	msg.HistoryID = hid
	rec := gmail.HistoryRecord{ID: hid}
	if len(added) > 0 {
		rec.LabelsAdded = []gmail.HistoryLabelEvent{{
			Message:  gmail.MessageResource{ID: msg.ID, ThreadID: msg.ThreadID, LabelIDs: sortedKeys(msg.LabelIDs)},
			LabelIDs: added,
		}}
	}
	if len(removed) > 0 {
		rec.LabelsRemoved = []gmail.HistoryLabelEvent{{
			Message:  gmail.MessageResource{ID: msg.ID, ThreadID: msg.ThreadID, LabelIDs: sortedKeys(msg.LabelIDs)},
			LabelIDs: removed,
		}}
	}
	m.history = append(m.history, rec)
}

func (m *MockGmailServer) handleTrashMessage(w http.ResponseWriter, msgID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[msgID]
	if !ok {
		writeGmailAPIError(w, http.StatusNotFound, "notFound", "Message not found")
		return
	}
	msg.LabelIDs["TRASH"] = true
	delete(msg.LabelIDs, "INBOX")
	m.historyID++
	hid := strconv.FormatUint(m.historyID, 10)
	msg.HistoryID = hid
	m.history = append(m.history, gmail.HistoryRecord{
		ID: hid,
		MessagesDeleted: []gmail.HistoryMessageEvent{{
			Message: gmail.MessageResource{ID: msg.ID, ThreadID: msg.ThreadID, LabelIDs: sortedKeys(msg.LabelIDs)},
		}},
	})
	writeJSONResponse(w, http.StatusOK, gmail.MessageResource{
		ID:        msg.ID,
		ThreadID:  msg.ThreadID,
		LabelIDs:  sortedKeys(msg.LabelIDs),
		HistoryID: hid,
	})
}

func (m *MockGmailServer) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Raw      string `json:"raw"`
		ThreadID string `json:"threadId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeGmailAPIError(w, http.StatusBadRequest, "invalid", "bad json")
		return
	}
	rawBytes, err := base64.RawURLEncoding.DecodeString(req.Raw)
	if err != nil {
		rawBytes, err = base64.URLEncoding.DecodeString(req.Raw)
		if err != nil {
			writeGmailAPIError(w, http.StatusBadRequest, "invalid", "invalid base64url raw")
			return
		}
	}

	rawStr := string(rawBytes)
	origMsgID := extractSingleHeader(rawBytes, "Message-ID")

	m.mu.Lock()
	defer m.mu.Unlock()

	m.nextMsgSeq++
	id := fmt.Sprintf("gsent-%d", m.nextMsgSeq)
	tid := strings.TrimSpace(req.ThreadID)
	if tid == "" {
		m.nextThreadSeq++
		tid = fmt.Sprintf("gthread-%d", m.nextThreadSeq)
	}

	deliveredMsgID := origMsgID
	if m.rewriteSentMessageID {
		deliveredMsgID = fmt.Sprintf("<gmail-rewritten-%d@mail.gmail.com>", m.nextMsgSeq)
		rawStr = rewriteHeaderMessageID(rawStr, deliveredMsgID)
		rawBytes = []byte(rawStr)
	}

	m.historyID++
	hid := strconv.FormatUint(m.historyID, 10)
	labelSet := map[string]bool{"SENT": true}
	msg := &mockGmailMessage{
		ID:           id,
		ThreadID:     tid,
		LabelIDs:     labelSet,
		Raw:          rawBytes,
		HistoryID:    hid,
		InternalDate: strconv.FormatInt(time.Now().UnixMilli(), 10),
		Seq:          m.nextMsgSeq,
	}
	m.messages[id] = msg
	m.msgOrder = append(m.msgOrder, id)

	m.sentMessages = append(m.sentMessages, CapturedGmailSent{
		ID:                 id,
		ThreadID:           tid,
		RequestedThreadID:  req.ThreadID,
		OriginalMessageID:  origMsgID,
		DeliveredMessageID: deliveredMsgID,
		Raw:                rawStr,
	})

	writeJSONResponse(w, http.StatusOK, gmail.MessageResource{
		ID:        id,
		ThreadID:  tid,
		LabelIDs:  []string{"SENT"},
		HistoryID: hid,
		Payload: gmail.MessagePayload{
			Headers: extractMockHeaders(rawBytes, nil),
		},
	})
}

func (m *MockGmailServer) handleListHistory(w http.ResponseWriter, r *http.Request) {
	startStr := strings.TrimSpace(r.URL.Query().Get("startHistoryId"))
	startVal, err := strconv.ParseUint(startStr, 10, 64)
	if err != nil {
		writeGmailAPIError(w, http.StatusBadRequest, "invalid", "invalid startHistoryId")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.forceHistoryExpired {
		writeGmailAPIError(w, http.StatusNotFound, "notFound", "Start history id is too old")
		return
	}

	out := make([]gmail.HistoryRecord, 0)
	for _, rec := range m.history {
		recVal, err := strconv.ParseUint(rec.ID, 10, 64)
		if err != nil {
			continue
		}
		if recVal > startVal {
			out = append(out, rec)
		}
	}

	writeJSONResponse(w, http.StatusOK, gmail.ListHistoryResponse{
		History:   out,
		HistoryID: strconv.FormatUint(m.historyID, 10),
	})
}

func extractMockHeaders(raw []byte, wantedLower map[string]bool) []gmail.MessageHeader {
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	hdrSection := s
	if idx := strings.Index(s, "\n\n"); idx >= 0 {
		hdrSection = s[:idx]
	}
	lines := strings.Split(hdrSection, "\n")
	var unfolded []string
	for _, line := range lines {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') && len(unfolded) > 0 {
			unfolded[len(unfolded)-1] += " " + strings.TrimSpace(line)
			continue
		}
		unfolded = append(unfolded, line)
	}
	out := make([]gmail.MessageHeader, 0, len(unfolded))
	for _, line := range unfolded {
		name, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		val = strings.TrimSpace(val)
		if len(wantedLower) > 0 && !wantedLower[strings.ToLower(name)] {
			continue
		}
		out = append(out, gmail.MessageHeader{Name: name, Value: val})
	}
	return out
}

func extractSingleHeader(raw []byte, key string) string {
	if parsed, err := mail.ReadMessage(strings.NewReader(string(raw))); err == nil {
		if v := strings.TrimSpace(parsed.Header.Get(key)); v != "" {
			return v
		}
	}
	for _, h := range extractMockHeaders(raw, map[string]bool{strings.ToLower(key): true}) {
		return h.Value
	}
	return ""
}

func rewriteHeaderMessageID(raw, newMsgID string) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	sep := strings.Index(norm, "\n\n")
	if sep < 0 {
		return raw
	}
	hdrPart := norm[:sep]
	bodyPart := norm[sep:]
	lines := strings.Split(hdrPart, "\n")
	out := make([]string, 0, len(lines)+1)
	replaced := false
	for _, line := range lines {
		if strings.HasPrefix(strings.ToLower(line), "message-id:") {
			if !replaced {
				out = append(out, "Message-ID: "+newMsgID)
				replaced = true
			}
			continue
		}
		out = append(out, line)
	}
	if !replaced {
		out = append(out, "Message-ID: "+newMsgID)
	}
	return strings.ReplaceAll(strings.Join(out, "\n")+bodyPart, "\n", "\r\n")
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSONResponse(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func writeGmailAPIError(w http.ResponseWriter, status int, reason, message string) {
	writeJSONResponse(w, status, map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": message,
			"errors": []map[string]string{
				{"domain": "global", "reason": reason, "message": message},
			},
		},
	})
}
