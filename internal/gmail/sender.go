package gmail

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

// Sender delivers outbound RFC 5322 emails via the Gmail REST API v1,
// resolving Gmail thread IDs, verifying server-assigned Message-IDs, and
// archiving sent copies to local Maildir/SQLite storage.
type Sender struct {
	Config  *config.Config
	Maildir *maildir.MaildirStore
	DB      *database.Database
	Client  *Client

	tokenStore *TokenStore
	initErr    error
}

// NewSender creates a Gmail Sender, initializing TokenStore and Client from cfg when client is nil.
func NewSender(cfg *config.Config, store *maildir.MaildirStore, db *database.Database, client *Client) *Sender {
	tokenStore, resolvedClient, initErr := initClientFromConfig(cfg, client)
	if initErr != nil {
		log.Printf("Gmail sender initialization warning: %v", initErr)
	}
	return &Sender{
		Config:     cfg,
		Maildir:    store,
		DB:         db,
		Client:     resolvedClient,
		tokenStore: tokenStore,
		initErr:    initErr,
	}
}

// NewSenderFromConfig creates a Gmail Sender with TokenStore and Client initialized from cfg.
func NewSenderFromConfig(cfg *config.Config, store *maildir.MaildirStore, db *database.Database) (*Sender, error) {
	tokenStore, client, err := initClientFromConfig(cfg, nil)
	if err != nil {
		return nil, err
	}
	return &Sender{
		Config:     cfg,
		Maildir:    store,
		DB:         db,
		Client:     client,
		tokenStore: tokenStore,
	}, nil
}

// SendRawMessageVerified sends rawEmail via Gmail REST API, inspects Gmail's delivered
// Message-ID metadata (best-effort), optionally saves the verified copy to Sent, and
// returns the canonical delivered Message-ID (<...>).
func (s *Sender) SendRawMessageVerified(rawEmail string, recipients []string, saveToSent bool) (string, error) {
	return s.SendRawMessageVerifiedContext(context.Background(), rawEmail, recipients, saveToSent)
}

// SendRawMessageVerifiedContext behaves like SendRawMessageVerified while respecting ctx
// and bounding the send + metadata inspection sequence by Gmail.TimeoutSeconds.
func (s *Sender) SendRawMessageVerifiedContext(ctx context.Context, rawEmail string, recipients []string, saveToSent bool) (string, error) {
	if s == nil {
		return "", errors.New("gmail sender is nil")
	}
	if s.initErr != nil {
		return "", s.initErr
	}
	if s.Client == nil {
		return "", errors.New("gmail client is not initialized")
	}
	if strings.TrimSpace(rawEmail) == "" {
		return "", errors.New("raw email must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	timeout := defaultHTTPTimeout
	if s.Config != nil && s.Config.Gmail.TimeoutSeconds > 0 {
		timeout = time.Duration(s.Config.Gmail.TimeoutSeconds * float64(time.Second))
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	normalized := strings.ReplaceAll(rawEmail, "\r\n", "\n")
	crlfBody := strings.ReplaceAll(normalized, "\n", "\r\n")

	inReplyToHdr, referencesHdr, origMsgIDHdr := extractThreadingAndMessageIDHeaders(crlfBody)
	origCleanMsgID := mailid.CleanMsgID(origMsgIDHdr)
	origCanonicalMsgID := ""
	if origCleanMsgID != "" {
		origCanonicalMsgID = "<" + origCleanMsgID + ">"
	}

	threadID := s.resolveGmailThreadID(inReplyToHdr, referencesHdr)

	sentRes, err := s.Client.SendRawMessage(opCtx, []byte(crlfBody), threadID)
	if err != nil {
		return "", fmt.Errorf("send raw message via gmail: %w", err)
	}

	verifiedMsgID := origCanonicalMsgID
	deliveredClean := ""
	if sentRes != nil && strings.TrimSpace(sentRes.ID) != "" {
		meta, metaErr := s.Client.GetMessageMetadata(opCtx, sentRes.ID, []string{"Message-ID"})
		if metaErr != nil {
			log.Printf("Warning: failed to fetch metadata for sent gmail message %s: %v", sentRes.ID, metaErr)
		} else if meta != nil {
			for _, hdr := range meta.Payload.Headers {
				if strings.EqualFold(strings.TrimSpace(hdr.Name), "Message-ID") {
					if strings.ContainsAny(hdr.Value, "\r\n\x00") {
						continue
					}
					if clean := mailid.CleanMsgID(hdr.Value); clean != "" {
						deliveredClean = clean
						verifiedMsgID = "<" + clean + ">"
						break
					}
				}
			}
		}
	}

	sentCopy := crlfBody
	if deliveredClean != "" && deliveredClean != origCleanMsgID {
		sentCopy = replaceRawMessageIDHeader(sentCopy, "<"+deliveredClean+">")
	}

	if saveToSent && s.Maildir != nil && s.DB != nil && s.DB.DB != nil {
		s.saveCopyToSent(sentCopy)
	}

	return verifiedMsgID, nil
}

// SendRawMessage sends rawEmail via Gmail REST API and saves a copy into Sent.
func (s *Sender) SendRawMessage(rawEmail string, recipients []string) (bool, string, error) {
	if _, err := s.SendRawMessageVerified(rawEmail, recipients, true); err != nil {
		return false, "", err
	}
	return true, "Email sent successfully", nil
}

// SendRawMessageNoSave sends rawEmail via Gmail REST API without saving a copy into Sent.
func (s *Sender) SendRawMessageNoSave(rawEmail string, recipients []string) (bool, string, error) {
	if _, err := s.SendRawMessageVerified(rawEmail, recipients, false); err != nil {
		return false, "", err
	}
	return true, "Email sent successfully", nil
}

// SendMessage builds and sends a plain-text email via Gmail REST API.
func (s *Sender) SendMessage(toAddr, subject, bodyText, ccAddr, inReplyTo, references string) (bool, string, error) {
	return s.SendMessageWithAttachments(toAddr, subject, bodyText, ccAddr, inReplyTo, references, nil)
}

// SendMessageWithAttachments builds and sends an email with optional MIME attachments
// via Gmail REST API, then marks all non-Draft/non-Sent copies of inReplyTo as replied.
func (s *Sender) SendMessageWithAttachments(
	toAddr, subject, bodyText, ccAddr, inReplyTo, references string,
	attachments []smtp.Attachment,
) (bool, string, error) {
	if s == nil {
		return false, "", errors.New("gmail sender is nil")
	}
	if s.initErr != nil {
		return false, "", s.initErr
	}

	raw := smtp.BuildMessageWithAttachments(s.Config, toAddr, subject, bodyText, ccAddr, inReplyTo, references, "", attachments)
	recipients := extractRecipients(toAddr, ccAddr)

	ok, msg, err := s.SendRawMessage(raw, recipients)
	if err != nil {
		return false, msg, err
	}

	if inReplyTo != "" && s.DB != nil && s.DB.DB != nil {
		s.propagateRepliedStatus(inReplyTo)
	}

	return ok, msg, nil
}

func (s *Sender) saveCopyToSent(sentCopy string) {
	if err := s.Maildir.EnsureFolder(constants.FolderSent); err != nil {
		log.Printf("Warning: failed to ensure Sent maildir folder: %v", err)
	}
	sentFolder, err := s.DB.GetOrCreateFolder(constants.FolderSent, false)
	if err != nil {
		log.Printf("Warning: failed to get or create Sent database folder: %v", err)
		return
	}
	path, err := s.Maildir.AddMessage(constants.FolderSent, []byte(sentCopy), constants.FlagSeen)
	if err != nil {
		log.Printf("Warning: failed to store sent email in maildir: %v", err)
		return
	}
	if _, err := mailstore.New(s.DB, s.Maildir).IndexEmailFile(sentFolder.ID, path); err != nil {
		log.Printf("Warning: failed to index sent email into database: %v", err)
	}
}

func (s *Sender) propagateRepliedStatus(inReplyTo string) {
	cleanInReply := mailid.CleanMsgID(inReplyTo)
	if cleanInReply == "" {
		return
	}
	origs, err := s.DB.GetMessagesByMsgID(cleanInReply)
	if err != nil {
		log.Printf("Warning: failed to query copies for replied propagation (%s): %v", cleanInReply, err)
		return
	}
	for _, orig := range origs {
		if orig == nil || orig.FolderName == constants.FolderDrafts || orig.FolderName == constants.FolderSent {
			continue
		}
		if err := s.DB.SetMessageReplied(orig.ID, true); err != nil {
			log.Printf("Warning: failed to set is_replied on message %d: %v", orig.ID, err)
		}
		if s.Maildir != nil && orig.FilePath != "" {
			newPath, flagErr := s.Maildir.AddFlag(orig.FilePath, constants.FlagReplied)
			if flagErr != nil {
				log.Printf("Warning: failed to add replied flag to %s: %v", orig.FilePath, flagErr)
			} else if newPath != orig.FilePath {
				if err := s.DB.SetMessageFilePath(orig.ID, newPath); err != nil {
					log.Printf("Warning: failed to update file_path for message %d: %v", orig.ID, err)
				}
			}
		}
		flagsSlice := strings.Fields(orig.Flags)
		hasReplied := false
		for _, f := range flagsSlice {
			if f == `\Answered` || f == "Answered" || f == "R" {
				hasReplied = true
				break
			}
		}
		if !hasReplied {
			if orig.HasRemoteRef() {
				flagsSlice = append(flagsSlice, `\Answered`)
			} else {
				flagsSlice = append(flagsSlice, constants.FlagReplied)
			}
			if err := s.DB.SetMessageFlags(orig.ID, strings.Join(flagsSlice, " ")); err != nil {
				log.Printf("Warning: failed to update flags for message %d: %v", orig.ID, err)
			}
		}
		// Best-effort draft review comment cleanup after successful reply send.
		_, _ = s.DB.DiscardDraftComments(orig.MessageID)
	}
}

func (s *Sender) resolveGmailThreadID(inReplyToHdr, referencesHdr string) string {
	if s.DB == nil || s.DB.DB == nil {
		return ""
	}
	var candidates []string
	seen := make(map[string]bool)
	addCandidate := func(id string) {
		clean := mailid.CleanMsgID(id)
		if clean == "" || seen[clean] {
			return
		}
		seen[clean] = true
		candidates = append(candidates, clean)
	}

	for _, id := range mailid.ExtractMsgIDs(inReplyToHdr) {
		addCandidate(id)
	}
	if clean := mailid.CleanMsgID(inReplyToHdr); clean != "" {
		addCandidate(clean)
	}

	refIDs := mailid.ExtractMsgIDs(referencesHdr)
	for i := len(refIDs) - 1; i >= 0; i-- {
		addCandidate(refIDs[i])
	}

	for _, cid := range candidates {
		msgs, err := s.DB.GetMessagesByMsgID(cid)
		if err != nil {
			continue
		}
		for _, m := range msgs {
			if m != nil {
				if tid := strings.TrimSpace(m.GmailThreadID); tid != "" {
					return tid
				}
			}
		}
	}
	return ""
}

func extractRecipients(addrLists ...string) []string {
	var recipients []string
	for _, list := range addrLists {
		for _, a := range mailid.SplitAddressList(list) {
			addr := mailid.ExtractMsgIDs(a)
			if len(addr) > 0 {
				recipients = append(recipients, addr[0])
			} else if cleaned := strings.TrimSpace(a); cleaned != "" {
				recipients = append(recipients, cleaned)
			}
		}
	}
	return recipients
}

func extractThreadingAndMessageIDHeaders(crlfEmail string) (inReplyTo, references, messageID string) {
	if msg, err := mail.ReadMessage(strings.NewReader(crlfEmail)); err == nil {
		return msg.Header.Get("In-Reply-To"), msg.Header.Get("References"), msg.Header.Get("Message-ID")
	}

	headerPart := crlfEmail
	if sepIdx := strings.Index(crlfEmail, "\r\n\r\n"); sepIdx != -1 {
		headerPart = crlfEmail[:sepIdx]
	}

	var curName, curVal string
	flush := func() {
		switch strings.ToLower(curName) {
		case "in-reply-to":
			if inReplyTo == "" {
				inReplyTo = curVal
			}
		case "references":
			if references == "" {
				references = curVal
			}
		case "message-id":
			if messageID == "" {
				messageID = curVal
			}
		}
	}

	for _, line := range strings.Split(headerPart, "\r\n") {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if curName != "" {
				curVal += " " + strings.TrimSpace(line)
			}
			continue
		}
		flush()
		curName, curVal = "", ""
		if name, val, ok := strings.Cut(line, ":"); ok {
			curName = strings.TrimSpace(name)
			curVal = strings.TrimSpace(val)
		}
	}
	flush()
	return inReplyTo, references, messageID
}

func replaceRawMessageIDHeader(crlfEmail, canonicalMsgID string) string {
	if strings.ContainsAny(canonicalMsgID, "\r\n\x00") {
		return crlfEmail
	}
	clean := mailid.CleanMsgID(canonicalMsgID)
	if clean == "" {
		return crlfEmail
	}
	canonicalMsgID = "<" + clean + ">"

	sepIdx := strings.Index(crlfEmail, "\r\n\r\n")
	if sepIdx == -1 {
		return crlfEmail
	}
	headerPart := crlfEmail[:sepIdx]
	bodyWithSep := crlfEmail[sepIdx:]

	lines := strings.Split(headerPart, "\r\n")
	kept := make([]string, 0, len(lines)+1)
	replaced := false
	skippingContinuation := false

	for _, line := range lines {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if skippingContinuation {
				continue
			}
			kept = append(kept, line)
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "message-id:") {
			skippingContinuation = true
			if !replaced {
				kept = append(kept, "Message-ID: "+canonicalMsgID)
				replaced = true
			}
			continue
		}
		skippingContinuation = false
		kept = append(kept, line)
	}
	if !replaced {
		kept = append(kept, "Message-ID: "+canonicalMsgID)
	}
	return strings.Join(kept, "\r\n") + bodyWithSep
}

var (
	_ service.MailSender              = (*Sender)(nil)
	_ service.VerifiedMessageIDSender = (*Sender)(nil)
)
