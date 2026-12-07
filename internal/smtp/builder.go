package smtp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/parser"
)

// MaxAttachmentTotalBytes limits the combined raw size of attachments on a single message (25 MiB).
const MaxAttachmentTotalBytes = 25 * 1024 * 1024

// Attachment represents a file to be MIME-encoded and attached to a draft or outgoing email.
type Attachment struct {
	FileName    string
	ContentType string
	Data        []byte
}

// HeaderField represents an additional RFC 5322 header name/value pair.
type HeaderField struct {
	Name  string
	Value string
}

// PlainTextMessageOptions configures BuildPlainTextMessage for strict LKML plain-text emails.
type PlainTextMessageOptions struct {
	To           string
	Cc           string
	Subject      string
	Body         string
	InReplyTo    string
	References   string
	CustomFrom   string
	MessageID    string
	Date         time.Time
	ExtraHeaders []HeaderField
}

// DetectAttachmentContentType determines a safe MIME content type from a filename and payload.
func DetectAttachmentContentType(filename string, data []byte) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".patch", ".diff":
		return "text/x-patch"
	case ".md", ".markdown":
		return "text/markdown"
	case ".log", ".txt":
		return "text/plain"
	case ".json":
		return "application/json"
	case ".yaml", ".yml":
		return "text/yaml"
	case ".csv":
		return "text/csv"
	}
	if ext != "" {
		if detected := mime.TypeByExtension(ext); detected != "" {
			if mediaType, _, err := mime.ParseMediaType(detected); err == nil && mediaType != "" {
				return mediaType
			}
			return detected
		}
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if mediaType, _, err := mime.ParseMediaType(detected); err == nil && mediaType != "" {
			return mediaType
		}
	}
	return "application/octet-stream"
}

func sanitizeContentType(ct, filename string, data []byte) string {
	ct = sanitizeHeaderValue(ct)
	if ct != "" {
		if mediaType, _, err := mime.ParseMediaType(ct); err == nil && mediaType != "" {
			return strings.ToLower(mediaType)
		}
	}
	return DetectAttachmentContentType(filename, data)
}

func wrapBase64CRLF(data []byte) string {
	encoded := base64.StdEncoding.EncodeToString(data)
	if len(encoded) <= 76 {
		return encoded
	}
	var b strings.Builder
	b.Grow(len(encoded) + (len(encoded)/76)*2)
	for i := 0; i < len(encoded); i += 76 {
		if i > 0 {
			b.WriteString("\r\n")
		}
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		b.WriteString(encoded[i:end])
	}
	return b.String()
}

// sanitizeHeaderValue strips CR and LF characters to prevent SMTP/RFC822 header injection.
func sanitizeHeaderValue(val string) string {
	val = strings.ReplaceAll(val, "\r", "")
	val = strings.ReplaceAll(val, "\n", "")
	return strings.TrimSpace(val)
}

// encodeHeaderValue encodes a header value using RFC 2047 Q-encoding if it contains non-ASCII characters.
func encodeHeaderValue(val string) string {
	val = sanitizeHeaderValue(val)
	return mime.QEncoding.Encode("utf-8", val)
}

// encodeAddressList sanitizes an address list, encodes non-ASCII display names per RFC 2047,
// and quotes display names containing RFC 5322 specials (such as ',' or '(') per RFC 5322.
func encodeAddressList(addrs string) string {
	addrs = sanitizeHeaderValue(addrs)
	if addrs == "" {
		return ""
	}
	parts := mailid.SplitAddressList(addrs)
	encodedParts := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if idx := strings.LastIndex(p, "<"); idx > 0 {
			name := strings.TrimSpace(p[:idx])
			addr := strings.TrimSpace(p[idx:])
			hasNonASCII := false
			for i := 0; i < len(name); i++ {
				if name[i] >= 0x80 {
					hasNonASCII = true
					break
				}
			}
			if hasNonASCII {
				unquoted := strings.Trim(name, `"`)
				encodedParts = append(encodedParts, fmt.Sprintf("%s %s", mime.QEncoding.Encode("utf-8", unquoted), addr))
			} else {
				quotedName := mailid.QuoteDisplayName(name)
				encodedParts = append(encodedParts, fmt.Sprintf("%s %s", quotedName, addr))
			}
		} else {
			encodedParts = append(encodedParts, p)
		}
	}
	return strings.Join(encodedParts, ", ")
}

func sanitizeMessageIDAddr(fromEmail string) string {
	cleaned := sanitizeHeaderValue(fromEmail)
	if cleaned != "" {
		if extracted := mailid.ExtractMsgIDs(cleaned); len(extracted) > 0 {
			cleaned = extracted[0]
		} else {
			cleaned = mailid.CleanMsgID(cleaned)
		}
	}
	if cleaned == "" || !strings.Contains(cleaned, "@") || strings.ContainsAny(cleaned, " \t<>") {
		return "dev@undined.local"
	}
	return cleaned
}

func normalizeMessageIDParams(ts time.Time, seq int, fromEmail string) (time.Time, int, string) {
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	if seq <= 0 {
		seq = 1
	}
	return ts.UTC(), seq, sanitizeMessageIDAddr(fromEmail)
}

// GenerateGitSendEmailMessageID generates a deterministic git-send-email style Message-ID:
// <YYYYMMDDHHMMSS.<token>-<seq>-<fromEmail>>.
func GenerateGitSendEmailMessageID(ts time.Time, token int, seq int, fromEmail string) string {
	ts, seq, addr := normalizeMessageIDParams(ts, seq, fromEmail)
	if token < 0 {
		token = -token
	}
	return fmt.Sprintf("<%s.%05d-%d-%s>", ts.Format("20060102150405"), token%100000, seq, addr)
}

// RandomTestSeriesTag returns 8 lowercase hex characters identifying a single TestSendSelf run.
func RandomTestSeriesTag() string {
	return hex.EncodeToString(randomBytes(4))
}

// GenerateTestSeriesMessageID generates an isolated Message-ID for self-test dry-runs:
// <YYYYMMDDHHMMSS.test.<runTag>-<seq>-<fromEmail>>.
func GenerateTestSeriesMessageID(ts time.Time, runTag string, seq int, fromEmail string) string {
	ts, seq, addr := normalizeMessageIDParams(ts, seq, fromEmail)
	tag := strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, runTag)
	if tag == "" {
		tag = RandomTestSeriesTag()
	}
	return fmt.Sprintf("<%s.test.%s-%d-%s>", ts.Format("20060102150405"), tag, seq, addr)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	// crypto/rand.Read never returns an error on supported platforms (Go 1.24+).
	_, _ = rand.Read(b)
	return b
}

// RandomSeriesToken returns a cryptographically random 5-digit integer in [10000, 99999]
// suitable for git-send-email style Message-IDs.
func RandomSeriesToken() int {
	b := randomBytes(4)
	return 10000 + int(binary.BigEndian.Uint32(b)%90000)
}

func resolveFromHeader(cfg *config.Config, customFrom string, fallbackDefaultEmail bool) (string, string) {
	fromEmail := ""
	fromName := ""
	if cfg != nil {
		fromEmail = sanitizeHeaderValue(cfg.EffectiveSenderEmail())
		fromName = sanitizeHeaderValue(cfg.SMTP.FromName)
	}
	if fromEmail == "" && fallbackDefaultEmail {
		fromEmail = constants.DefaultFromEmail
	}

	if cleanCustom := sanitizeHeaderValue(customFrom); cleanCustom != "" {
		return encodeAddressList(cleanCustom), fromEmail
	}
	if fromName != "" {
		return encodeAddressList(fmt.Sprintf("%s <%s>", fromName, fromEmail)), fromEmail
	}
	return fromEmail, fromEmail
}

// BuildPlainTextMessage constructs a strict 8-bit UTF-8 plain-text RFC 5322 email
// preserving tabs and line breaks verbatim, returning the raw message and its Message-ID.
func BuildPlainTextMessage(cfg *config.Config, opts PlainTextMessageOptions) (string, string) {
	fromHdr, fromEmail := resolveFromHeader(cfg, opts.CustomFrom, true)

	toAddr := encodeAddressList(opts.To)
	ccAddr := encodeAddressList(opts.Cc)
	subject := encodeHeaderValue(opts.Subject)
	inReplyTo := sanitizeHeaderValue(opts.InReplyTo)
	references := sanitizeHeaderValue(opts.References)

	dateVal := opts.Date
	if dateVal.IsZero() {
		dateVal = time.Now()
	}
	dateStr := dateVal.Format("Mon, 02 Jan 2006 15:04:05 -0700")

	msgID := sanitizeHeaderValue(opts.MessageID)
	if cleaned := mailid.CleanMsgID(msgID); cleaned != "" {
		msgID = "<" + cleaned + ">"
	} else {
		msgID = GenerateGitSendEmailMessageID(dateVal, RandomSeriesToken(), 1, fromEmail)
	}

	lines := []string{
		fmt.Sprintf("From: %s", fromHdr),
		fmt.Sprintf("To: %s", toAddr),
	}
	if strings.TrimSpace(ccAddr) != "" {
		lines = append(lines, fmt.Sprintf("Cc: %s", ccAddr))
	}
	lines = append(lines,
		fmt.Sprintf("Subject: %s", subject),
		fmt.Sprintf("Date: %s", dateStr),
		fmt.Sprintf("Message-ID: %s", msgID),
		fmt.Sprintf("X-Mailer: %s", constants.DefaultXMailer),
	)

	if strings.TrimSpace(inReplyTo) != "" {
		if cleanedInReply := mailid.CleanMsgID(inReplyTo); cleanedInReply != "" {
			lines = append(lines, fmt.Sprintf("In-Reply-To: <%s>", cleanedInReply))
		}
	}
	if strings.TrimSpace(references) != "" {
		lines = append(lines, fmt.Sprintf("References: %s", strings.TrimSpace(references)))
	}

	for _, hdr := range opts.ExtraHeaders {
		name := sanitizeHeaderValue(hdr.Name)
		val := sanitizeHeaderValue(hdr.Value)
		if name == "" || strings.Contains(name, ":") {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %s", name, val))
	}

	lines = append(lines,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: 8bit",
		"",
	)

	headerBlock := strings.Join(lines, "\r\n") + "\r\n"
	body := opts.Body
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return headerBlock + body, msgID
}

// BuildMessage constructs an RFC822 email enforcing LKML plaintext rules and project identity.
func BuildMessage(cfg *config.Config, toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom string) string {
	return BuildMessageWithAttachments(cfg, toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom, nil)
}

// BuildMessageWithAttachments constructs an RFC822 email. When attachments is empty,
// it emits a strict 8-bit text/plain email; when attachments are present, it emits an
// RFC 2046 multipart/mixed email with a UTF-8 8-bit text/plain part followed by
// base64-encoded attachment parts.
func BuildMessageWithAttachments(cfg *config.Config, toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom string, attachments []Attachment) string {
	fromHdr, _ := resolveFromHeader(cfg, customFrom, cfg == nil)

	toAddr = encodeAddressList(toAddr)
	ccAddr = encodeAddressList(ccAddr)
	subject = encodeHeaderValue(subject)
	inReplyTo = sanitizeHeaderValue(inReplyTo)
	references = sanitizeHeaderValue(references)

	dateStr := time.Now().Format("Mon, 02 Jan 2006 15:04:05 -0700")

	rnd := randomBytes(8)
	host := ""
	if cfg != nil {
		host = cfg.General.Host
	}
	if host == "" || host == "127.0.0.1" || host == "localhost" {
		host = "undined.local"
	}
	msgID := fmt.Sprintf("<undine-%d-%s@%s>", time.Now().UnixNano(), hex.EncodeToString(rnd), host)

	lines := []string{
		fmt.Sprintf("From: %s", fromHdr),
		fmt.Sprintf("To: %s", toAddr),
	}
	if strings.TrimSpace(ccAddr) != "" {
		lines = append(lines, fmt.Sprintf("Cc: %s", ccAddr))
	}
	lines = append(lines,
		fmt.Sprintf("Subject: %s", subject),
		fmt.Sprintf("Date: %s", dateStr),
		fmt.Sprintf("Message-ID: %s", msgID),
		fmt.Sprintf("X-Mailer: %s", constants.DefaultXMailer),
	)

	if strings.TrimSpace(inReplyTo) != "" {
		if cleanedInReply := mailid.CleanMsgID(inReplyTo); cleanedInReply != "" {
			lines = append(lines, fmt.Sprintf("In-Reply-To: <%s>", cleanedInReply))
		}
	}
	if strings.TrimSpace(references) != "" {
		lines = append(lines, fmt.Sprintf("References: %s", strings.TrimSpace(references)))
	}

	if len(attachments) == 0 {
		lines = append(lines,
			"MIME-Version: 1.0",
			"Content-Type: text/plain; charset=utf-8",
			"Content-Transfer-Encoding: 8bit",
			"",
			bodyText,
		)
		return strings.Join(lines, "\r\n") + "\r\n"
	}

	bndBytes := randomBytes(16)
	boundary := fmt.Sprintf("----=_UndinePart_%s", hex.EncodeToString(bndBytes))

	normalizedBody := strings.ReplaceAll(bodyText, "\r\n", "\n")
	normalizedBody = strings.ReplaceAll(normalizedBody, "\n", "\r\n")

	lines = append(lines,
		"MIME-Version: 1.0",
		fmt.Sprintf(`Content-Type: multipart/mixed; boundary="%s"`, boundary),
		"",
		"This is a multi-part message in MIME format.",
		"--"+boundary,
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: 8bit",
		"",
		normalizedBody,
	)

	for idx, att := range attachments {
		contentType := sanitizeContentType(att.ContentType, att.FileName, att.Data)
		safeName := parser.SanitizeAttachmentFileName(att.FileName, idx, contentType)
		partContentType := mime.FormatMediaType(contentType, map[string]string{"name": safeName})
		if partContentType == "" {
			partContentType = fmt.Sprintf(`%s; name="%s"`, contentType, safeName)
		}
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": safeName})
		if disposition == "" {
			disposition = fmt.Sprintf(`attachment; filename="%s"`, safeName)
		}

		lines = append(lines,
			"--"+boundary,
			"Content-Type: "+partContentType,
			"Content-Disposition: "+disposition,
			"Content-Transfer-Encoding: base64",
			"",
			wrapBase64CRLF(att.Data),
		)
	}

	lines = append(lines, "--"+boundary+"--")
	return strings.Join(lines, "\r\n") + "\r\n"
}
