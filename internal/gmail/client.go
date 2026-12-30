package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/mailid"
)

const (
	// DefaultAPIBaseURL is the base URL for Gmail REST API v1 requests.
	DefaultAPIBaseURL = "https://gmail.googleapis.com/gmail/v1"

	maxGmailErrorBodyBytes = 64 * 1024        // 64 KiB JSON error cap
	maxGmailJSONBodyBytes  = 8 * 1024 * 1024  // 8 MiB JSON metadata cap
	maxGmailRawBodyBytes   = 64 * 1024 * 1024 // 64 MiB raw RFC 5322 message cap

	maxBatchModifyIDs = 1000
	defaultMaxRetries = 4
	defaultBaseDelay  = 500 * time.Millisecond
	defaultMaxDelay   = 16 * time.Second
)

var (
	// ErrHistoryExpired is returned when Gmail reports HTTP 404 for history.list,
	// indicating the startHistoryId is too old and a full resync is required.
	ErrHistoryExpired = errors.New("gmail history id expired")

	// ErrMessageNotFound is returned when Gmail reports HTTP 404 for a message operation.
	ErrMessageNotFound = errors.New("gmail message not found")

	// ErrRateLimited is returned when Gmail rate limiting persists after bounded retries.
	ErrRateLimited = errors.New("gmail api rate limited")
)

// APIError represents a structured HTTP error response from the Gmail REST API.
type APIError struct {
	StatusCode int
	Reason     string
	Message    string
	Err        error
}

// Error implements the error interface.
func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Message)
	reason := strings.TrimSpace(e.Reason)
	switch {
	case reason != "" && msg != "":
		return fmt.Sprintf("gmail api error (%d, %s): %s", e.StatusCode, reason, msg)
	case msg != "":
		return fmt.Sprintf("gmail api error (%d): %s", e.StatusCode, msg)
	case reason != "":
		return fmt.Sprintf("gmail api error (%d, %s)", e.StatusCode, reason)
	default:
		return fmt.Sprintf("gmail api error (%d)", e.StatusCode)
	}
}

// Unwrap returns the underlying sentinel error, if any.
func (e *APIError) Unwrap() error {
	return e.Err
}

type googleAPIErrorItem struct {
	Domain  string `json:"domain"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type googleAPIErrorEnvelope struct {
	Error struct {
		Code    int                  `json:"code"`
		Message string               `json:"message"`
		Status  string               `json:"status"`
		Errors  []googleAPIErrorItem `json:"errors"`
	} `json:"error"`
}

// Profile represents the authenticated Gmail user's mailbox profile.
type Profile struct {
	EmailAddress  string `json:"emailAddress"`
	HistoryID     string `json:"historyId"`
	MessagesTotal int64  `json:"messagesTotal"`
	ThreadsTotal  int64  `json:"threadsTotal,omitempty"`
}

// LabelColor holds Gmail label background and foreground hex colors.
type LabelColor struct {
	TextColor       string `json:"textColor,omitempty"`
	BackgroundColor string `json:"backgroundColor,omitempty"`
}

// Label represents a Gmail system or user label resource.
type Label struct {
	ID                    string      `json:"id"`
	Name                  string      `json:"name"`
	Type                  string      `json:"type,omitempty"`
	MessageListVisibility string      `json:"messageListVisibility,omitempty"`
	LabelListVisibility   string      `json:"labelListVisibility,omitempty"`
	Color                 *LabelColor `json:"color,omitempty"`
}

// MessageRef identifies a Gmail message and its thread in list responses.
type MessageRef struct {
	ID       string `json:"id"`
	ThreadID string `json:"threadId"`
}

// ListMessagesResponse represents a page of Gmail message references.
type ListMessagesResponse struct {
	Messages           []MessageRef `json:"messages"`
	NextPageToken      string       `json:"nextPageToken,omitempty"`
	ResultSizeEstimate int64        `json:"resultSizeEstimate,omitempty"`
}

// MessageHeader represents a single RFC 5322 header name-value pair returned by Gmail.
type MessageHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MessagePayload holds the parsed MIME header section returned in metadata responses.
type MessagePayload struct {
	Headers []MessageHeader `json:"headers"`
}

// MessageResource represents a Gmail message resource returned by metadata, send, or history endpoints.
type MessageResource struct {
	ID           string         `json:"id"`
	ThreadID     string         `json:"threadId"`
	LabelIDs     []string       `json:"labelIds,omitempty"`
	HistoryID    string         `json:"historyId,omitempty"`
	InternalDate string         `json:"internalDate,omitempty"`
	SizeEstimate int64          `json:"sizeEstimate,omitempty"`
	Payload      MessagePayload `json:"payload"`
}

// RawMessageResource represents a Gmail message downloaded with format=raw.
type RawMessageResource struct {
	ID           string
	ThreadID     string
	LabelIDs     []string
	HistoryID    string
	InternalDate string
	SizeEstimate int64
	RawBytes     []byte
}

// HistoryMessageEvent describes a message addition or deletion event in Gmail history.
type HistoryMessageEvent struct {
	Message MessageResource `json:"message"`
}

// HistoryLabelEvent describes a label addition or removal event on a message in Gmail history.
type HistoryLabelEvent struct {
	Message  MessageResource `json:"message"`
	LabelIDs []string        `json:"labelIds"`
}

// HistoryRecord represents a single history entry returned by history.list.
type HistoryRecord struct {
	ID              string                `json:"id"`
	MessagesAdded   []HistoryMessageEvent `json:"messagesAdded,omitempty"`
	MessagesDeleted []HistoryMessageEvent `json:"messagesDeleted,omitempty"`
	LabelsAdded     []HistoryLabelEvent   `json:"labelsAdded,omitempty"`
	LabelsRemoved   []HistoryLabelEvent   `json:"labelsRemoved,omitempty"`
}

// ListHistoryResponse represents a page of account-wide Gmail history records.
type ListHistoryResponse struct {
	History       []HistoryRecord `json:"history"`
	NextPageToken string          `json:"nextPageToken,omitempty"`
	HistoryID     string          `json:"historyId,omitempty"`
}

// Client is an authenticated, hardened HTTP client for the Gmail REST API v1.
type Client struct {
	baseURL    string
	tokenStore *TokenStore
	httpClient *http.Client
	maxRetries int
	baseDelay  time.Duration
	maxDelay   time.Duration
	rawCap     int64
	sleepFn    func(ctx context.Context, d time.Duration) error
}

// NewClient constructs a Gmail REST API client using tokenStore for OAuth2 Bearer authentication.
func NewClient(tokenStore *TokenStore, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
	}
	return &Client{
		baseURL:    DefaultAPIBaseURL,
		tokenStore: tokenStore,
		httpClient: httpClient,
		maxRetries: defaultMaxRetries,
		baseDelay:  defaultBaseDelay,
		maxDelay:   defaultMaxDelay,
		rawCap:     maxGmailRawBodyBytes,
		sleepFn:    sleepWithContext,
	}
}

// SetBaseURL overrides the Gmail API base URL (primarily for testing).
func (c *Client) SetBaseURL(baseURL string) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		trimmed = DefaultAPIBaseURL
	}
	c.baseURL = trimmed
}

// BaseURL returns the configured Gmail API base URL.
func (c *Client) BaseURL() string {
	if c == nil || c.baseURL == "" {
		return DefaultAPIBaseURL
	}
	return c.baseURL
}

// GetProfile fetches the authenticated Gmail user's profile and current historyId.
func (c *Client) GetProfile(ctx context.Context) (*Profile, error) {
	var prof Profile
	if err := c.doJSON(ctx, http.MethodGet, "/users/me/profile", nil, nil, maxGmailJSONBodyBytes, nil, &prof); err != nil {
		return nil, err
	}
	return &prof, nil
}

// ListLabels returns all system and user labels configured on the Gmail mailbox.
func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	var resp struct {
		Labels []Label `json:"labels"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/users/me/labels", nil, nil, maxGmailJSONBodyBytes, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Labels == nil {
		return []Label{}, nil
	}
	return resp.Labels, nil
}

// CreateLabel creates a new Gmail user label, mapping colorHex to the nearest official Gmail color palette pair.
func (c *Client) CreateLabel(ctx context.Context, name string, colorHex string) (*Label, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, fmt.Errorf("gmail label name must not be empty")
	}
	reqBody := struct {
		Name                  string      `json:"name"`
		LabelListVisibility   string      `json:"labelListVisibility"`
		MessageListVisibility string      `json:"messageListVisibility"`
		Color                 *LabelColor `json:"color,omitempty"`
	}{
		Name:                  trimmed,
		LabelListVisibility:   "labelShow",
		MessageListVisibility: "show",
		Color:                 MapToLabelColor(colorHex),
	}
	var created Label
	if err := c.doJSON(ctx, http.MethodPost, "/users/me/labels", nil, reqBody, maxGmailJSONBodyBytes, nil, &created); err != nil {
		return nil, err
	}
	return &created, nil
}

// ListMessages lists message references matching all provided labelIDs with spam and trash excluded.
func (c *Client) ListMessages(ctx context.Context, labelIDs []string, pageToken string, maxResults int) (*ListMessagesResponse, error) {
	q := url.Values{}
	q.Set("includeSpamTrash", "false")
	for _, id := range labelIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			q.Add("labelIds", trimmed)
		}
	}
	if trimmed := strings.TrimSpace(pageToken); trimmed != "" {
		q.Set("pageToken", trimmed)
	}
	if maxResults > 0 {
		q.Set("maxResults", strconv.Itoa(maxResults))
	}

	var resp ListMessagesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/users/me/messages", q, nil, maxGmailJSONBodyBytes, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Messages == nil {
		resp.Messages = []MessageRef{}
	}
	return &resp, nil
}

// FindMessageByRFC822MessageID resolves a Gmail message reference by RFC 5322 Message-ID
// using Gmail's rfc822msgid search operator (excluding Spam and Trash).
func (c *Client) FindMessageByRFC822MessageID(ctx context.Context, rfcMsgID string) (*MessageRef, error) {
	cleaned := mailid.CleanMsgID(rfcMsgID)
	if cleaned == "" {
		return nil, fmt.Errorf("rfc822 message-id must not be empty")
	}
	if strings.ContainsAny(cleaned, " \t\r\n\x00\"<>") {
		return nil, fmt.Errorf("rfc822 message-id %q contains invalid characters", cleaned)
	}
	q := url.Values{}
	q.Set("includeSpamTrash", "false")
	q.Set("maxResults", "1")
	q.Set("q", fmt.Sprintf("rfc822msgid:<%s>", cleaned))

	var resp ListMessagesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/users/me/messages", q, nil, maxGmailJSONBodyBytes, nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.Messages) == 0 {
		return nil, nil
	}
	ref := resp.Messages[0]
	return &ref, nil
}

// GetMessageMetadata fetches lightweight message metadata and requested headers for msgID.
func (c *Client) GetMessageMetadata(ctx context.Context, msgID string, headers []string) (*MessageResource, error) {
	cleanID, err := sanitizeGmailID(msgID, "message id")
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("format", "metadata")
	for _, hdr := range headers {
		if trimmed := strings.TrimSpace(hdr); trimmed != "" {
			q.Add("metadataHeaders", trimmed)
		}
	}

	var msg MessageResource
	path := "/users/me/messages/" + url.PathEscape(cleanID)
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, maxGmailJSONBodyBytes, ErrMessageNotFound, &msg); err != nil {
		return nil, err
	}
	if msg.LabelIDs == nil {
		msg.LabelIDs = []string{}
	}
	if msg.Payload.Headers == nil {
		msg.Payload.Headers = []MessageHeader{}
	}
	return &msg, nil
}

// GetMessageRaw downloads a Gmail message in format=raw and decodes its exact RFC 5322 payload.
func (c *Client) GetMessageRaw(ctx context.Context, msgID string) (*RawMessageResource, error) {
	cleanID, err := sanitizeGmailID(msgID, "message id")
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("format", "raw")

	var rawResp struct {
		ID           string   `json:"id"`
		ThreadID     string   `json:"threadId"`
		LabelIDs     []string `json:"labelIds"`
		HistoryID    string   `json:"historyId"`
		InternalDate string   `json:"internalDate"`
		SizeEstimate int64    `json:"sizeEstimate"`
		Raw          string   `json:"raw"`
	}

	capBytes := c.rawCap
	if capBytes <= 0 {
		capBytes = maxGmailRawBodyBytes
	}
	path := "/users/me/messages/" + url.PathEscape(cleanID)
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, capBytes, ErrMessageNotFound, &rawResp); err != nil {
		return nil, err
	}

	rawBytes, err := decodeGmailBase64(rawResp.Raw)
	if err != nil {
		return nil, fmt.Errorf("failed to decode gmail raw message %s: %w", cleanID, err)
	}
	labels := rawResp.LabelIDs
	if labels == nil {
		labels = []string{}
	}
	return &RawMessageResource{
		ID:           rawResp.ID,
		ThreadID:     rawResp.ThreadID,
		LabelIDs:     labels,
		HistoryID:    rawResp.HistoryID,
		InternalDate: rawResp.InternalDate,
		SizeEstimate: rawResp.SizeEstimate,
		RawBytes:     rawBytes,
	}, nil
}

// ListHistory fetches account-wide Gmail history records starting after startHistoryID.
func (c *Client) ListHistory(ctx context.Context, startHistoryID string, pageToken string) (*ListHistoryResponse, error) {
	cleanHistoryID := strings.TrimSpace(startHistoryID)
	if cleanHistoryID == "" {
		return nil, fmt.Errorf("gmail startHistoryId must not be empty")
	}
	q := url.Values{}
	q.Set("startHistoryId", cleanHistoryID)
	if trimmed := strings.TrimSpace(pageToken); trimmed != "" {
		q.Set("pageToken", trimmed)
	}

	var resp ListHistoryResponse
	if err := c.doJSON(ctx, http.MethodGet, "/users/me/history", q, nil, maxGmailJSONBodyBytes, ErrHistoryExpired, &resp); err != nil {
		return nil, err
	}
	if resp.History == nil {
		resp.History = []HistoryRecord{}
	}
	return &resp, nil
}

// ModifyMessageLabels adds and/or removes label IDs on a single Gmail message.
func (c *Client) ModifyMessageLabels(ctx context.Context, msgID string, addLabelIDs, removeLabelIDs []string) error {
	cleanID, err := sanitizeGmailID(msgID, "message id")
	if err != nil {
		return err
	}
	addIDs := cleanNonEmptyStrings(addLabelIDs)
	remIDs := cleanNonEmptyStrings(removeLabelIDs)
	if len(addIDs) == 0 && len(remIDs) == 0 {
		return nil
	}

	reqBody := struct {
		AddLabelIDs    []string `json:"addLabelIds"`
		RemoveLabelIDs []string `json:"removeLabelIds"`
	}{
		AddLabelIDs:    addIDs,
		RemoveLabelIDs: remIDs,
	}
	path := "/users/me/messages/" + url.PathEscape(cleanID) + "/modify"
	return c.doJSON(ctx, http.MethodPost, path, nil, reqBody, maxGmailJSONBodyBytes, ErrMessageNotFound, nil)
}

// BatchModifyMessageLabels applies label additions/removals across msgIDs in chunks of up to 1000 IDs.
func (c *Client) BatchModifyMessageLabels(ctx context.Context, msgIDs, addLabelIDs, removeLabelIDs []string) error {
	cleanIDs := make([]string, 0, len(msgIDs))
	for _, id := range msgIDs {
		cleanID, err := sanitizeGmailID(id, "message id")
		if err != nil {
			return err
		}
		cleanIDs = append(cleanIDs, cleanID)
	}
	addIDs := cleanNonEmptyStrings(addLabelIDs)
	remIDs := cleanNonEmptyStrings(removeLabelIDs)
	if len(cleanIDs) == 0 || (len(addIDs) == 0 && len(remIDs) == 0) {
		return nil
	}

	for start := 0; start < len(cleanIDs); start += maxBatchModifyIDs {
		end := start + maxBatchModifyIDs
		if end > len(cleanIDs) {
			end = len(cleanIDs)
		}
		reqBody := struct {
			IDs            []string `json:"ids"`
			AddLabelIDs    []string `json:"addLabelIds"`
			RemoveLabelIDs []string `json:"removeLabelIds"`
		}{
			IDs:            cleanIDs[start:end],
			AddLabelIDs:    addIDs,
			RemoveLabelIDs: remIDs,
		}
		if err := c.doJSON(ctx, http.MethodPost, "/users/me/messages/batchModify", nil, reqBody, maxGmailJSONBodyBytes, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// TrashMessage moves the specified Gmail message to Trash.
func (c *Client) TrashMessage(ctx context.Context, msgID string) error {
	cleanID, err := sanitizeGmailID(msgID, "message id")
	if err != nil {
		return err
	}
	path := "/users/me/messages/" + url.PathEscape(cleanID) + "/trash"
	return c.doJSON(ctx, http.MethodPost, path, nil, nil, maxGmailJSONBodyBytes, ErrMessageNotFound, nil)
}

// SendRawMessage sends an unmodified RFC 5322 message via the Gmail API, optionally associating it with threadID.
func (c *Client) SendRawMessage(ctx context.Context, rawRFC5322 []byte, threadID string) (*MessageResource, error) {
	if len(rawRFC5322) == 0 {
		return nil, fmt.Errorf("raw rfc5322 message must not be empty")
	}
	cleanThreadID := strings.TrimSpace(threadID)
	if cleanThreadID != "" {
		var err error
		cleanThreadID, err = sanitizeGmailID(cleanThreadID, "thread id")
		if err != nil {
			return nil, err
		}
	}

	reqBody := struct {
		Raw      string `json:"raw"`
		ThreadID string `json:"threadId,omitempty"`
	}{
		Raw:      base64.RawURLEncoding.EncodeToString(rawRFC5322),
		ThreadID: cleanThreadID,
	}

	var sent MessageResource
	if err := c.doJSON(ctx, http.MethodPost, "/users/me/messages/send", nil, reqBody, maxGmailJSONBodyBytes, nil, &sent); err != nil {
		return nil, err
	}
	if sent.LabelIDs == nil {
		sent.LabelIDs = []string{}
	}
	if sent.Payload.Headers == nil {
		sent.Payload.Headers = []MessageHeader{}
	}
	return &sent, nil
}

// ExtractHeaderBytes reconstructs clean RFC 5322 header lines suitable for mailstore.InsertGmailHeaderSummary.
func ExtractHeaderBytes(headers []MessageHeader) []byte {
	var buf bytes.Buffer
	for _, h := range headers {
		name := sanitizeHeaderFieldName(h.Name)
		if name == "" {
			continue
		}
		val := sanitizeHeaderFieldValue(h.Value)
		buf.WriteString(name)
		buf.WriteString(": ")
		buf.WriteString(val)
		buf.WriteString("\r\n")
	}
	buf.WriteString("\r\n")
	return buf.Bytes()
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqPayload any, successLimit int64, notFoundSentinel error, out any) error {
	if c == nil {
		return fmt.Errorf("gmail client is nil")
	}
	if c.tokenStore == nil {
		return fmt.Errorf("gmail token store is not configured")
	}

	var encodedReq []byte
	if reqPayload != nil {
		var err error
		encodedReq, err = json.Marshal(reqPayload)
		if err != nil {
			return fmt.Errorf("failed to marshal gmail request: %w", err)
		}
	}

	reqURL := c.BaseURL() + path
	if len(query) > 0 {
		reqURL += "?" + query.Encode()
	}

	maxRetries := c.maxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		token, err := c.tokenStore.ValidAccessToken(ctx)
		if err != nil {
			return err
		}

		var bodyReader io.Reader
		if encodedReq != nil {
			bodyReader = bytes.NewReader(encodedReq)
		}
		req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
		if err != nil {
			return fmt.Errorf("failed to build gmail request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if encodedReq != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		httpClient := c.httpClient
		if httpClient == nil {
			httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("gmail api request %s %s failed: %w", method, path, err)
		}

		bodyCap := successLimit
		if resp.StatusCode >= http.StatusBadRequest {
			bodyCap = maxGmailErrorBodyBytes
		}
		respBody, readErr := readLimitedBody(resp.Body, bodyCap)
		_ = resp.Body.Close() // body already consumed or cap exceeded
		if readErr != nil {
			return fmt.Errorf("failed reading gmail api response for %s %s: %w", method, path, readErr)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(respBody) > 0 {
				if err := json.Unmarshal(respBody, out); err != nil {
					return fmt.Errorf("failed to decode gmail api response for %s %s: %w", method, path, err)
				}
			}
			return nil
		}

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.tokenStore != nil {
			if _, refreshErr := c.tokenStore.ForceRefresh(ctx); refreshErr != nil {
				return refreshErr
			}
			continue
		}

		apiErr := parseGoogleAPIError(resp.StatusCode, respBody, notFoundSentinel)
		if isRetryableAPIError(apiErr) && attempt < maxRetries {
			delay := c.retryDelay(attempt, resp.Header.Get("Retry-After"))
			sleepFn := c.sleepFn
			if sleepFn == nil {
				sleepFn = sleepWithContext
			}
			if sleepErr := sleepFn(ctx, delay); sleepErr != nil {
				return sleepErr
			}
			continue
		}
		return apiErr
	}
}

func parseGoogleAPIError(statusCode int, body []byte, notFoundSentinel error) *APIError {
	apiErr := &APIError{
		StatusCode: statusCode,
	}

	var env googleAPIErrorEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil {
		apiErr.Message = strings.TrimSpace(env.Error.Message)
		for _, item := range env.Error.Errors {
			if strings.TrimSpace(item.Reason) != "" {
				apiErr.Reason = strings.TrimSpace(item.Reason)
				break
			}
		}
	}

	if statusCode == http.StatusNotFound && notFoundSentinel != nil {
		apiErr.Err = notFoundSentinel
	} else if isRateLimitError(statusCode, apiErr.Reason) {
		apiErr.Err = ErrRateLimited
	}
	return apiErr
}

func isRateLimitError(statusCode int, reason string) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	if statusCode == http.StatusForbidden {
		return strings.EqualFold(reason, "rateLimitExceeded") || strings.EqualFold(reason, "userRateLimitExceeded")
	}
	return false
}

func isRetryableAPIError(err *APIError) bool {
	if err == nil {
		return false
	}
	if err.StatusCode == http.StatusServiceUnavailable {
		return true
	}
	return isRateLimitError(err.StatusCode, err.Reason)
}

func (c *Client) retryDelay(attempt int, retryAfterHeader string) time.Duration {
	maxDelay := c.maxDelay
	if maxDelay <= 0 {
		maxDelay = defaultMaxDelay
	}
	if retryAfter, ok := parseRetryAfter(retryAfterHeader); ok {
		if retryAfter > maxDelay {
			return maxDelay
		}
		return retryAfter
	}

	base := c.baseDelay
	if base <= 0 {
		base = defaultBaseDelay
	}
	shift := attempt
	if shift > 10 {
		shift = 10
	}
	delay := base * time.Duration(1<<shift)
	if delay > maxDelay {
		delay = maxDelay
	}
	// Add up to 25% positive jitter to avoid synchronized retry storms.
	jitterSpan := delay / 4
	if jitterSpan > 0 {
		delay += time.Duration(rand.Int64N(int64(jitterSpan) + 1))
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	return delay
}

func parseRetryAfter(headerVal string) (time.Duration, bool) {
	trimmed := strings.TrimSpace(headerVal)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(trimmed); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0, false
		}
		return d, true
	}
	return 0, false
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func decodeGmailBase64(encoded string) ([]byte, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return []byte{}, nil
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(trimmed); err == nil {
		return decoded, nil
	}
	return base64.URLEncoding.DecodeString(trimmed)
}

func sanitizeGmailID(id, kind string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "", fmt.Errorf("gmail %s must not be empty", kind)
	}
	if strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("gmail %s %q contains invalid path traversal sequence", kind, trimmed)
	}
	for _, r := range trimmed {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '?' || r == '#' {
			return "", fmt.Errorf("gmail %s %q contains invalid characters", kind, trimmed)
		}
	}
	return trimmed, nil
}

func cleanNonEmptyStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func sanitizeHeaderFieldName(name string) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if r <= 0x20 || r >= 0x7f || r == ':' {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func sanitizeHeaderFieldValue(val string) string {
	replaced := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\x00", "").Replace(val)
	return strings.TrimSpace(replaced)
}

type rgbColor struct {
	r int
	g int
	b int
}

var gmailLabelColorPalette = []LabelColor{
	{BackgroundColor: "#000000", TextColor: "#ffffff"},
	{BackgroundColor: "#434343", TextColor: "#ffffff"},
	{BackgroundColor: "#666666", TextColor: "#ffffff"},
	{BackgroundColor: "#999999", TextColor: "#000000"},
	{BackgroundColor: "#cccccc", TextColor: "#000000"},
	{BackgroundColor: "#efefef", TextColor: "#000000"},
	{BackgroundColor: "#f3f3f3", TextColor: "#000000"},
	{BackgroundColor: "#ffffff", TextColor: "#000000"},

	{BackgroundColor: "#fb4c2f", TextColor: "#ffffff"},
	{BackgroundColor: "#cc3a21", TextColor: "#ffffff"},
	{BackgroundColor: "#ac2b16", TextColor: "#ffffff"},
	{BackgroundColor: "#822111", TextColor: "#ffffff"},
	{BackgroundColor: "#e66550", TextColor: "#ffffff"},
	{BackgroundColor: "#efa093", TextColor: "#000000"},
	{BackgroundColor: "#f6c5be", TextColor: "#000000"},

	{BackgroundColor: "#ffad46", TextColor: "#000000"},
	{BackgroundColor: "#eaa041", TextColor: "#000000"},
	{BackgroundColor: "#cf8933", TextColor: "#000000"},
	{BackgroundColor: "#a46a21", TextColor: "#ffffff"},
	{BackgroundColor: "#ffbc6b", TextColor: "#000000"},
	{BackgroundColor: "#ffd6a2", TextColor: "#000000"},
	{BackgroundColor: "#ffe6c7", TextColor: "#000000"},

	{BackgroundColor: "#fad165", TextColor: "#000000"},
	{BackgroundColor: "#f2c960", TextColor: "#000000"},
	{BackgroundColor: "#d5ae49", TextColor: "#000000"},
	{BackgroundColor: "#aa8831", TextColor: "#ffffff"},
	{BackgroundColor: "#fcda83", TextColor: "#000000"},
	{BackgroundColor: "#fce8b3", TextColor: "#000000"},
	{BackgroundColor: "#fef1d1", TextColor: "#000000"},

	{BackgroundColor: "#16a766", TextColor: "#ffffff"},
	{BackgroundColor: "#149e60", TextColor: "#ffffff"},
	{BackgroundColor: "#0b804b", TextColor: "#ffffff"},
	{BackgroundColor: "#076239", TextColor: "#ffffff"},
	{BackgroundColor: "#43d692", TextColor: "#000000"},
	{BackgroundColor: "#3dc789", TextColor: "#000000"},
	{BackgroundColor: "#2a9c68", TextColor: "#ffffff"},
	{BackgroundColor: "#1a764d", TextColor: "#ffffff"},
	{BackgroundColor: "#44b984", TextColor: "#000000"},
	{BackgroundColor: "#68dfa9", TextColor: "#000000"},
	{BackgroundColor: "#89d3b2", TextColor: "#000000"},
	{BackgroundColor: "#a0eac9", TextColor: "#000000"},
	{BackgroundColor: "#b9e4d0", TextColor: "#000000"},
	{BackgroundColor: "#c6f3de", TextColor: "#000000"},
	{BackgroundColor: "#2da2bb", TextColor: "#ffffff"},

	{BackgroundColor: "#4986e7", TextColor: "#ffffff"},
	{BackgroundColor: "#4a86e8", TextColor: "#ffffff"},
	{BackgroundColor: "#3c78d8", TextColor: "#ffffff"},
	{BackgroundColor: "#285bac", TextColor: "#ffffff"},
	{BackgroundColor: "#1c4587", TextColor: "#ffffff"},
	{BackgroundColor: "#6d9eeb", TextColor: "#000000"},
	{BackgroundColor: "#a4c2f4", TextColor: "#000000"},
	{BackgroundColor: "#c9daf8", TextColor: "#000000"},
	{BackgroundColor: "#b6cff5", TextColor: "#000000"},
	{BackgroundColor: "#98d7e4", TextColor: "#000000"},

	{BackgroundColor: "#a479e2", TextColor: "#ffffff"},
	{BackgroundColor: "#b99aff", TextColor: "#000000"},
	{BackgroundColor: "#8e63ce", TextColor: "#ffffff"},
	{BackgroundColor: "#653e9b", TextColor: "#ffffff"},
	{BackgroundColor: "#41236d", TextColor: "#ffffff"},
	{BackgroundColor: "#b694e8", TextColor: "#000000"},
	{BackgroundColor: "#d0bcf1", TextColor: "#000000"},
	{BackgroundColor: "#e4d7f5", TextColor: "#000000"},

	{BackgroundColor: "#f691b2", TextColor: "#000000"},
	{BackgroundColor: "#e07798", TextColor: "#000000"},
	{BackgroundColor: "#b65775", TextColor: "#ffffff"},
	{BackgroundColor: "#83334c", TextColor: "#ffffff"},
	{BackgroundColor: "#f7a7c0", TextColor: "#000000"},
	{BackgroundColor: "#fcdee8", TextColor: "#000000"},
}

// MapToLabelColor maps an UndineD #RRGGBB hex color to the nearest official Gmail label color pair.
// Returns nil when colorHex is empty or cannot be parsed as a hex RGB color.
func MapToLabelColor(colorHex string) *LabelColor {
	target, ok := parseHexRGB(colorHex)
	if !ok {
		return nil
	}

	best := gmailLabelColorPalette[0]
	bestDist := math.MaxInt
	for _, candidate := range gmailLabelColorPalette {
		if strings.EqualFold(candidate.BackgroundColor, strings.TrimSpace(colorHex)) {
			cp := candidate
			return &cp
		}
		candRGB, candOK := parseHexRGB(candidate.BackgroundColor)
		if !candOK {
			continue
		}
		dr := target.r - candRGB.r
		dg := target.g - candRGB.g
		db := target.b - candRGB.b
		// Weighted RGB perceptual distance.
		dist := 2*dr*dr + 4*dg*dg + 3*db*db
		if dist < bestDist {
			bestDist = dist
			best = candidate
		}
	}
	cp := best
	return &cp
}

func parseHexRGB(raw string) (rgbColor, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return rgbColor{}, false
	}
	val, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return rgbColor{}, false
	}
	return rgbColor{
		r: int((val >> 16) & 0xff),
		g: int((val >> 8) & 0xff),
		b: int(val & 0xff),
	}, true
}
