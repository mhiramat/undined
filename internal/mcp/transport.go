package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// JSON-RPC 2.0 Models
type jsonRPCRequest struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method"`
	Params  json.RawMessage  `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Result  interface{}      `json:"result,omitempty"`
	Error   *jsonRPCError    `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type toolCallParams struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
}

// SetLogWriter sets a custom writer for MCP access logs (used for testing).
func (s *Server) SetLogWriter(w io.Writer) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.logWriter = w
}

func (s *Server) writeAccessLog(level, message string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()

	formatted := fmt.Sprintf("%s [%s] [undine.mcp] %s\n",
		time.Now().Format("2006-01-02 15:04:05"), level, message)

	if s.logWriter != nil {
		// Best-effort log sink write; audit logging must not abort tool execution.
		_, _ = s.logWriter.Write([]byte(formatted))
	}

	// Always append to configured log file if available
	logFile := ""
	if s.Config != nil && s.Config.General.LogFile != "" {
		logFile = s.Config.General.LogFile
	} else {
		// Best-effort home lookup; fall back to skipping file log when HOME is unset.
		home, _ := os.UserHomeDir()
		if home != "" {
			logFile = filepath.Join(home, ".cache", "undined", "undined.log")
		}
	}

	if logFile != "" {
		// Best-effort log file open/write; stdio transport cannot report file-log errors via RPC.
		_ = os.MkdirAll(filepath.Dir(logFile), 0700)
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err == nil {
			defer func() { _ = f.Close() }()
			_, _ = f.WriteString(formatted)
		}
	}
}

// ErrReloadRequested is returned by HandleSTDIOWithOptions when an in-place reload is requested
// between JSON-RPC messages (with zero unread bytes buffered from r).
var ErrReloadRequested = errors.New("mcp stdio reload requested")

// STDIOOptions configures optional reload coordination for HandleSTDIOWithOptions.
type STDIOOptions struct {
	// WaitForReadable, when non-nil, is invoked before reading each JSON-RPC line.
	// Returning ErrReloadRequested aborts the loop cleanly without consuming bytes from r.
	WaitForReadable func(ctx context.Context) error
	// ShouldReload, when non-nil, is checked after writing a response. Returning true
	// causes HandleSTDIOWithOptions to return ErrReloadRequested.
	ShouldReload func() bool
	// UnbufferedRead reads one byte at a time up to '\n' instead of using bufio.Scanner
	// so no bytes from subsequent lines are buffered in userspace across an execve reload.
	UnbufferedRead bool
}

const maxSTDIOLineBytes = 16 * 1024 * 1024

func readLineUnbuffered(r io.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	var single [1]byte
	for {
		n, err := r.Read(single[:])
		if n > 0 {
			if single[0] == '\n' {
				return line, nil
			}
			if len(line) >= maxBytes {
				return nil, bufio.ErrTooLong
			}
			line = append(line, single[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return line, nil
			}
			return nil, err
		}
	}
}

// HandleSTDIO reads newline-delimited JSON-RPC requests from r and writes responses to w.
func (s *Server) HandleSTDIO(ctx context.Context, r io.Reader, w io.Writer) error {
	return s.HandleSTDIOWithOptions(ctx, r, w, STDIOOptions{})
}

// HandleSTDIOWithOptions reads newline-delimited JSON-RPC requests from r and writes responses to w,
// supporting optional reload coordination between messages.
func (s *Server) HandleSTDIOWithOptions(ctx context.Context, r io.Reader, w io.Writer, opts STDIOOptions) error {
	var scanner *bufio.Scanner
	if !opts.UnbufferedRead {
		scanner = bufio.NewScanner(r)
		buf := make([]byte, 64*1024)
		scanner.Buffer(buf, maxSTDIOLineBytes)
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if opts.WaitForReadable != nil {
			if err := opts.WaitForReadable(ctx); err != nil {
				return err
			}
		}

		var rawLine []byte
		if opts.UnbufferedRead {
			var err error
			rawLine, err = readLineUnbuffered(r, maxSTDIOLineBytes)
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		} else {
			if !scanner.Scan() {
				return scanner.Err()
			}
			rawLine = scanner.Bytes()
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 {
			continue
		}

		s.handleSTDIOLine(ctx, line, w)

		if opts.ShouldReload != nil && opts.ShouldReload() {
			return ErrReloadRequested
		}
	}
}

func (s *Server) handleSTDIOLine(ctx context.Context, line []byte, w io.Writer) {
	var req jsonRPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		errResp := jsonRPCResponse{
			JSONRPC: "2.0",
			Error: &jsonRPCError{
				Code:    -32700,
				Message: "Parse error",
			},
		}
		s.writeJSON(w, errResp)
		return
	}

	// Notifications (no ID) do not receive a response
	if req.ID == nil {
		// E.g. notifications/initialized
		return
	}

	switch req.Method {
	case "initialize":
		resp := jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]interface{}{
					"prompts":   map[string]interface{}{"listChanged": false},
					"resources": map[string]interface{}{"listChanged": false, "subscribe": false},
					"tools":     map[string]interface{}{"listChanged": false},
				},
				"serverInfo": map[string]interface{}{
					"name":    "undined",
					"version": "0.1",
				},
			},
		}
		s.writeJSON(w, resp)

	case "ping":
		resp := jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]interface{}{},
		}
		s.writeJSON(w, resp)

	case "tools/list":
		resp := jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"tools": s.getToolsList(),
			},
		}
		s.writeJSON(w, resp)

	case "tools/call":
		var p toolCallParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp := jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &jsonRPCError{
					Code:    -32602,
					Message: "Invalid request parameters",
				},
			}
			s.writeJSON(w, resp)
			return
		}

		result, err := s.CallTool(ctx, p.Name, p.Arguments)
		if err != nil {
			var invalidErr *InvalidParamsError
			if errors.As(err, &invalidErr) {
				resp := jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error: &jsonRPCError{
						Code:    -32602,
						Message: invalidErr.Message,
					},
				}
				s.writeJSON(w, resp)
				return
			}
			// Tool not found or execution failure
			resp := jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]interface{}{
					"content": []map[string]interface{}{
						{
							"type": "text",
							"text": err.Error(),
						},
					},
					"isError": true,
				},
			}
			s.writeJSON(w, resp)
			return
		}

		// Format standard MCP tool response
		var textContent string
		if b, err := json.MarshalIndent(result, "", "  "); err == nil {
			textContent = string(b)
		} else {
			textContent = fmt.Sprint(result)
		}

		resp := jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"content": []map[string]interface{}{
					{
						"type": "text",
						"text": textContent,
					},
				},
				"isError": false,
				"structuredContent": map[string]interface{}{
					"result": result,
				},
			},
		}
		s.writeJSON(w, resp)

	default:
		resp := jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &jsonRPCError{
				Code:    -32601,
				Message: fmt.Sprintf("Method not found: %s", req.Method),
			},
		}
		s.writeJSON(w, resp)
	}
}

func (s *Server) writeJSON(w io.Writer, v interface{}) {
	b, err := json.Marshal(v)
	if err == nil {
		b = append(b, '\n')
		// Best-effort stdio write; scanner EOF or pipe closure ends the loop cleanly.
		_, _ = w.Write(b)
	}
}
