package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"undined-go/internal/constants"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/parser"
)

// InvalidParamsError indicates invalid MCP tool arguments mapping to JSON-RPC -32602.
type InvalidParamsError = service.InvalidParamsError

func newInvalidParamsError(format string, args ...any) error {
	return service.NewInvalidParamsError(format, args...)
}

// ValidateTagKeyword validates a tag string against RFC 3501 flag-keyword constraints.
func ValidateTagKeyword(tag string) error {
	return service.ValidateTagKeyword(tag)
}

func sortTagList(tags []string) []string {
	return service.SortTagList(tags)
}

func parseStrictStringArray(args map[string]interface{}, key string) ([]string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case []interface{}:
		out := make([]string, 0, len(v))
		for i, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, true, newInvalidParamsError("%s[%d] must be a string", key, i)
			}
			out = append(out, str)
		}
		return out, true, nil
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out, true, nil
	default:
		return nil, true, newInvalidParamsError("%s must be an array of strings", key)
	}
}

func parseStringOrStringArray(args map[string]interface{}, key string) ([]string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, false, nil
		}
		return []string{trimmed}, true, nil
	case []interface{}:
		out := make([]string, 0, len(v))
		for i, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, true, newInvalidParamsError("%s[%d] must be a string", key, i)
			}
			if trimmed := strings.TrimSpace(str); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	default:
		return nil, true, newInvalidParamsError("%s must be a string or an array of strings", key)
	}
}

func formatStringListForLog(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

func getString(args map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if val, ok := args[k]; ok && val != nil {
			if s, ok := val.(string); ok {
				return s
			}
		}
	}
	return ""
}

func getStringPtr(args map[string]interface{}, keys ...string) *string {
	for _, k := range keys {
		if val, ok := args[k]; ok {
			if val == nil {
				return nil
			}
			if s, ok := val.(string); ok {
				return &s
			}
		}
	}
	return nil
}

func getStringSlice(args map[string]interface{}, keys ...string) []string {
	for _, k := range keys {
		val, ok := args[k]
		if !ok || val == nil {
			continue
		}
		switch v := val.(type) {
		case []interface{}:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if str, ok := item.(string); ok {
					if trimmed := strings.TrimSpace(str); trimmed != "" {
						out = append(out, trimmed)
					}
				}
			}
			return out
		case []string:
			out := make([]string, 0, len(v))
			for _, str := range v {
				if trimmed := strings.TrimSpace(str); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			return out
		case string:
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return parser.SplitAddressList(trimmed)
			}
		}
	}
	return make([]string, 0)
}

func getInt(args map[string]interface{}, key string, defVal int) int {
	if val, ok := args[key]; ok && val != nil {
		switch v := val.(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		case json.Number:
			if i, err := v.Int64(); err == nil {
				return int(i)
			}
		case string:
			if i, err := strconv.Atoi(v); err == nil {
				return i
			}
		}
	}
	return defVal
}

func getBool(args map[string]interface{}, key string, defVal bool) bool {
	if val, ok := args[key]; ok && val != nil {
		if b, ok := val.(bool); ok {
			return b
		}
	}
	return defVal
}

func getBoolPtr(args map[string]interface{}, key string) *bool {
	val, ok := args[key]
	if !ok || val == nil {
		return nil
	}
	if b, ok := val.(bool); ok {
		return &b
	}
	return nil
}

func getSlice(args map[string]interface{}, key string) []interface{} {
	if val, ok := args[key]; ok && val != nil {
		if s, ok := val.([]interface{}); ok {
			return s
		}
	}
	return nil
}

func (s *Server) resolveMessage(idOrMsgID string) (*database.Message, error) {
	return s.messageService().ResolveAndHydrateFromDisk(idOrMsgID)
}

func (s *Server) resolveMessageNoHydrate(idOrMsgID string) (*database.Message, error) {
	return s.messageService().ResolveMessageNoHydrate(idOrMsgID)
}

func (s *Server) hydrateMessageBody(m *database.Message) {
	s.messageService().HydrateBodyFromDisk(m)
}

// tryHydrateFromLocalDisk hydrates a message's plaintext body strictly from its local Maildir
// file if present on disk, never performing any IMAP network request. It reports whether the
// message body is locally hydrated.
func (s *Server) tryHydrateFromLocalDisk(m *database.Message) bool {
	if m == nil {
		return false
	}
	if m.BodyPlain != "" {
		return true
	}
	if m.FilePath == "" {
		return false
	}
	data, err := os.ReadFile(m.FilePath)
	if err != nil {
		return false
	}
	parsed, err := parser.ParseEmail(data)
	if err != nil {
		return false
	}
	m.BodyPlain = parsed.BodyPlain
	if m.BodyPlain != "" && s.DB != nil {
		// Best-effort local cache write; returning hydrated body does not depend on persisting it.
		_ = s.DB.UpdateMessageSubjectAndBody(m.ID, m.Subject, m.BodyPlain)
	}
	return true
}

func (s *Server) selfAddressSet() map[string]struct{} {
	return s.messageService().SelfAddressSet()
}

func normalizeLowerSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	return set
}

func tagsMatchFilters(tags []string, hasTagSet, withoutTagSet map[string]struct{}) bool {
	if len(hasTagSet) > 0 {
		matched := false
		for _, t := range tags {
			if _, ok := hasTagSet[strings.ToLower(t)]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(withoutTagSet) > 0 {
		for _, t := range tags {
			if _, ok := withoutTagSet[strings.ToLower(t)]; ok {
				return false
			}
		}
	}
	return true
}

func (s *Server) expandAddressTerms(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	add := func(addr string) {
		lower := strings.ToLower(strings.TrimSpace(addr))
		if lower == "" {
			return
		}
		if _, dup := seen[lower]; dup {
			return
		}
		seen[lower] = struct{}{}
		out = append(out, lower)
	}
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if strings.EqualFold(trimmed, "self") || strings.EqualFold(trimmed, "me") {
			for _, selfAddr := range s.messageService().SelfAddresses() {
				add(selfAddr)
			}
			continue
		}
		add(trimmed)
	}
	return out
}

func matchesAddressTerms(haystacks, terms []string) bool {
	hasTerm := false
	for _, term := range terms {
		lowerTerm := strings.ToLower(strings.TrimSpace(term))
		if lowerTerm == "" {
			continue
		}
		hasTerm = true
		for _, h := range haystacks {
			if strings.Contains(strings.ToLower(h), lowerTerm) {
				return true
			}
		}
	}
	return !hasTerm
}

func (s *Server) buildWebURL(fragment string) string {
	host := constants.DefaultHost
	port := constants.DefaultPort
	if s.Config != nil {
		if strings.TrimSpace(s.Config.General.Host) != "" {
			host = strings.TrimSpace(s.Config.General.Host)
		}
		if s.Config.General.Port > 0 {
			port = s.Config.General.Port
		}
	}
	if !strings.HasPrefix(fragment, "/") {
		fragment = "/" + fragment
	}
	return fmt.Sprintf("http://%s:%d%s", host, port, fragment)
}

func isPathWithin(path, baseDir string) bool {
	if path == "" || baseDir == "" {
		return false
	}
	rel, err := filepath.Rel(baseDir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

var (
	trailerLineRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*):\s+(.+)$`)
	diffstatRowRe = regexp.MustCompile(`^\s+\S.*\s\|\s+(?:\d+\s*[+-]*|Bin\s+.*)$`)
	diffstatSumRe = regexp.MustCompile(`^\s*\d+\s+files?\s+changed\b`)
)

var canonicalTrailerKeys = map[string]string{
	"fixes":           "Fixes",
	"signed-off-by":   "Signed-off-by",
	"reviewed-by":     "Reviewed-by",
	"acked-by":        "Acked-by",
	"tested-by":       "Tested-by",
	"reported-by":     "Reported-by",
	"suggested-by":    "Suggested-by",
	"co-developed-by": "Co-developed-by",
	"link":            "Link",
	"closes":          "Closes",
	"buglink":         "BugLink",
	"resolves":        "Resolves",
	"cc":              "Cc",
	"base-commit":     "base-commit",
	"change-id":       "Change-Id",
}

// ComputeThreadID computes a deterministic short thread identifier from a canonical root Message-ID.
func ComputeThreadID(rootMsgID string) string {
	clean := parser.CleanMsgID(rootMsgID)
	if clean == "" {
		clean = strings.TrimSpace(rootMsgID)
	}
	sum := sha256.Sum256([]byte(clean))
	return "thr_" + hex.EncodeToString(sum[:])[:8]
}

func resolveMessageRootID(m *database.Message) string {
	if m == nil {
		return ""
	}
	if refs := parser.ExtractMsgIDs(m.ReferencesHeader); len(refs) > 0 {
		return refs[0]
	}
	if inReplies := parser.ExtractMsgIDs(m.InReplyTo); len(inReplies) > 0 {
		return inReplies[0]
	}
	if clean := parser.CleanMsgID(m.MessageID); clean != "" {
		return clean
	}
	return fmt.Sprintf("local-%d", m.ID)
}

func isReplySubject(subject string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(subject)), "re:")
}

func findDiffStartLine(lines []string) int {
	for i, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			return i
		}
		if strings.HasPrefix(line, "Index: ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "====") {
			return i
		}
		if (strings.HasPrefix(line, "--- a/") || strings.HasPrefix(line, "--- /dev/null")) &&
			i+1 < len(lines) && (strings.HasPrefix(lines[i+1], "+++ b/") || strings.HasPrefix(lines[i+1], "+++ /dev/null")) {
			return i
		}
	}
	return -1
}

// StripUnifiedDiff removes unified diff hunks starting at the first unquoted diff header
// while preserving commit message text, trailers, and diffstat intact.
func StripUnifiedDiff(body string) string {
	if body == "" {
		return ""
	}
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	diffIdx := findDiffStartLine(lines)
	if diffIdx == -1 {
		return body
	}
	kept := strings.TrimRight(strings.Join(lines[:diffIdx], "\n"), "\n")
	if kept != "" {
		return kept + "\n"
	}
	return ""
}

// ExtractEmailTrailers extracts recognized kernel commit/review trailers (Fixes, Reviewed-by,
// Acked-by, Reported-by, Cc-stable, etc.) from non-quoted text preceding any unified diff.
func ExtractEmailTrailers(body string) map[string][]string {
	result := make(map[string][]string)
	if body == "" {
		return result
	}
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	endIdx := len(lines)
	if diffIdx := findDiffStartLine(lines); diffIdx != -1 {
		endIdx = diffIdx
	}

	seen := make(map[string]map[string]struct{})
	addTrailer := func(key, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		if seen[key] == nil {
			seen[key] = make(map[string]struct{})
		}
		if _, dup := seen[key][val]; dup {
			return
		}
		seen[key][val] = struct{}{}
		result[key] = append(result[key], val)
	}

	for i := 0; i < endIdx; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "---" || strings.HasPrefix(trimmed, ">") {
			if trimmed == "---" {
				break
			}
			continue
		}
		m := trailerLineRe.FindStringSubmatch(trimmed)
		if len(m) != 3 {
			continue
		}
		canonKey, ok := canonicalTrailerKeys[strings.ToLower(m[1])]
		if !ok {
			continue
		}
		val := strings.TrimSpace(m[2])
		addTrailer(canonKey, val)
		if canonKey == "Cc" {
			lowerVal := strings.ToLower(val)
			if strings.Contains(lowerVal, "stable@vger.kernel.org") || strings.Contains(lowerVal, "stable@kernel.org") {
				addTrailer("Cc-stable", val)
			}
		}
	}

	return result
}

// ExtractDiffstat returns the file change statistics block located between the patch "---"
// separator and the start of the unified diff.
func ExtractDiffstat(body string) string {
	if body == "" {
		return ""
	}
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	diffIdx := findDiffStartLine(lines)
	if diffIdx == -1 {
		diffIdx = len(lines)
	}

	sepIdx := -1
	for i := 0; i < diffIdx; i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			sepIdx = i
			break
		}
	}
	if sepIdx == -1 || sepIdx+1 >= diffIdx {
		return ""
	}

	statLines := make([]string, 0)
	for i := sepIdx + 1; i < diffIdx; i++ {
		line := lines[i]
		if diffstatRowRe.MatchString(line) || diffstatSumRe.MatchString(line) {
			statLines = append(statLines, line)
		}
	}
	return strings.Join(statLines, "\n")
}
