// Package smtp implements strict plain-text SMTP delivery conforming to LKML requirements.
package smtp

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

// Client handles outgoing email delivery via strict plaintext SMTP.
type Client struct {
	Config  *config.Config
	Maildir *maildir.MaildirStore
	DB      *database.Database
}

// NewClient creates a new SMTP Client.
func NewClient(cfg *config.Config, store *maildir.MaildirStore, db *database.Database) *Client {
	return &Client{
		Config:  cfg,
		Maildir: store,
		DB:      db,
	}
}

func (c *Client) config() *config.Config {
	if c == nil {
		return nil
	}
	return c.Config
}

// BuildPlainTextMessage constructs a strict 8-bit UTF-8 plain-text RFC 5322 email
// preserving tabs and line breaks verbatim, returning the raw message and its Message-ID.
func (c *Client) BuildPlainTextMessage(opts PlainTextMessageOptions) (string, string) {
	return BuildPlainTextMessage(c.config(), opts)
}

// BuildMessage constructs an RFC822 email enforcing LKML plaintext rules and project identity.
func (c *Client) BuildMessage(toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom string) string {
	return BuildMessage(c.config(), toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom)
}

// BuildMessageWithAttachments constructs an RFC822 email.
func (c *Client) BuildMessageWithAttachments(toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom string, attachments []Attachment) string {
	return BuildMessageWithAttachments(c.config(), toAddr, subject, bodyText, ccAddr, inReplyTo, references, customFrom, attachments)
}

func (c *Client) getTLSConfig() *tls.Config {
	cfg := c.Config.SMTP
	tlsConf := &tls.Config{
		ServerName:         cfg.Host,
		InsecureSkipVerify: !cfg.VerifyCert,
	}

	if cfg.VerifyCert && cfg.CACertPath != "" {
		caPath := config.ExpandPath(cfg.CACertPath)
		caCert, err := os.ReadFile(caPath)
		if err == nil {
			caCertPool := x509.NewCertPool()
			caCertPool.AppendCertsFromPEM(caCert)
			tlsConf.RootCAs = caCertPool
		}
	}

	return tlsConf
}

// mailFrom issues a MAIL FROM command. Unlike Go's standard net/smtp.Client.Mail(), which
// unconditionally appends the SMTPUTF8 parameter whenever the server advertises it,
// mailFrom only appends SMTPUTF8 if explicitly configured (use_smtputf8 = true).
// This prevents outgoing mail from being bounced by intermediate relays (e.g., Postfix
// bouncing with "SMTPUTF8 is required, but was not offered by host") when forwarding LKML
// patches to downstream servers (such as vger.kernel.org) that do not support RFC 6531 SMTPUTF8.
func (c *Client) mailFrom(smtpClient *smtp.Client, fromAddr string) error {
	fromAddr = sanitizeHeaderValue(fromAddr)
	if strings.ContainsAny(fromAddr, "\r\n") {
		return errors.New("smtp: A line must not contain CR or LF")
	}

	cleanFrom := strings.Trim(strings.TrimSpace(fromAddr), "<>")

	cmdStr := fmt.Sprintf("MAIL FROM:<%s>", cleanFrom)
	if ok, _ := smtpClient.Extension("8BITMIME"); ok {
		cmdStr += " BODY=8BITMIME"
	}
	if c.Config != nil && c.Config.SMTP.UseSMTPUTF8 {
		if ok, _ := smtpClient.Extension("SMTPUTF8"); ok {
			cmdStr += " SMTPUTF8"
		}
	}

	id, err := smtpClient.Text.Cmd("%s", cmdStr)
	if err != nil {
		return err
	}
	smtpClient.Text.StartResponse(id)
	defer smtpClient.Text.EndResponse(id)
	_, _, err = smtpClient.Text.ReadResponse(250)
	return err
}

func (c *Client) sendRawSMTP(rawEmail string, recipients []string) (string, error) {
	cfg := c.Config.SMTP
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	tlsConf := c.getTLSConfig()
	password := cfg.GetPassword()

	var smtpClient *smtp.Client
	var err error

	useSSL := cfg.UseSSL || (cfg.Port == 465 && !cfg.UseSTARTTLS)
	if useSSL {
		conn, dialErr := tls.Dial("tcp", addr, tlsConf)
		if dialErr != nil {
			return "", fmt.Errorf("TLS connection to %s failed: %w", addr, dialErr)
		}
		smtpClient, err = smtp.NewClient(conn, cfg.Host)
		if err != nil {
			conn.Close()
			return "", fmt.Errorf("SMTP handshake failed: %w", err)
		}
	} else {
		conn, dialErr := net.DialTimeout("tcp", addr, 15*time.Second)
		if dialErr != nil {
			return "", fmt.Errorf("connection to %s failed: %w", addr, dialErr)
		}
		smtpClient, err = smtp.NewClient(conn, cfg.Host)
		if err != nil {
			conn.Close()
			return "", fmt.Errorf("SMTP client initialization failed: %w", err)
		}

		if cfg.UseSTARTTLS {
			ok, _ := smtpClient.Extension("STARTTLS")
			if !ok {
				_ = smtpClient.Close() // best-effort close before refusing plaintext fallback
				return "", fmt.Errorf("SMTP server %s does not advertise STARTTLS; refusing plaintext fallback", addr)
			}
			if err := smtpClient.StartTLS(tlsConf); err != nil {
				_ = smtpClient.Close() // best-effort close on STARTTLS error
				return "", fmt.Errorf("STARTTLS negotiation failed: %w", err)
			}
		}
	}
	defer smtpClient.Close()

	// Authenticate if credentials provided
	if cfg.Username != "" && password != "" {
		auth := smtp.PlainAuth("", cfg.Username, password, cfg.Host)
		if err := smtpClient.Auth(auth); err != nil {
			return "", fmt.Errorf("SMTP authentication failed for user %s: %w", cfg.Username, err)
		}
	}

	// Set From
	fromAddr := cfg.FromEmail
	if err := c.mailFrom(smtpClient, fromAddr); err != nil {
		return "", fmt.Errorf("SMTP MAIL FROM failed: %w", err)
	}

	// Set Recipients
	for _, rcpt := range recipients {
		cleanRcpt := sanitizeHeaderValue(rcpt)
		cleanRcpt = strings.Trim(strings.TrimSpace(cleanRcpt), "<>")
		if cleanRcpt != "" {
			if err := smtpClient.Rcpt(cleanRcpt); err != nil {
				return "", fmt.Errorf("SMTP RCPT TO failed for %s: %w", cleanRcpt, err)
			}
		}
	}

	// Send Data
	w, err := smtpClient.Data()
	if err != nil {
		return "", fmt.Errorf("SMTP DATA command failed: %w", err)
	}

	// Ensure CRLF endings for network wire transmission
	normalized := strings.ReplaceAll(rawEmail, "\r\n", "\n")
	crlfBody := strings.ReplaceAll(normalized, "\n", "\r\n")

	if _, err := w.Write([]byte(crlfBody)); err != nil {
		// Best-effort close on DATA write failure; outer defer closes the TCP connection.
		_ = w.Close()
		return "", fmt.Errorf("failed to write email body to SMTP: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("failed to close SMTP data stream: %w", err)
	}

	// Best-effort QUIT after SMTP DATA succeeded; defer smtpClient.Close() ensures teardown.
	_ = smtpClient.Quit()
	return crlfBody, nil
}

// SendRawMessageNoSave sends raw RFC822 bytes to SMTP recipients without saving a copy into Sent.
func (c *Client) SendRawMessageNoSave(rawEmail string, recipients []string) (bool, string, error) {
	if _, err := c.sendRawSMTP(rawEmail, recipients); err != nil {
		return false, "", err
	}
	return true, "Email sent successfully", nil
}

// SendRawMessage sends raw RFC822 bytes to SMTP recipients and saves a copy into Sent.
func (c *Client) SendRawMessage(rawEmail string, recipients []string) (bool, string, error) {
	crlfBody, err := c.sendRawSMTP(rawEmail, recipients)
	if err != nil {
		return false, "", err
	}

	// Save copy to Sent mailbox
	if c.Maildir != nil && c.DB != nil {
		if err := c.Maildir.EnsureFolder(constants.FolderSent); err != nil {
			log.Printf("Warning: failed to ensure Sent maildir folder: %v", err)
		}
		sentFolder, err := c.DB.GetOrCreateFolder(constants.FolderSent, false)
		if err != nil {
			log.Printf("Warning: failed to get or create Sent database folder: %v", err)
		} else {
			path, err := c.Maildir.AddMessage(constants.FolderSent, []byte(crlfBody), constants.FlagSeen)
			if err != nil {
				log.Printf("Warning: failed to store sent email in maildir: %v", err)
			} else {
				if _, err := mailstore.New(c.DB, c.Maildir).IndexEmailFile(sentFolder.ID, path); err != nil {
					log.Printf("Warning: failed to index sent email into database: %v", err)
				}
			}
		}
	}

	return true, "Email sent successfully", nil
}

// SendMessage builds and sends an email.
func (c *Client) SendMessage(
	toAddr, subject, bodyText string,
	ccAddr, inReplyTo, references string,
) (bool, string, error) {
	return c.SendMessageWithAttachments(toAddr, subject, bodyText, ccAddr, inReplyTo, references, nil)
}

// SendMessageWithAttachments builds and sends an email with optional MIME attachments.
func (c *Client) SendMessageWithAttachments(
	toAddr, subject, bodyText string,
	ccAddr, inReplyTo, references string,
	attachments []Attachment,
) (bool, string, error) {
	raw := c.BuildMessageWithAttachments(toAddr, subject, bodyText, ccAddr, inReplyTo, references, "", attachments)

	var recipients []string
	for _, a := range mailid.SplitAddressList(toAddr) {
		addr := mailid.ExtractMsgIDs(a)
		if len(addr) > 0 {
			recipients = append(recipients, addr[0])
		} else {
			cleaned := strings.TrimSpace(a)
			if cleaned != "" {
				recipients = append(recipients, cleaned)
			}
		}
	}
	for _, a := range mailid.SplitAddressList(ccAddr) {
		addr := mailid.ExtractMsgIDs(a)
		if len(addr) > 0 {
			recipients = append(recipients, addr[0])
		} else {
			cleaned := strings.TrimSpace(a)
			if cleaned != "" {
				recipients = append(recipients, cleaned)
			}
		}
	}

	ok, msg, err := c.SendRawMessage(raw, recipients)
	if err != nil {
		return false, msg, err
	}

	// If this was a reply to an existing message, mark all folder copies replied and discard draft comments
	if inReplyTo != "" && c.DB != nil {
		cleanInReply := mailid.CleanMsgID(inReplyTo)
		origs, _ := c.DB.GetMessagesByMsgID(cleanInReply)
		for _, orig := range origs {
			if orig == nil || orig.FolderName == constants.FolderDrafts || orig.FolderName == constants.FolderSent {
				continue
			}
			_ = c.DB.SetMessageReplied(orig.ID, true)
			if c.Maildir != nil && orig.FilePath != "" {
				newPath, flagErr := c.Maildir.AddFlag(orig.FilePath, constants.FlagReplied)
				if flagErr == nil && newPath != orig.FilePath {
					_ = c.DB.SetMessageFilePath(orig.ID, newPath)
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
				if orig.IMAPUID != nil {
					flagsSlice = append(flagsSlice, `\Answered`)
				} else {
					flagsSlice = append(flagsSlice, constants.FlagReplied)
				}
				_ = c.DB.SetMessageFlags(orig.ID, strings.Join(flagsSlice, " "))
			}
			_, _ = c.DB.DiscardDraftComments(orig.MessageID)
		}
	}

	return ok, msg, nil
}
