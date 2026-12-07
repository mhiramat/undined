// Package mailid provides dependency-free helpers for RFC 5322 Message-ID normalization,
// header decoding, email address parsing/formatting, and shared attachment metadata.
package mailid

import (
	"errors"
	"fmt"
	"mime"
	"net/mail"
	"regexp"
	"strings"
	"unicode"
)

var bracketedMsgIDRegex = regexp.MustCompile(`<([^>]+)>`)

// ExtractedAddress represents a parsed email address and optional display name.
type ExtractedAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// Attachment represents extracted MIME attachment metadata and payload.
type Attachment struct {
	Index       int    `json:"index"`
	FileName    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Payload     []byte `json:"-"`
}

// CleanMsgID strips outer angle brackets and surrounding whitespace from a Message-ID,
// rejecting values containing control characters, NUL bytes, CR/LF, internal angle brackets,
// or internal whitespace.
func CleanMsgID(msgID string) string {
	msgID = strings.TrimSpace(msgID)
	msgID = strings.TrimPrefix(msgID, "<")
	msgID = strings.TrimSuffix(msgID, ">")
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return ""
	}
	for _, r := range msgID {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' || unicode.IsSpace(r) {
			return ""
		}
	}
	return msgID
}

// ExtractMsgIDs extracts a list of clean Message-IDs from header values (such as References or In-Reply-To).
func ExtractMsgIDs(headerVal string) []string {
	if headerVal == "" {
		return nil
	}

	matches := bracketedMsgIDRegex.FindAllStringSubmatch(headerVal, -1)
	if len(matches) > 0 {
		var ids []string
		for _, m := range matches {
			if len(m) > 1 {
				cleaned := CleanMsgID(m[1])
				if cleaned != "" {
					ids = append(ids, cleaned)
				}
			}
		}
		return ids
	}

	// Fallback to whitespace separated tokens
	tokens := strings.Fields(headerVal)
	var ids []string
	for _, tok := range tokens {
		cleaned := CleanMsgID(tok)
		if cleaned != "" {
			ids = append(ids, cleaned)
		}
	}
	return ids
}

// DecodeHeader decodes an RFC 2047 encoded email header value.
func DecodeHeader(hdr string) string {
	if hdr == "" {
		return ""
	}
	dec := new(mime.WordDecoder)
	decoded, err := dec.DecodeHeader(hdr)
	if err == nil {
		return decoded
	}
	return hdr
}

// QuoteDisplayName quotes an email display-name with double quotations according to RFC 5322
// if it contains special characters such as ',', '(', ')', '<', '>', '[', ']', ':', ';', '@', '\\', '.', '"'.
// If the name is already quoted or does not contain special characters, it is returned as is.
func QuoteDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	// If already properly enclosed in double quotes, preserve it
	if len(name) >= 2 && strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) {
		return name
	}
	// RFC 5322 Section 3.2.5 specials that cannot appear in an unquoted atom:
	// specials = ( ) < > [ ] : ; @ \ , . "
	const specials = `(),:;<>@[\]".`
	if strings.ContainsAny(name, specials) {
		escaped := strings.ReplaceAll(name, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		return fmt.Sprintf(`"%s"`, escaped)
	}
	return name
}

// FormatAddress formats a display name and email address into an RFC 5322 address string,
// quoting the display-name with double quotations if it contains special characters such as ',' or '('.
func FormatAddress(name, email string) string {
	email = strings.Trim(strings.TrimSpace(email), "<>")
	name = strings.TrimSpace(name)
	if name == "" {
		if email == "" {
			return ""
		}
		return email
	}
	quotedName := QuoteDisplayName(name)
	return fmt.Sprintf("%s <%s>", quotedName, email)
}

// FormatAddressString formats an address string into an RFC 5322 address, quoting
// the display-name if it contains special characters such as ',' or '('.
func FormatAddressString(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if idx := strings.LastIndex(addr, "<"); idx > 0 && strings.HasSuffix(addr, ">") {
		name := strings.TrimSpace(addr[:idx])
		email := strings.Trim(addr[idx:], "<> ")
		return FormatAddress(name, email)
	}
	return addr
}

// hasAngleAhead checks whether there is an opening '<' before any closing '>' ahead in the runes.
func hasAngleAhead(runes []rune) bool {
	inQ := false
	for _, r := range runes {
		if r == '"' {
			inQ = !inQ
		} else if r == '<' && !inQ {
			return true
		} else if r == '>' && !inQ {
			return false
		}
	}
	return false
}

// SplitAddressList splits a comma-separated RFC 5322 address list while respecting
// double quotes, angle brackets, and unquoted display names containing commas.
func SplitAddressList(addrs string) []string {
	var parts []string
	var curr strings.Builder
	inQuotes := false
	inAngle := false
	escaped := false

	runes := []rune(addrs)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			curr.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && inQuotes {
			curr.WriteRune(r)
			escaped = true
			continue
		}
		if r == '"' {
			inQuotes = !inQuotes
		} else if r == '<' && !inQuotes {
			inAngle = true
		} else if r == '>' && !inQuotes {
			inAngle = false
		} else if (r == ',' || r == ';') && !inQuotes && !inAngle {
			currStr := curr.String()
			hasCompleteAddr := (strings.Contains(currStr, "<") && strings.Contains(currStr, ">")) ||
				strings.Contains(currStr, "@")
			if !hasCompleteAddr && hasAngleAhead(runes[i+1:]) {
				curr.WriteRune(r)
				continue
			}

			if s := strings.TrimSpace(curr.String()); s != "" {
				parts = append(parts, s)
			}
			curr.Reset()
			continue
		}
		curr.WriteRune(r)
	}
	if s := strings.TrimSpace(curr.String()); s != "" {
		parts = append(parts, s)
	}
	return parts
}

// ParseAddressList parses an RFC 5322 address list, handling unquoted display-names
// containing commas or parentheses before angle-addr.
func ParseAddressList(header string) ([]*mail.Address, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return nil, nil
	}

	parts := SplitAddressList(header)
	var addrs []*mail.Address
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if idx := strings.LastIndex(p, "<"); idx > 0 && strings.HasSuffix(p, ">") {
			name := strings.TrimSpace(p[:idx])
			email := strings.Trim(p[idx:], "<> ")
			name = strings.Trim(name, `"`)
			addrs = append(addrs, &mail.Address{
				Name:    name,
				Address: email,
			})
		} else if parsed, err := mail.ParseAddress(p); err == nil {
			addrs = append(addrs, parsed)
		} else if strings.Contains(p, "@") {
			clean := strings.Trim(p, "<> ")
			addrs = append(addrs, &mail.Address{
				Address: clean,
			})
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("mail: no valid addresses found")
	}
	return addrs, nil
}

// ExtractAddresses parses one or more RFC 5322 header strings (such as To or Cc)
// and extracts all valid, de-duplicated email addresses and names.
func ExtractAddresses(headers ...string) []ExtractedAddress {
	results := make([]ExtractedAddress, 0)
	seen := make(map[string]int) // address -> index in results

	for _, header := range headers {
		if strings.TrimSpace(header) == "" {
			continue
		}

		addrs, err := ParseAddressList(header)
		if err != nil {
			// Fallback: split by comma or newline and try parsing individually
			parts := strings.FieldsFunc(header, func(r rune) bool {
				return r == ',' || r == '\n' || r == '\r' || r == ';'
			})
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				if parsed, err := mail.ParseAddress(p); err == nil {
					addrs = append(addrs, parsed)
				} else {
					cleaned := strings.Trim(p, "<>")
					if strings.Contains(cleaned, "@") {
						addrs = append(addrs, &mail.Address{
							Address: cleaned,
						})
					}
				}
			}
		}

		for _, addr := range addrs {
			cleanEmail := strings.ToLower(strings.TrimSpace(addr.Address))
			cleanEmail = strings.Trim(cleanEmail, "<>")
			if cleanEmail == "" || !strings.Contains(cleanEmail, "@") {
				continue
			}
			name := DecodeHeader(strings.TrimSpace(addr.Name))
			name = strings.Trim(name, `"'`)

			if idx, exists := seen[cleanEmail]; exists {
				if name != "" && results[idx].Name == "" {
					results[idx].Name = name
				}
			} else {
				seen[cleanEmail] = len(results)
				results = append(results, ExtractedAddress{
					Name:    name,
					Address: cleanEmail,
				})
			}
		}
	}

	return results
}
