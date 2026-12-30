package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestHandleSTDIOWithOptionsUnbufferedReloadPreservesNextLine(t *testing.T) {
	srv := NewServer(nil, nil, nil, nil, nil)
	input := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n"
	reader := strings.NewReader(input)
	var out bytes.Buffer

	reloadCalls := 0
	err := srv.HandleSTDIOWithOptions(context.Background(), reader, &out, STDIOOptions{
		UnbufferedRead: true,
		ShouldReload: func() bool {
			reloadCalls++
			return reloadCalls == 1
		},
	})
	if !errors.Is(err, ErrReloadRequested) {
		t.Fatalf("HandleSTDIOWithOptions() error = %v, want ErrReloadRequested", err)
	}
	if !strings.Contains(out.String(), `"id":1`) {
		t.Fatalf("stdout = %q, want response for id 1", out.String())
	}
	if strings.Contains(out.String(), `"id":2`) {
		t.Fatalf("stdout = %q, should not have processed id 2 before reload", out.String())
	}

	// Verify the second JSON-RPC line remained completely unread in reader.
	remaining, readErr := io.ReadAll(reader)
	if readErr != nil {
		t.Fatalf("io.ReadAll(remaining) error = %v", readErr)
	}
	wantRemaining := "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n"
	if string(remaining) != wantRemaining {
		t.Fatalf("remaining unread bytes = %q, want %q", string(remaining), wantRemaining)
	}
}

func TestHandleSTDIOWithOptionsWaitForReadableReloadLeavesStreamUntouched(t *testing.T) {
	srv := NewServer(nil, nil, nil, nil, nil)
	input := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n"
	reader := strings.NewReader(input)
	var out bytes.Buffer

	err := srv.HandleSTDIOWithOptions(context.Background(), reader, &out, STDIOOptions{
		UnbufferedRead: true,
		WaitForReadable: func(context.Context) error {
			return ErrReloadRequested
		},
	})
	if !errors.Is(err, ErrReloadRequested) {
		t.Fatalf("HandleSTDIOWithOptions() error = %v, want ErrReloadRequested", err)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", out.String())
	}
	remaining, readErr := io.ReadAll(reader)
	if readErr != nil {
		t.Fatalf("io.ReadAll(remaining) error = %v", readErr)
	}
	if string(remaining) != input {
		t.Fatalf("remaining unread bytes = %q, want %q", string(remaining), input)
	}
}
