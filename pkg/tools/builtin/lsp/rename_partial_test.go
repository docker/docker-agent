package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

type renameMessageWriter struct {
	bytes.Buffer
}

func (*renameMessageWriter) Close() error { return nil }

func registeredRename(t *testing.T, toolset *ToolSet, file, newName string) func(context.Context) (*tools.ToolCallResult, error) {
	t.Helper()
	catalog, err := toolset.Tools(t.Context())
	require.NoError(t, err)
	i := slices.IndexFunc(catalog, func(tool tools.Tool) bool { return tool.Name == ToolNameLSPRename })
	require.GreaterOrEqual(t, i, 0)
	args, err := json.Marshal(RenameArgs{PositionArgs: PositionArgs{File: file, Line: 1, Character: 1}, NewName: newName})
	require.NoError(t, err)
	call := tools.ToolCall{Function: tools.FunctionCall{Name: ToolNameLSPRename, Arguments: string(args)}}
	return func(ctx context.Context) (*tools.ToolCallResult, error) {
		return catalog[i].Handler(ctx, call, tools.NopRuntime{})
	}
}

func TestRenameReportsPartialWorkspaceEdit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		uriFailure    bool
		mapFailure    bool
		mapSuccess    bool
		noChanges     bool
		repeatedEdits bool
		emptyEdits    bool
		firstFailure  bool
		success       bool
	}{
		{name: "missing file after successful edit"},
		{name: "repeated file edits before failure", repeatedEdits: true},
		{name: "empty edit before failure", emptyEdits: true},
		{name: "invalid URI after successful edit", uriFailure: true},
		{name: "changes map fails after document edit", mapFailure: true},
		{name: "changes map has invalid URI after document edit", uriFailure: true, mapFailure: true},
		{name: "first document fails", firstFailure: true},
		{name: "all edits succeed", success: true},
		{name: "changes map succeeds", mapSuccess: true, success: true},
		{name: "no changes", noChanges: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			a := filepath.Join(dir, "first.go")
			b := filepath.Join(dir, "missing.go")
			c := filepath.Join(dir, "last.go")
			require.NoError(t, os.WriteFile(a, []byte("old\n"), 0o600))
			require.NoError(t, os.WriteFile(c, []byte("old\n"), 0o600))
			uriA, uriB, uriC := pathToURI(a), pathToURI(b), pathToURI(c)
			if tc.uriFailure {
				uriB = "https://example.com/missing.go"
			}
			edit := []lspTextEdit{{Range: lspRange{End: lspPosition{Character: 3}}, NewText: "new"}}
			doc := func(uri string) lspTextDocumentEdit {
				return lspTextDocumentEdit{TextDocument: lspVersionedTextDocumentIdentifier{URI: uri}, Edits: edit}
			}
			workspace := lspWorkspaceEdit{DocumentChanges: []lspTextDocumentEdit{doc(uriA), doc(uriB), doc(uriC)}}
			// No map edits should be attempted if the ordered edit list fails.
			workspace.Changes = map[string][]lspTextEdit{uriC: edit}
			if tc.mapFailure {
				workspace.DocumentChanges = []lspTextDocumentEdit{doc(uriA)}
				workspace.Changes = map[string][]lspTextEdit{uriB: edit}
			}
			if tc.firstFailure {
				workspace.DocumentChanges = []lspTextDocumentEdit{doc(uriB), doc(uriA), doc(uriC)}
			}
			if tc.success {
				workspace.DocumentChanges = []lspTextDocumentEdit{doc(uriA), doc(uriC)}
				workspace.Changes = nil
			}
			if tc.mapSuccess {
				workspace = lspWorkspaceEdit{Changes: map[string][]lspTextEdit{uriA: edit, uriC: edit}}
			}
			wantA := "new\n"
			wantChanges := 1
			if tc.repeatedEdits {
				second := doc(uriA)
				second.Edits = []lspTextEdit{
					{Range: lspRange{End: lspPosition{Character: 1}}, NewText: "N"},
					{Range: lspRange{Start: lspPosition{Character: 2}, End: lspPosition{Character: 3}}, NewText: "W"},
				}
				workspace.DocumentChanges = []lspTextDocumentEdit{doc(uriA), second, doc(uriB), doc(uriC)}
				wantA = "NeW\n"
				wantChanges = 3
			}
			if tc.emptyEdits {
				empty := doc(uriC)
				empty.Edits = []lspTextEdit{}
				workspace.DocumentChanges = []lspTextDocumentEdit{empty, doc(uriA), doc(uriB)}
			}
			if tc.noChanges {
				workspace = lspWorkspaceEdit{}
			}
			response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": workspace})
			require.NoError(t, err)
			serverInput := &renameMessageWriter{}
			toolset := New("unused", nil, nil, dir)
			h := toolset.handler
			h.initialized.Store(true)
			h.stdin = serverInput
			h.stdout = bufio.NewReader(bytes.NewBufferString(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(response), response)))
			h.openFiles[uriA] = 1
			if tc.emptyEdits {
				h.openFiles[uriC] = 1
			}

			result, err := registeredRename(t, toolset, a, "new")(t.Context())
			require.NoError(t, err)
			content, err := os.ReadFile(a)
			require.NoError(t, err)
			last, err := os.ReadFile(c)
			require.NoError(t, err)
			if tc.firstFailure || tc.noChanges {
				require.Equal(t, "old\n", string(content))
			} else {
				require.Equal(t, wantA, string(content))
			}
			switch {
			case tc.success:
				require.Equal(t, "new\n", string(last))
				assert.False(t, result.IsError)
				assert.Contains(t, result.Output, "Renamed to 'new'")
				assert.Contains(t, result.Output, "Modified 2 file(s)")
			case tc.noChanges:
				require.Equal(t, "old\n", string(last))
				assert.False(t, result.IsError)
				assert.Equal(t, "No changes were needed", result.Output)
			default:
				require.Equal(t, "old\n", string(last))
				assert.True(t, result.IsError)
				assert.Contains(t, result.Output, "Failed to apply changes")
				if tc.uriFailure {
					assert.Contains(t, result.Output, "not a file URI")
				} else {
					assert.Contains(t, result.Output, "Failed to apply changes to "+b+": failed to read file:")
				}
				assert.NotContains(t, result.Output, "Renamed to 'new'")
				assert.NotContains(t, result.Output, c)
				if tc.firstFailure {
					assert.NotContains(t, result.Output, "Modified")
				} else {
					assert.Contains(t, result.Output, "Modified 1 file(s)")
					assert.Contains(t, result.Output, fmt.Sprintf("- %s (%d change(s))", a, wantChanges))
				}
			}
			// Decode the actual LSP wire messages written by rename.
			reader := &lspHandler{stdout: bufio.NewReader(serverInput)}
			request, err := reader.readMessageLocked()
			require.NoError(t, err)
			assert.Contains(t, string(request), "\"method\":\"textDocument/rename\"")
			if !tc.success {
				if tc.firstFailure || tc.noChanges {
					assert.NotContains(t, result.Output, a)
				}
				assert.Equal(t, 1, h.openFiles[uriA])
				if tc.emptyEdits {
					assert.Equal(t, 1, h.openFiles[uriC])
				}
				_, err = reader.readMessageLocked()
				assert.Error(t, err)
				return
			}
			assert.Contains(t, result.Output, a)
			assert.Equal(t, 2, h.openFiles[uriA])
			message, err := reader.readMessageLocked()
			require.NoError(t, err)
			var notification struct {
				Method string
				Params struct {
					TextDocument struct {
						URI     string
						Version int
					}
					ContentChanges []struct{ Text string }
				}
			}
			require.NoError(t, json.Unmarshal(message, &notification))
			assert.Equal(t, "textDocument/didChange", notification.Method)
			assert.Equal(t, uriA, notification.Params.TextDocument.URI)
			assert.Equal(t, 2, notification.Params.TextDocument.Version)
			require.Len(t, notification.Params.ContentChanges, 1)
			assert.Equal(t, wantA, notification.Params.ContentChanges[0].Text)
			_, err = reader.readMessageLocked()
			assert.Error(t, err)
		})
	}
}

// A server that has answered rename may stop reading its input. Error
// reporting must not make any additional writes to that pipe.
func TestRenamePartialWorkspaceEditDoesNotBlockOnServerInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := filepath.Join(dir, "first.go")
	b := filepath.Join(dir, "missing.go")
	old := bytes.Repeat([]byte("a"), 1<<20)
	require.NoError(t, os.WriteFile(a, old, 0o600))

	uri := pathToURI(a)
	edits := []lspTextEdit{{Range: lspRange{End: lspPosition{Character: 1}}, NewText: "N"}}
	workspace := lspWorkspaceEdit{DocumentChanges: []lspTextDocumentEdit{
		{TextDocument: lspVersionedTextDocumentIdentifier{URI: uri}, Edits: edits},
		{TextDocument: lspVersionedTextDocumentIdentifier{URI: pathToURI(b)}, Edits: edits},
	}}
	response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": workspace})
	require.NoError(t, err)

	serverInput, clientOutput, err := os.Pipe()
	require.NoError(t, err)
	clientInput, serverOutput, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = clientOutput.Close()
		_ = serverInput.Close()
		_ = serverOutput.Close()
		_ = clientInput.Close()
	})

	toolset := New("unused", nil, nil, dir)
	h := toolset.handler
	h.initialized.Store(true)
	h.stdin = clientOutput
	h.stdout = bufio.NewReader(clientInput)
	h.openFiles[uri] = 1

	serverResponded := make(chan error, 1)
	go func() {
		server := &lspHandler{stdout: bufio.NewReader(serverInput)}
		request, err := server.readMessageLocked()
		if err != nil {
			serverResponded <- err
			return
		}
		if !bytes.Contains(request, []byte(`"method":"textDocument/rename"`)) {
			serverResponded <- errors.New("expected rename request")
			return
		}
		_, err = fmt.Fprintf(serverOutput, "Content-Length: %d\r\n\r\n%s", len(response), response)
		serverResponded <- err
		// Intentionally do not read any further input, including didChange.
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type outcome struct {
		result *tools.ToolCallResult
		err    error
	}
	completed := make(chan outcome, 1)
	rename := registeredRename(t, toolset, a, "N")
	go func() {
		result, err := rename(ctx)
		completed <- outcome{result: result, err: err}
	}()
	select {
	case err := <-serverResponded:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not receive and answer rename")
	}
	cancel()
	select {
	case got := <-completed:
		require.NoError(t, got.err)
		require.True(t, got.result.IsError)
		assert.Contains(t, got.result.Output, "Failed to apply changes to "+b+": failed to read file:")
		assert.Contains(t, got.result.Output, "- "+a+" (1 change(s))")
	case <-time.After(5 * time.Second):
		// Release a blocked writer before failing so no goroutine survives the test.
		_ = serverInput.Close()
		<-completed
		t.Fatal("partial rename blocked writing to server input")
	}
	content, err := os.ReadFile(a)
	require.NoError(t, err)
	old[0] = 'N'
	assert.Equal(t, old, content)
	assert.Equal(t, 1, h.openFiles[uri])
}
