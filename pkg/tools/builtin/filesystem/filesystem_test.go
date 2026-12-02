package filesystem

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
	filesystemtypes "github.com/docker/docker-agent/pkg/tools/builtin/filesystem/types"
)

// initGitRepo initializes a git repository in the given directory
// This is needed for go-git's gitignore parsing to work properly
func initGitRepo(t *testing.T, dir string) {
	t.Helper()

	// Create .git directory structure
	gitDir := filepath.Join(dir, ".git")
	require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "objects"), 0o755))

	// Create minimal git config
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte(`[core]
	repositoryformatversion = 0
	filemode = false
	bare = false
`), 0o644))
}

func TestFilesystemTool_DisplayNames(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	all, err := tool.Tools(t.Context())
	require.NoError(t, err)

	for _, tool := range all {
		assert.NotEmpty(t, tool.DisplayName())
		assert.NotEqual(t, tool.Name, tool.DisplayName())
	}
}

func TestFilesystemTool_ResolvePath(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// Test relative path within working directory
	resolvedPath := tool.resolvePath("subdir/file.txt")
	expected := filepath.Join(tmpDir, "subdir", "file.txt")
	assert.Equal(t, expected, resolvedPath)

	// Test "." resolves to working directory
	resolvedPath = tool.resolvePath(".")
	assert.Equal(t, tmpDir, resolvedPath)

	// Test absolute paths are allowed.
	absolute := filepath.Join(t.TempDir(), "hosts")
	resolvedPath = tool.resolvePath(absolute)
	assert.Equal(t, absolute, resolvedPath)
}

// TestFilesystemTool_ResolvePath_ExpandsTilde is a regression test for
// issue #2696: paths starting with "~" or "~/" must be expanded to the
// user's home directory before being used, otherwise read_file (and every
// other filesystem handler) treats them as a literal subdirectory of the
// working directory and fails with "not found".
func TestFilesystemTool_ResolvePath_ExpandsTilde(t *testing.T) {
	homeDir := t.TempDir()
	resetHomeDir(t, homeDir)
	wd := t.TempDir()
	tool := New(wd)

	assert.Equal(t, homeDir, tool.resolvePath("~"))
	assert.Equal(t, filepath.Join(homeDir, "file.txt"), tool.resolvePath("~/file.txt"))
	assert.Equal(t, filepath.Join(homeDir, "a", "b", "c.txt"), tool.resolvePath("~/a/b/c.txt"))

	// A bare "~name" (no separator) is not the home dir: keep it as a
	// literal subdirectory of the working dir so the user can still
	// reference a file/dir whose name happens to start with "~".
	assert.Equal(t, filepath.Join(wd, "~name"), tool.resolvePath("~name"))
}

// TestFilesystemTool_ReadFile_TildePath verifies the end-to-end behaviour:
// read_file with a "~/..." path must succeed and return the file's
// contents. This is the user-visible bug from issue #2696.
func TestFilesystemTool_ReadFile_TildePath(t *testing.T) {
	homeDir := t.TempDir()
	resetHomeDir(t, homeDir)
	wd := t.TempDir()
	tool := New(wd)

	content := "hello from home"
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "note.txt"), []byte(content), 0o644))

	result, err := tool.handleReadFile(t.Context(), ReadFileArgs{Path: "~/note.txt"})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, content, result.Output)
	assert.Equal(t, ReadFileMeta{Path: "~/note.txt", LineCount: 1}, result.Meta)
}

func TestFilesystemTool_WriteFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	testFile := "test.txt"
	content := "Hello, World!"
	result, err := tool.handleWriteFile(t.Context(), WriteFileArgs{
		Path:    testFile,
		Content: content,
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "File written successfully")
	assert.FileExists(t, filepath.Join(tmpDir, testFile))

	writtenContent, err := os.ReadFile(filepath.Join(tmpDir, testFile))
	require.NoError(t, err)
	assert.Equal(t, content, string(writtenContent))
}

func TestFilesystemTool_WriteFile_NestedDirectory(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	nestedFile := "a/b/c/test.txt"
	content := "Hello, nested world!"

	result, err := tool.handleWriteFile(t.Context(), WriteFileArgs{
		Path:    nestedFile,
		Content: content,
	})
	require.NoError(t, err)

	assert.Contains(t, result.Output, "File written successfully")
	assert.FileExists(t, filepath.Join(tmpDir, nestedFile))

	writtenContent, err := os.ReadFile(filepath.Join(tmpDir, nestedFile))
	require.NoError(t, err)
	assert.Equal(t, content, string(writtenContent))

	assert.DirExists(t, filepath.Join(tmpDir, "a"))
	assert.DirExists(t, filepath.Join(tmpDir, "a", "b"))
	assert.DirExists(t, filepath.Join(tmpDir, "a", "b", "c"))
}

func TestFilesystemTool_ReadFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	testFile := "test.txt"
	content := "Hello, World!"
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, testFile), []byte(content), 0o644))

	result, err := tool.handleReadFile(t.Context(), ReadFileArgs{
		Path: testFile,
	})
	require.NoError(t, err)
	assert.Equal(t, content, result.Output)
	assert.Equal(t, ReadFileMeta{Path: testFile, LineCount: 1}, result.Meta)

	result, err = tool.handleReadFile(t.Context(), ReadFileArgs{
		Path: "nonexistent.txt",
	})
	require.NoError(t, err)
	assert.Equal(t, "not found", result.Output)
}

// TestFilesystemTool_ReadFile_LineRange is a regression test for issue
// #3889: read_file must support optional ACP-style line/limit arguments so
// large files stay reachable in ranged chunks, while a path-only call keeps
// returning the exact full content.
func TestFilesystemTool_ReadFile_LineRange(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// Five lines with a final newline, and three lines without one.
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "lines.txt"), []byte("one\ntwo\nthree\nfour\nfive\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "nonewline.txt"), []byte("alpha\nbeta\ngamma"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "empty.txt"), nil, 0o644))

	tests := []struct {
		name          string
		args          ReadFileArgs
		want          string
		wantLineCount int
	}{
		{
			name:          "path only returns exact full content",
			args:          ReadFileArgs{Path: "lines.txt"},
			want:          "one\ntwo\nthree\nfour\nfive\n",
			wantLineCount: 6,
		},
		{
			name:          "head range",
			args:          ReadFileArgs{Path: "lines.txt", Line: new(1), Limit: new(2)},
			want:          "one\ntwo\n",
			wantLineCount: 6,
		},
		{
			name:          "middle range",
			args:          ReadFileArgs{Path: "lines.txt", Line: new(2), Limit: new(2)},
			want:          "two\nthree\n",
			wantLineCount: 6,
		},
		{
			name:          "line without limit reads through EOF",
			args:          ReadFileArgs{Path: "lines.txt", Line: new(4)},
			want:          "four\nfive\n",
			wantLineCount: 6,
		},
		{
			name:          "limit without line starts at the first line",
			args:          ReadFileArgs{Path: "lines.txt", Limit: new(3)},
			want:          "one\ntwo\nthree\n",
			wantLineCount: 6,
		},
		{
			name:          "limit past EOF stops at EOF",
			args:          ReadFileArgs{Path: "nonewline.txt", Line: new(2), Limit: new(99)},
			want:          "beta\ngamma",
			wantLineCount: 3,
		},
		{
			name:          "last line without final newline is byte-exact",
			args:          ReadFileArgs{Path: "nonewline.txt", Line: new(3), Limit: new(1)},
			want:          "gamma",
			wantLineCount: 3,
		},
		{
			name:          "start beyond EOF returns empty output",
			args:          ReadFileArgs{Path: "nonewline.txt", Line: new(42)},
			want:          "",
			wantLineCount: 3,
		},
		{
			name:          "empty file with range returns empty output",
			args:          ReadFileArgs{Path: "empty.txt", Line: new(1), Limit: new(1)},
			want:          "",
			wantLineCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := tool.handleReadFile(t.Context(), tt.args)
			require.NoError(t, err)
			assert.False(t, result.IsError, "unexpected tool error: %s", result.Output)
			assert.Equal(t, tt.want, result.Output)
			// LineCount stays the total file line count, not the returned range.
			assert.Equal(t, ReadFileMeta{Path: tt.args.Path, LineCount: tt.wantLineCount}, result.Meta)
		})
	}
}

// TestFilesystemTool_ReadFile_LineRangeInvalid pins that explicitly invalid
// range values produce a tool error result (never a panic) and that the file
// is not read.
func TestFilesystemTool_ReadFile_LineRangeInvalid(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "lines.txt"), []byte("one\ntwo\n"), 0o644))

	tests := []struct {
		name    string
		args    ReadFileArgs
		wantMsg string
	}{
		{"zero line", ReadFileArgs{Path: "lines.txt", Line: new(0)}, "invalid line 0"},
		{"negative line", ReadFileArgs{Path: "lines.txt", Line: new(-3)}, "invalid line -3"},
		{"zero limit", ReadFileArgs{Path: "lines.txt", Limit: new(0)}, "invalid limit 0"},
		{"negative limit", ReadFileArgs{Path: "lines.txt", Limit: new(-1)}, "invalid limit -1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := tool.handleReadFile(t.Context(), tt.args)
			require.NoError(t, err)
			assert.True(t, result.IsError)
			assert.Contains(t, result.Output, tt.wantMsg)
		})
	}
}

// TestFilesystemTool_ReadFile_LineRangeLongLine exercises the
// bufio.ErrBufferFull path: a line longer than the default reader buffer
// must be returned byte-exact and counted as a single line.
func TestFilesystemTool_ReadFile_LineRangeLongLine(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	longLine := strings.Repeat("x", 20000)
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "long.txt"), []byte("short\n"+longLine+"\nend\n"), 0o644))

	result, err := tool.handleReadFile(t.Context(), ReadFileArgs{Path: "long.txt", Line: new(2), Limit: new(1)})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, longLine+"\n", result.Output)
	assert.Equal(t, ReadFileMeta{Path: "long.txt", LineCount: 4}, result.Meta)
}

// TestFilesystemTool_ReadFile_LineRangeImageRejected pins that images are
// never silently ranged: read_file with line/limit on an image is a clear
// tool error.
func TestFilesystemTool_ReadFile_LineRangeImageRejected(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "test.png"), createTestPNG(t, 10, 10), 0o644))

	result, err := tool.handleReadFile(t.Context(), ReadFileArgs{Path: "test.png", Line: new(1), Limit: new(10)})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "line/limit are only supported for text files")
	assert.Empty(t, result.Images)
}

// TestFilesystemTool_ReadFileSchemaExposesLineRange pins the tool contract:
// the read_file parameter schema must advertise the optional line and limit
// arguments while keeping only path required, and the description must not
// promise complete contents only.
func TestFilesystemTool_ReadFileSchemaExposesLineRange(t *testing.T) {
	t.Parallel()
	tool := New(t.TempDir())

	all, err := tool.Tools(t.Context())
	require.NoError(t, err)

	idx := slices.IndexFunc(all, func(tl tools.Tool) bool { return tl.Name == ToolNameReadFile })
	require.NotEqual(t, -1, idx, "read_file tool must exist")
	readFile := all[idx]

	assert.Contains(t, readFile.Description, "line")
	assert.Contains(t, readFile.Description, "limit")

	data, err := json.Marshal(readFile.Parameters)
	require.NoError(t, err)
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	require.NoError(t, json.Unmarshal(data, &schema))
	assert.Contains(t, schema.Properties, "line")
	assert.Contains(t, schema.Properties, "limit")
	assert.Contains(t, schema.Properties, "path")
	assert.Equal(t, []string{"path"}, schema.Required)
}

func TestFilesystemTool_ReadImageFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// Create a valid PNG file using Go's image library.
	pngData := createTestPNG(t, 10, 10)
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "test.png"), pngData, 0o644))

	result, err := tool.handleReadFile(t.Context(), ReadFileArgs{Path: "test.png"})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Contains(t, result.Output, "test.png")
	require.Len(t, result.Images, 1)
	assert.NotEmpty(t, result.Images[0].Data)
	// Small image should not be resized, so MIME stays as PNG or JPEG (whichever is smaller).
	assert.True(t, result.Images[0].MimeType == "image/png" || result.Images[0].MimeType == "image/jpeg")

	// Verify JPEG detection works too
	jpegData := createTestJPEG(t, 10, 10)
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "test.jpg"), jpegData, 0o644))
	result, err = tool.handleReadFile(t.Context(), ReadFileArgs{Path: "test.jpg"})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	require.Len(t, result.Images, 1)
	assert.NotEmpty(t, result.Images[0].Data)

	// Non-existent image file should return error
	result, err = tool.handleReadFile(t.Context(), ReadFileArgs{Path: "missing.png"})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Equal(t, "not found", result.Output)
}

func TestFilesystemTool_ReadImageFileResizeError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tool := New(dir)
	const name = "chart.png"
	path := filepath.Join(dir, name)
	data := createTestPNG(t, 2, 1)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	readWithError := func(resizeErr error) (*tools.ToolCallResult, error) {
		return tool.readImageFile(path, name, func([]byte, string) (*chat.ImageResizeResult, error) {
			return nil, resizeErr
		})
	}
	policyErr := fmt.Errorf("resize: %w", chat.ErrImageDimensions)
	t.Run("dimension policy", func(t *testing.T) {
		result, err := readWithError(policyErr)
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Output, policyErr.Error())
		assert.Equal(t, ReadFileMeta{Path: name, Error: policyErr.Error()}, result.Meta)
		assert.Empty(t, result.Images)
	})
	t.Run("ordinary error with same text", func(t *testing.T) {
		result, err := readWithError(errors.New(policyErr.Error()))
		require.NoError(t, err)
		assert.False(t, result.IsError)
		assert.Equal(t, ReadFileMeta{Path: name}, result.Meta)
		assert.Equal(t, []tools.ImageContent{{Data: base64.StdEncoding.EncodeToString(data), MimeType: "image/png"}}, result.Images)
	})
}

func TestFilesystemTool_ReadMultipleFiles(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	file1 := "file1.txt"
	file2 := "file2.txt"
	content1 := "Content 1"
	content2 := "Content 2"

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, file1), []byte(content1), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, file2), []byte(content2), 0o644))

	result, err := tool.handleReadMultipleFiles(t.Context(), ReadMultipleFilesArgs{
		Paths: []string{file1, file2},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "=== "+file1+" ===")
	assert.Contains(t, result.Output, content1)
	assert.Contains(t, result.Output, "=== "+file2+" ===")
	assert.Contains(t, result.Output, content2)

	result, err = tool.handleReadMultipleFiles(t.Context(), ReadMultipleFilesArgs{
		Paths: []string{file1, "nonexistent.txt"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, content1)
	assert.Contains(t, result.Output, "not found")
}

func TestFilesystemTool_ListDirectory(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	testFile := "test.txt"
	testDir := "testdir"

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, testFile), []byte("test"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, testDir), 0o755))

	result, err := tool.handleListDirectory(t.Context(), ListDirectoryArgs{
		Path: ".",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "FILE test.txt")
	assert.Contains(t, result.Output, "DIR  testdir")

	result, err = tool.handleListDirectory(t.Context(), ListDirectoryArgs{
		Path: "nonexistent",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Error reading directory")
}

// TestFilesystemTool_ListDirectoryEmpty pins the empty-directory message:
// with an empty Output the runtime substitutes a generic "(no output)"
// placeholder, which models read as a tool failure and retry via shell.
func TestFilesystemTool_ListDirectoryEmpty(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	result, err := tool.handleListDirectory(t.Context(), ListDirectoryArgs{
		Path: ".",
	})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Contains(t, result.Output, "Directory is empty: "+tmpDir)
}

func TestFilesystemTool_ListDirectoryAllEntriesIgnored(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, ".git"), 0o755))
	tool := New(tmpDir, WithIgnoreVCS(true))

	result, err := tool.handleListDirectory(t.Context(), ListDirectoryArgs{
		Path: ".",
	})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Contains(t, result.Output, "no visible entries (1 hidden by ignore patterns)")
	assert.Contains(t, result.Output, tmpDir)
}

func TestFilesystemTool_EditFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	testFile := "test.txt"
	originalContent := "Hello World\nThis is a test\nGoodbye World"
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, testFile), []byte(originalContent), 0o644))

	result, err := tool.handleEditFile(t.Context(), EditFileArgs{
		Path: testFile,
		Edits: []Edit{
			{OldText: "Hello World", NewText: "Hi Universe"},
			{OldText: "Goodbye World", NewText: "See you later"},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "File edited successfully")

	editedContent, err := os.ReadFile(filepath.Join(tmpDir, testFile))
	require.NoError(t, err)
	expected := "Hi Universe\nThis is a test\nSee you later"
	assert.Equal(t, expected, string(editedContent))
	meta, ok := filesystemtypes.DecodeEditFileMeta(result.Meta)
	require.True(t, ok)
	expectedMeta, err := filesystemtypes.NewEditFileMeta(testFile, originalContent, expected)
	require.NoError(t, err)
	assert.Equal(t, expectedMeta, meta)
	result, err = tool.handleEditFile(t.Context(), EditFileArgs{
		Path: testFile,
		Edits: []Edit{
			{
				OldText: "Non-existent text",
				NewText: "Replacement",
			},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "old text not found")
	assert.Nil(t, result.Meta)
}

// Files checked out with CRLF line endings (Git for Windows' default
// core.autocrlf) are read back to the model with CRLF, but models send
// LF-only oldText, so every multi-line edit used to fail with "old text not
// found". The edit now matches with the file's line endings and keeps them.
func TestFilesystemTool_EditFileCRLF(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		original string
		edit     Edit
		want     string
		wantErr  string
	}{
		{
			name:     "LF edit applies to a CRLF file and keeps CRLF",
			original: "package main\r\n\r\nfunc main() {\r\n	println(\"hi\")\r\n}\r\n",
			edit:     Edit{OldText: "func main() {\n	println(\"hi\")", NewText: "func main() {\n	println(\"bye\")\n	println(\"!\")"},
			want:     "package main\r\n\r\nfunc main() {\r\n	println(\"bye\")\r\n	println(\"!\")\r\n}\r\n",
		},
		{
			name:     "CRLF edit still applies as sent",
			original: "a\r\nb\r\nc\r\n",
			edit:     Edit{OldText: "a\r\nb", NewText: "x\r\ny"},
			want:     "x\r\ny\r\nc\r\n",
		},
		{
			name:     "single-line edit in a CRLF file is unchanged",
			original: "a\r\nb\r\n",
			edit:     Edit{OldText: "b", NewText: "B"},
			want:     "a\r\nB\r\n",
		},
		{
			name:     "LF file is not converted",
			original: "a\nb\nc\n",
			edit:     Edit{OldText: "a\nb", NewText: "x\ny"},
			want:     "x\ny\nc\n",
		},
		{
			name:     "text missing from a CRLF file still fails",
			original: "a\r\nb\r\n",
			edit:     Edit{OldText: "a\nc", NewText: "x"},
			wantErr:  "old text not found",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			tool := New(tmpDir)
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "f.txt"), []byte(tc.original), 0o644))

			result, err := tool.handleEditFile(t.Context(), EditFileArgs{Path: "f.txt", Edits: []Edit{tc.edit}})
			require.NoError(t, err)

			after, err := os.ReadFile(filepath.Join(tmpDir, "f.txt"))
			require.NoError(t, err)
			if tc.wantErr != "" {
				assert.True(t, result.IsError)
				assert.Contains(t, result.Output, tc.wantErr)
				assert.Equal(t, tc.original, string(after))
				return
			}
			assert.False(t, result.IsError, result.Output)
			assert.Equal(t, tc.want, string(after))
		})
	}
}

// strings.Replace(s, old, new, 1) rewrites only the first match, so an oldText
// that occurs more than once would edit a site the model may not have meant
// while the tool still reports success.
func TestFilesystemTool_EditFileRejectsAmbiguousOldText(t *testing.T) {
	t.Parallel()

	const original = "def dev():\n    debug = True\ndef prod():\n    debug = True\n"

	tests := []struct {
		name     string
		original string
		edits    []Edit
		want     string
		wantErr  string
	}{
		{
			name:     "oldText matching twice is refused",
			original: original,
			edits:    []Edit{{OldText: "    debug = True", NewText: "    debug = False"}},
			wantErr:  "Edit 1 failed: old text matches more than once",
		},
		{
			name:     "ambiguous edit after a valid one leaves the file untouched",
			original: original,
			edits: []Edit{
				{OldText: "def dev():", NewText: "def development():"},
				{OldText: "    debug = True", NewText: "    debug = False"},
			},
			wantErr: "Edit 2 failed: old text matches more than once",
		},
		{
			name:     "ambiguous LF edit in a CRLF file is refused",
			original: "a\r\nb\r\na\r\nb\r\n",
			edits:    []Edit{{OldText: "a\nb", NewText: "x"}},
			wantErr:  "Edit 1 failed: old text matches more than once",
		},
		{
			name:     "overlapping matches are refused",
			original: "header\nsame\nsame\nfooter\n",
			edits:    []Edit{{OldText: "\nsame\n", NewText: "\nother\n"}},
			wantErr:  "Edit 1 failed: old text matches more than once",
		},
		{
			name:     "overlapping LF matches in a CRLF file are refused",
			original: "header\r\nsame\r\nsame\r\nfooter\r\n",
			edits:    []Edit{{OldText: "\nsame\n", NewText: "\nother\n"}},
			wantErr:  "Edit 1 failed: old text matches more than once",
		},
		{
			name:     "an earlier edit can make a later oldText unique",
			original: original,
			edits: []Edit{
				{OldText: "def dev():\n    debug = True", NewText: "def dev():\n    debug = False"},
				{OldText: "    debug = True", NewText: "    debug = None"},
			},
			want: "def dev():\n    debug = False\ndef prod():\n    debug = None\n",
		},
		{
			name:     "oldText with more context matches once",
			original: original,
			edits:    []Edit{{OldText: "def prod():\n    debug = True", NewText: "def prod():\n    debug = False"}},
			want:     "def dev():\n    debug = True\ndef prod():\n    debug = False\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			tool := New(tmpDir)
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "f.txt"), []byte(tc.original), 0o644))

			result, err := tool.handleEditFile(t.Context(), EditFileArgs{Path: "f.txt", Edits: tc.edits})
			require.NoError(t, err)

			after, err := os.ReadFile(filepath.Join(tmpDir, "f.txt"))
			require.NoError(t, err)
			if tc.wantErr != "" {
				assert.True(t, result.IsError)
				assert.Contains(t, result.Output, tc.wantErr)
				assert.Equal(t, tc.original, string(after), "the file must be left untouched")
				return
			}
			assert.False(t, result.IsError, result.Output)
			assert.Equal(t, tc.want, string(after))
		})
	}
}

// An empty oldText is never a meaningful edit: strings.Contains(s, "") is always
// true and strings.Replace(s, "", new, 1) inserts at offset 0, so without a guard
// the file is silently prepended to and the tool still reports success.
func TestFilesystemTool_EditFileRejectsEmptyOldText(t *testing.T) {
	t.Parallel()

	const original = "line one\nline two\n"

	t.Run("single empty edit", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "f.txt"), []byte(original), 0o644))

		result, err := tool.handleEditFile(t.Context(), EditFileArgs{
			Path:  "f.txt",
			Edits: []Edit{{OldText: "", NewText: "INJECTED"}},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Output, "oldText must not be empty")

		after, err := os.ReadFile(filepath.Join(tmpDir, "f.txt"))
		require.NoError(t, err)
		assert.Equal(t, original, string(after), "the file must be left untouched")
	})

	// The write happens once after every edit is applied in memory, so rejecting
	// a later edit must not leave the earlier one persisted.
	t.Run("empty edit after a valid one leaves the file untouched", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "f.txt"), []byte(original), 0o644))

		result, err := tool.handleEditFile(t.Context(), EditFileArgs{
			Path: "f.txt",
			Edits: []Edit{
				{OldText: "line one", NewText: "LINE ONE"},
				{OldText: "", NewText: "INJECTED"},
			},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Output, "Edit 2")

		after, err := os.ReadFile(filepath.Join(tmpDir, "f.txt"))
		require.NoError(t, err)
		assert.Equal(t, original, string(after), "no edit may be persisted when a later one is rejected")
	})
}

func TestFilesystemTool_SearchFilesContent(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	file1Content := "This is a test file\nwith multiple lines\ncontaining test data"
	file2Content := "Another file\nwith different content\nno matching terms here"
	file3Content := "Final file\nhas test in it\nand more test content"

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "file1.txt"), []byte(file1Content), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "file2.txt"), []byte(file2Content), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "file3.txt"), []byte(file3Content), 0o644))

	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "test",
	})
	require.NoError(t, err)

	assert.Contains(t, result.Output, "file1.txt:1:")
	assert.Contains(t, result.Output, "file1.txt:3:")
	assert.Contains(t, result.Output, "file3.txt:2:")
	assert.Contains(t, result.Output, "file3.txt:3:")
	assert.NotContains(t, result.Output, "file2.txt")

	result, err = tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:    ".",
		Query:   "test.*data",
		IsRegex: true,
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "file1.txt:3:")

	result, err = tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:    ".",
		Query:   "[invalid",
		IsRegex: true,
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Invalid regex pattern")
}

// TestFilesystemTool_SearchFilesContent_OutputCap verifies that a search
// producing more matches than the output budget is truncated instead of
// returning an unbounded string that would cascade into the message list,
// the session store, and every subsequent model request.
func TestFilesystemTool_SearchFilesContent_OutputCap(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// One file with many matching lines, comfortably exceeding the cap.
	var b strings.Builder
	for range 200_000 {
		b.WriteString("needle here\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "big.txt"), []byte(b.String()), 0o644))

	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "needle",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Output truncated")
	assert.Less(t, len(result.Output), maxSearchOutputBytes+1024,
		"output must stay close to the cap, not grow unbounded")
}

// TestFilesystemTool_SearchFilesContent_SkipsLargeFiles verifies that files
// larger than maxSearchFileSize are skipped so a recursive search can't be
// made to read a multi-gigabyte file (or a binary/log) into memory.
func TestFilesystemTool_SearchFilesContent_SkipsLargeFiles(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// A small file that should match.
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "small.txt"), []byte("findme\n"), 0o644))

	// A file just over the size limit containing the same term: must be skipped.
	big := make([]byte, maxSearchFileSize+1)
	copy(big, "findme\n")
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "big.bin"), big, 0o644))

	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "small.txt")
	assert.NotContains(t, result.Output, "big.bin")
}

// TestFilesystemTool_SearchFilesContent_SkipsSymlinkToLargeFile is a
// regression test for the size guard: a symlink reports its own tiny size
// via lstat, but readFile follows it. The guard must stat the target so a
// symlink pointing at an over-limit file is skipped rather than read whole.
func TestFilesystemTool_SearchFilesContent_SkipsSymlinkToLargeFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "small.txt"), []byte("findme\n"), 0o644))

	bigTarget := filepath.Join(tmpDir, "target.bin")
	big := make([]byte, maxSearchFileSize+1)
	copy(big, "findme\n")
	require.NoError(t, os.WriteFile(bigTarget, big, 0o644))
	require.NoError(t, os.Symlink(bigTarget, filepath.Join(tmpDir, "link.txt")))

	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "small.txt")
	assert.NotContains(t, result.Output, "link.txt")
	assert.NotContains(t, result.Output, "target.bin")
}

// TestFilesystemTool_SearchFilesContent_SkipsBinaryFiles verifies that
// small binary files are skipped even when they contain the query bytes.
func TestFilesystemTool_SearchFilesContent_SkipsBinaryFiles(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "text.txt"), []byte("findme\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "program.bin"), []byte{0x7f, 'E', 'L', 'F', 0, 'f', 'i', 'n', 'd', 'm', 'e', '\n'}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "doc.pdf"), []byte("%PDF-1.7\nfindme\n"), 0o644))

	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "text.txt")
	assert.NotContains(t, result.Output, "program.bin")
	assert.NotContains(t, result.Output, "doc.pdf")
	assert.Equal(t, SearchFilesContentMeta{MatchCount: 1, FileCount: 1}, result.Meta)
}

// TestFilesystemTool_SearchFilesContent_LineNumbering verifies that line
// numbers in results are 1-based and correct across a variety of file shapes.
func TestFilesystemTool_SearchFilesContent_LineNumbering(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// File with a trailing newline: "a\nb\n" has 3 segments from Split("\n")
	// but only 2 real lines. The trailing empty segment must not produce a
	// phantom line-3 match when searching for an empty string.
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "trailing.txt"), []byte("alpha\nbeta\n"), 0o644))
	// File without trailing newline.
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "notrailing.txt"), []byte("gamma\ndelta"), 0o644))
	// Empty file: should produce no matches.
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "empty.txt"), []byte(""), 0o644))

	// Literal match: check 1-based line numbers.
	res, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "beta",
	})
	require.NoError(t, err)
	assert.Contains(t, res.Output, "trailing.txt:2:")
	assert.NotContains(t, res.Output, "trailing.txt:3:")
	assert.NotContains(t, res.Output, "empty.txt")

	res, err = tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "delta",
	})
	require.NoError(t, err)
	assert.Contains(t, res.Output, "notrailing.txt:2:")
}

// TestFilesystemTool_SearchFilesContent_RegexEmptyLine verifies that the ^$
// regex matches blank lines (including those produced by trailing newlines)
// with correct 1-based numbering.
func TestFilesystemTool_SearchFilesContent_RegexEmptyLine(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	// "line1\n\nline3\n" → segments: "line1", "", "line3", ""
	// ^$ matches segments 2 and 4 (lines 2 and 4).
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "gaps.txt"), []byte("line1\n\nline3\n"), 0o644))

	res, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:    ".",
		Query:   `^$`,
		IsRegex: true,
	})
	require.NoError(t, err)
	assert.Contains(t, res.Output, "gaps.txt:2:")
	assert.Contains(t, res.Output, "gaps.txt:4:")
	assert.NotContains(t, res.Output, "gaps.txt:1:")
	assert.NotContains(t, res.Output, "gaps.txt:3:")
}

func TestIsBinaryContent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header []byte
		want   bool
	}{
		{name: "empty", header: nil, want: false},
		{name: "plain text", header: []byte("package main\nfunc main() {}\n"), want: false},
		{name: "utf8 text", header: []byte("Résumé\n"), want: false},
		{name: "elf", header: []byte{0x7f, 'E', 'L', 'F', 0, 1, 1, 0}, want: true},
		{name: "png", header: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, want: true},
		{name: "pdf", header: []byte("%PDF-1.7\nfindme\n"), want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isBinaryContent(tc.header))
		})
	}
}

func TestFilesystemTool_PostEditCommands(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	testFile := "test.go"
	testContent := `package main

func main() {
	fmt.Println("hello")
}`

	postEditConfigs := []PostEditConfig{
		{
			Path: "*.go",
			Cmd:  postEditMarkerCmd(),
		},
	}
	tool := New(tmpDir, WithPostEditCommands(postEditConfigs))

	formattedFile := filepath.Join(tmpDir, testFile+".formatted")
	t.Run("write_file", func(t *testing.T) {
		result, err := tool.handleWriteFile(t.Context(), WriteFileArgs{
			Path:    testFile,
			Content: testContent,
		})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "File written successfully")

		_, err = os.Stat(formattedFile)
		require.NoError(t, err, "Post-edit command should have created formatted file")
		require.NoError(t, os.Remove(formattedFile))
	})

	t.Run("edit_file", func(t *testing.T) {
		result, err := tool.handleEditFile(t.Context(), EditFileArgs{
			Path: testFile,
			Edits: []Edit{{
				OldText: "fmt.Println",
				NewText: "fmt.Printf",
			}},
		})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "File edited successfully")

		_, err = os.Stat(formattedFile)
		require.NoError(t, err, "Post-edit command should have run after edit")
	})
}

func TestMatchExcludePattern(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		pattern  string
		relPath  string
		expected bool
	}{
		// Directory wildcard patterns
		{
			name:     "matches directory with wildcard",
			pattern:  ".git/*",
			relPath:  ".git/config",
			expected: true,
		},
		{
			name:     "matches directory itself with wildcard",
			pattern:  ".git/*",
			relPath:  ".git",
			expected: true,
		},
		{
			name:     "matches nested file with directory wildcard",
			pattern:  ".git/*",
			relPath:  ".git/hooks/pre-commit",
			expected: true,
		},
		{
			name:     "does not match different directory",
			pattern:  ".git/*",
			relPath:  "src/main.go",
			expected: false,
		},
		// Glob patterns on full path
		{
			name:     "matches full path glob",
			pattern:  "*.log",
			relPath:  "debug.log",
			expected: true,
		},
		{
			name:     "matches nested file glob",
			pattern:  "*.log",
			relPath:  "logs/debug.log",
			expected: true,
		},
		{
			name:     "does not match different extension",
			pattern:  "*.log",
			relPath:  "main.go",
			expected: false,
		},
		// Base name matching for backwards compatibility
		{
			name:     "matches base name glob",
			pattern:  "*.tmp",
			relPath:  "cache/temp.tmp",
			expected: true,
		},
		{
			name:     "matches base name exact",
			pattern:  "README.md",
			relPath:  "docs/README.md",
			expected: true,
		},
		// Parent directory matching
		{
			name:     "matches parent directory",
			pattern:  "node_modules",
			relPath:  "node_modules/package/file.js",
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := matchExcludePattern(tc.pattern, tc.relPath)
			assert.Equal(t, tc.expected, result, "Pattern: %s, Path: %s, IsDir: %v", tc.pattern, tc.relPath)
		})
	}
}

func TestFilesystemTool_OutputSchema(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	allTools, err := tool.Tools(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, allTools)

	for _, tool := range allTools {
		assert.NotNil(t, tool.OutputSchema)
	}
}

func TestFilesystemTool_IgnoreVCS_Default(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	gitDir := filepath.Join(tmpDir, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte("git config"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "test.txt"), []byte("findme"), 0o644))

	tool := New(tmpDir, WithIgnoreVCS(true))
	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "test.txt")
	assert.NotContains(t, result.Output, ".git")
}

func TestFilesystemTool_IgnoreVCS_Disabled(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	gitDir := filepath.Join(tmpDir, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "test.txt"), []byte("findme"), 0o644))

	tool := New(tmpDir, WithIgnoreVCS(false))
	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "test.txt")
	assert.Contains(t, result.Output, ".git")
}

func TestFilesystemTool_GitignorePatterns(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	// Initialize git repository
	initGitRepo(t, tmpDir)

	// Create .gitignore
	gitignoreContent := `*.log
node_modules/
build/
temp_*
!important.log
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".gitignore"), []byte(gitignoreContent), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "test.txt"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "debug.log"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "important.log"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "temp_file.txt"), []byte("findme"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "node_modules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "node_modules", "package.json"), []byte("findme"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "build"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "build", "output.js"), []byte("findme"), 0o644))

	tool := New(tmpDir, WithIgnoreVCS(true))
	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "test.txt")
	assert.Contains(t, result.Output, "important.log")   // negated pattern
	assert.NotContains(t, result.Output, "debug.log")    // ignored
	assert.NotContains(t, result.Output, "temp_file")    // ignored
	assert.NotContains(t, result.Output, "node_modules") // ignored directory
	assert.NotContains(t, result.Output, "build")        // ignored directory
}

func TestFilesystemTool_SearchContent_WithGitignore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	initGitRepo(t, tmpDir)
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".gitignore"), []byte("*.log\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "source.txt"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "debug.log"), []byte("findme"), 0o644))

	tool := New(tmpDir, WithIgnoreVCS(true))
	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "source.txt")
	assert.NotContains(t, result.Output, "debug.log")
}

func TestFilesystemTool_ListDirectory_IgnoresVCS(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	gitDir := filepath.Join(tmpDir, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte("git config"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "file1.txt"), []byte("test"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "file2.txt"), []byte("test"), 0o644))

	tool := New(tmpDir, WithIgnoreVCS(true))
	result, err := tool.handleListDirectory(t.Context(), ListDirectoryArgs{
		Path: ".",
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "file1.txt")
	assert.Contains(t, result.Output, "file2.txt")
	assert.NotContains(t, result.Output, ".git")
}

func TestFilesystemTool_SubdirectoryGitignorePatterns(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	// Initialize git repository
	initGitRepo(t, tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".gitignore"), []byte("*.log\n"), 0o644))
	subDir := filepath.Join(tmpDir, "subdir")
	require.NoError(t, os.Mkdir(subDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(subDir, ".gitignore"), []byte("*.tmp\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "root.txt"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "root.log"), []byte("findme"), 0o644)) // ignored by root .gitignore
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "root.tmp"), []byte("findme"), 0o644)) // NOT ignored (subdir .gitignore doesn't apply here)
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "sub.txt"), []byte("findme"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "sub.log"), []byte("findme"), 0o644)) // ignored by root .gitignore
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "sub.tmp"), []byte("findme"), 0o644)) // ignored by subdir .gitignore

	tool := New(tmpDir, WithIgnoreVCS(true))
	result, err := tool.handleSearchFilesContent(t.Context(), SearchFilesContentArgs{
		Path:  ".",
		Query: "findme",
	})
	require.NoError(t, err)

	assert.Contains(t, result.Output, "root.txt")    // not ignored
	assert.NotContains(t, result.Output, "root.log") // ignored by root .gitignore
	assert.Contains(t, result.Output, "root.tmp")    // NOT ignored - subdir .gitignore doesn't apply to root
	assert.Contains(t, result.Output, "sub.txt")     // not ignored
	assert.NotContains(t, result.Output, "sub.log")  // ignored by root .gitignore
	assert.NotContains(t, result.Output, "sub.tmp")  // ignored by subdir .gitignore
}

func TestFilesystemTool_DirectoryTree_IgnoresVCS(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	gitDir := filepath.Join(tmpDir, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main"), 0o644))
	srcDir := filepath.Join(tmpDir, "src")
	require.NoError(t, os.Mkdir(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main"), 0o644))

	tool := New(tmpDir, WithIgnoreVCS(true))
	result, err := tool.handleDirectoryTree(t.Context(), DirectoryTreeArgs{
		Path: ".",
	})
	require.NoError(t, err)

	var tree map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Output), &tree))

	// Should include src but not .git
	children := tree["children"].([]any)
	var childNames []string
	for _, child := range children {
		childMap := child.(map[string]any)
		childNames = append(childNames, childMap["name"].(string))
	}

	assert.Contains(t, childNames, "src")
	assert.NotContains(t, childNames, ".git")
}

func TestFilesystemTool_EmptyWorkingDir(t *testing.T) {
	t.Parallel()
	tool := New("")

	// With empty working dir, relative paths are resolved relative to current directory
	resolvedPath := tool.resolvePath("test.txt")
	assert.Equal(t, "test.txt", resolvedPath)

	// Absolute paths still work.
	absolute := filepath.Join(t.TempDir(), "hosts")
	resolvedPath = tool.resolvePath(absolute)
	assert.Equal(t, absolute, resolvedPath)
}

func TestFilesystemTool_CreateDirectory(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	result, err := tool.handleCreateDirectory(t.Context(), CreateDirectoryArgs{
		Paths: []string{"newdir"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Directory created successfully")
	assert.DirExists(t, filepath.Join(tmpDir, "newdir"))
}

func TestFilesystemTool_CreateDirectory_Multiple(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	result, err := tool.handleCreateDirectory(t.Context(), CreateDirectoryArgs{
		Paths: []string{"dir1", "dir2", "dir3"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "dir1")
	assert.Contains(t, result.Output, "dir2")
	assert.Contains(t, result.Output, "dir3")
	assert.DirExists(t, filepath.Join(tmpDir, "dir1"))
	assert.DirExists(t, filepath.Join(tmpDir, "dir2"))
	assert.DirExists(t, filepath.Join(tmpDir, "dir3"))
}

func TestFilesystemTool_CreateDirectory_Nested(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	result, err := tool.handleCreateDirectory(t.Context(), CreateDirectoryArgs{
		Paths: []string{"a/b/c"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Directory created successfully")
	assert.DirExists(t, filepath.Join(tmpDir, "a", "b", "c"))
}

func TestFilesystemTool_CreateDirectory_AlreadyExists(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "existing"), 0o755))

	result, err := tool.handleCreateDirectory(t.Context(), CreateDirectoryArgs{
		Paths: []string{"existing"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Directory created successfully")
}

func TestFilesystemTool_RemoveDirectory(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	dirPath := filepath.Join(tmpDir, "toremove")
	require.NoError(t, os.Mkdir(dirPath, 0o755))

	result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
		Paths: []string{"toremove"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "Directory removed successfully")
	assert.NoDirExists(t, dirPath)
}

func TestFilesystemTool_RemoveDirectory_Multiple(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	dir1 := filepath.Join(tmpDir, "dir1")
	dir2 := filepath.Join(tmpDir, "dir2")
	require.NoError(t, os.Mkdir(dir1, 0o755))
	require.NoError(t, os.Mkdir(dir2, 0o755))

	result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
		Paths: []string{"dir1", "dir2"},
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "dir1")
	assert.Contains(t, result.Output, "dir2")
	assert.NoDirExists(t, dir1)
	assert.NoDirExists(t, dir2)
}

func TestFilesystemTool_RemoveDirectory_NotEmpty(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	dirPath := filepath.Join(tmpDir, "notempty")
	require.NoError(t, os.Mkdir(dirPath, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dirPath, "file.txt"), []byte("content"), 0o644))

	result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
		Paths: []string{"notempty"},
	})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "Error removing directory")
	assert.DirExists(t, dirPath)
}

func TestFilesystemTool_RemoveDirectory_NotExists(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
		Paths: []string{"nonexistent"},
	})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "Error")
}

func TestFilesystemTool_RemoveDirectory_IsFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "file.txt"), []byte("content"), 0o644))

	result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
		Paths: []string{"file.txt"},
	})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, strings.ToLower(result.Output), "directory")
}

func TestFilesystemTool_RemoveDirectory_MultipleStopsOnError(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tool := New(tmpDir)

	dir1 := filepath.Join(tmpDir, "dir1")
	dir3 := filepath.Join(tmpDir, "dir3")
	require.NoError(t, os.Mkdir(dir1, 0o755))
	require.NoError(t, os.Mkdir(dir3, 0o755))

	result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
		Paths: []string{"dir1", "nonexistent", "dir3"},
	})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.NoDirExists(t, dir1)
	// dir3 should still exist since processing stopped at nonexistent
	assert.DirExists(t, dir3)
}

// A batch that aborts partway has already changed the filesystem. Reporting only
// the error reads as a no-op, so the agent cannot know what was done — and for
// remove_directory the completed work is not undoable.
func TestFilesystemTool_DirectoryBatch_PartialFailureReportsCompletedWork(t *testing.T) {
	t.Parallel()

	t.Run("remove_directory names the directories it already removed", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)

		dir1 := filepath.Join(tmpDir, "dir1")
		dir2 := filepath.Join(tmpDir, "dir2")
		require.NoError(t, os.Mkdir(dir1, 0o755))
		require.NoError(t, os.Mkdir(dir2, 0o755))

		result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
			Paths: []string{"dir1", "dir2", "nonexistent"},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)

		// Both were really removed, so both must appear in the result.
		require.NoDirExists(t, dir1)
		require.NoDirExists(t, dir2)
		assert.Contains(t, result.Output, "Directory removed successfully: dir1")
		assert.Contains(t, result.Output, "Directory removed successfully: dir2")
		assert.Contains(t, result.Output, "nonexistent")
	})

	t.Run("create_directory names the directories it already created", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)

		// A regular file makes MkdirAll fail for any path below it.
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "blocker"), []byte("x"), 0o644))

		result, err := tool.handleCreateDirectory(t.Context(), CreateDirectoryArgs{
			Paths: []string{"made1", "made2", filepath.Join("blocker", "sub")},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)

		require.DirExists(t, filepath.Join(tmpDir, "made1"))
		require.DirExists(t, filepath.Join(tmpDir, "made2"))
		assert.Contains(t, result.Output, "Directory created successfully: made1")
		assert.Contains(t, result.Output, "Directory created successfully: made2")
	})

	// Nothing completed before the failure: the message must stay exactly as it
	// was, with no empty leading line from an empty completed-work list.
	t.Run("failure on the first path reports no completed work", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "dir2"), 0o755))

		result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
			Paths: []string{"nonexistent", "dir2"},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.NotContains(t, result.Output, "successfully")
		assert.False(t, strings.HasPrefix(result.Output, "\n"),
			"no blank leading line when nothing completed: %q", result.Output)
		assert.DirExists(t, filepath.Join(tmpDir, "dir2"), "processing still stops at the first error")
	})

	// A single-path call has no completed work and no untouched tail, so it must
	// keep the bare error message it has always had.
	t.Run("single path failure keeps the bare error message", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)

		result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
			Paths: []string{"nonexistent"},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.NotContains(t, result.Output, "\n", "no extra lines for a single-path batch")
		assert.NotContains(t, result.Output, "Stopped before")
	})

	// Reporting what already happened is only half the ambiguity: without the
	// untouched tail the caller still cannot tell "not processed" from
	// "processed but unreported".
	t.Run("paths never attempted are named", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)

		for _, name := range []string{"a", "b", "d", "e"} {
			require.NoError(t, os.Mkdir(filepath.Join(tmpDir, name), 0o755))
		}
		notEmpty := filepath.Join(tmpDir, "notempty")
		require.NoError(t, os.Mkdir(notEmpty, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(notEmpty, "f.txt"), []byte("x"), 0o644))

		result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
			Paths: []string{"a", "b", "notempty", "d", "e"},
		})
		require.NoError(t, err)
		require.True(t, result.IsError)

		// a and b are gone; d and e were never touched.
		require.NoDirExists(t, filepath.Join(tmpDir, "a"))
		require.NoDirExists(t, filepath.Join(tmpDir, "b"))
		require.DirExists(t, filepath.Join(tmpDir, "d"))
		require.DirExists(t, filepath.Join(tmpDir, "e"))

		assert.Contains(t, result.Output, "Directory removed successfully: a")
		assert.Contains(t, result.Output, "Directory removed successfully: b")
		assert.Contains(t, result.Output, "Stopped before: d, e")
	})

	// The two resolveAndCheckPath early returns are otherwise uncovered: the
	// existing allow-list test rejects on the first path, so completed is always
	// empty there and the reporting wiring never runs.
	t.Run("allow-list rejection reports completed work and the untouched tail", func(t *testing.T) {
		t.Parallel()
		wd := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside")
		require.NoError(t, os.Mkdir(outside, 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(wd, "gone"), 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(wd, "later"), 0o755))

		tool := newTestToolSet(t, wd, WithAllowList([]string{"."}))

		result, err := tool.handleRemoveDirectory(t.Context(), RemoveDirectoryArgs{
			Paths: []string{"gone", outside, "later"},
		})
		require.NoError(t, err)
		require.True(t, result.IsError)

		require.NoDirExists(t, filepath.Join(wd, "gone"))
		require.DirExists(t, filepath.Join(wd, "later"))

		assert.Contains(t, result.Output, "Directory removed successfully: gone")
		assert.Contains(t, result.Output, "outside the allowed directories")
		assert.Contains(t, result.Output, "Stopped before: later")
	})

	t.Run("create_directory names the untouched tail too", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		tool := New(tmpDir)
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "blocker"), []byte("x"), 0o644))

		result, err := tool.handleCreateDirectory(t.Context(), CreateDirectoryArgs{
			Paths: []string{"made1", filepath.Join("blocker", "sub"), "never"},
		})
		require.NoError(t, err)
		require.True(t, result.IsError)

		require.DirExists(t, filepath.Join(tmpDir, "made1"))
		require.NoDirExists(t, filepath.Join(tmpDir, "never"))
		assert.Contains(t, result.Output, "Directory created successfully: made1")
		assert.Contains(t, result.Output, "Stopped before: never")
	})
}

func createTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func createTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}))
	return buf.Bytes()
}

// TestFilesystemTool_RootedWriteRefusesSymlinkSwap is a regression test for
// the TOCTOU window between [resolveAndCheckPath] and the actual write.
//
// The attack: a file inside the allow-list is replaced (after the check)
// with a symlink that points outside it. Without rooted I/O, the path-
// based [os.WriteFile] follows the symlink and clobbers the target. With
// rooted I/O — [*os.Root].WriteFile in [FilesystemTool.writeFile] — the
// kernel rejects the lookup because the symlink leaves the root.
//
// The test deliberately bypasses [resolveAndCheckPath] (which would catch
// the symlink statically once it exists) by running the check first while
// the path is a regular file, THEN swapping it for a symlink, THEN
// invoking the rooted writer with the previously-validated path. This
// faithfully simulates the race window the issue describes.
func TestFilesystemTool_RootedWriteRefusesSymlinkSwap(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	outside := t.TempDir()

	// The file the LLM thinks it's writing to.
	target := filepath.Join(wd, "report.txt")
	require.NoError(t, os.WriteFile(target, []byte("legit"), 0o644))

	// The secret file we must NOT clobber.
	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("untouched"), 0o600))

	tool := New(wd, WithAllowList([]string{"."}))
	t.Cleanup(func() { _ = tool.Close() })

	// Step 1: validate the path while the file is legitimate. This is
	// what would happen at T0 in a real attack — the static check passes.
	resolved, err := tool.resolveAndCheckPath("report.txt")
	require.NoError(t, err)

	// Step 2: attacker (or hostile post-edit hook running between T0 and
	// T1) swaps the regular file for a symlink to the secret.
	require.NoError(t, os.Remove(target))
	require.NoError(t, os.Symlink(secret, target))

	// Step 3: at T1 the tool issues the actual write. The rooted writer
	// MUST refuse because the symlink target escapes the [*os.Root].
	err = tool.writeFile(resolved, []byte("PWNED"), 0o644)
	require.Error(t, err,
		"rooted writeFile must refuse to follow a symlink whose target escapes the allow-list")

	// Step 4: the secret must be untouched on disk.
	got, err := os.ReadFile(secret)
	require.NoError(t, err)
	assert.Equal(t, "untouched", string(got),
		"rooted writeFile must NOT have followed the symlink out of the sandbox")
}

// TestFilesystemTool_RootedReadRefusesSymlinkSwap is the same regression
// test but for [FilesystemTool.readFile]. An attacker that wins the race
// must not be able to exfiltrate a secret outside the sandbox.
func TestFilesystemTool_RootedReadRefusesSymlinkSwap(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	outside := t.TempDir()

	target := filepath.Join(wd, "report.txt")
	require.NoError(t, os.WriteFile(target, []byte("legit"), 0o644))

	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("CONFIDENTIAL"), 0o600))

	tool := New(wd, WithAllowList([]string{"."}))
	t.Cleanup(func() { _ = tool.Close() })

	resolved, err := tool.resolveAndCheckPath("report.txt")
	require.NoError(t, err)

	require.NoError(t, os.Remove(target))
	require.NoError(t, os.Symlink(secret, target))

	data, err := tool.readFile(resolved)
	require.Error(t, err,
		"rooted readFile must refuse to follow a symlink whose target escapes the allow-list")
	assert.NotContains(t, string(data), "CONFIDENTIAL",
		"rooted readFile must NOT have returned the symlink target's contents")
}

// TestFilesystemTool_StaticCheckRejectsExistingSymlink verifies the
// belt-and-braces layer: once a symlink is on disk, [resolveAndCheckPath]
// rejects it at check time too. This is the cheap defence; the rooted
// I/O above is the one that closes the race.
func TestFilesystemTool_StaticCheckRejectsExistingSymlink(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	outside := t.TempDir()

	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("CONFIDENTIAL"), 0o600))
	require.NoError(t, os.Symlink(secret, filepath.Join(wd, "report.txt")))

	tool := New(wd, WithAllowList([]string{"."}))
	t.Cleanup(func() { _ = tool.Close() })

	_, err := tool.resolveAndCheckPath("report.txt")
	require.Error(t, err,
		"static check must refuse a path that already resolves outside the allow-list")
}

// TestFilesystemTool_RootedListDirRefusesSymlinkSwap verifies that
// [FilesystemTool.readDir] cannot be tricked into listing a directory
// outside the allow-list via a swapped-in directory symlink.
func TestFilesystemTool_RootedListDirRefusesSymlinkSwap(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	outside := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(outside, "leaked-marker"), nil, 0o644))

	// Create a regular sub-directory first; resolveAndCheckPath will
	// validate it. Then swap it for a symlink to the outside directory.
	subdir := filepath.Join(wd, "sub")
	require.NoError(t, os.MkdirAll(subdir, 0o755))

	tool := New(wd, WithAllowList([]string{"."}))
	t.Cleanup(func() { _ = tool.Close() })

	resolved, err := tool.resolveAndCheckPath("sub")
	require.NoError(t, err)

	require.NoError(t, os.Remove(subdir))
	require.NoError(t, os.Symlink(outside, subdir))

	_, err = tool.readDir(resolved)
	require.Error(t, err,
		"rooted readDir must refuse a directory symlink that escapes the allow-list")
}

// The two layers are deliberately asymmetric: ParseEditFileArgs accepts a
// well-formed empty oldText (the TUI parses partially-streamed arguments with
// it, where a not-yet-filled oldText is normal) while handleEditFile refuses to
// apply one. Each half is tested in isolation elsewhere; this pins the
// composition end to end through the real tool handler, so a future refactor
// cannot satisfy both halves while breaking how they combine.
func TestFilesystemTool_EditFileHandlerRefusesWellFormedEmptyOldText(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	tool := New(tmpDir)
	const original = "line one\nline two\n"
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "f.txt"), []byte(original), 0o644))

	const payload = `{"path":"f.txt","edits":[{"oldText":"","newText":"INJECTED"}]}`

	// The parser accepts it: this is the streaming contract.
	args, err := ParseEditFileArgs([]byte(payload))
	require.NoError(t, err, "the parser must not reject a well-formed payload")
	require.Len(t, args.Edits, 1)
	require.Empty(t, args.Edits[0].OldText)

	// The handler refuses to apply it, and the file is untouched.
	result, err := tool.editFileHandler()(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{Name: ToolNameEditFile, Arguments: payload},
	}, nil)
	require.NoError(t, err)
	assert.True(t, result.IsError, result.Output)
	assert.Contains(t, result.Output, "oldText must not be empty")

	after, err := os.ReadFile(filepath.Join(tmpDir, "f.txt"))
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
}

// BenchmarkSearchFilesContent_Batch measures per-file line scanning cost with
// 40 files × 2000 lines (literal + regex), where strings.SplitSeq avoids
// allocating the full []string. Run with -bench=. -benchmem to compare.
func BenchmarkSearchFilesContent_Batch(b *testing.B) {
	root := b.TempDir()
	var sb strings.Builder
	for i := range 2000 {
		if i%97 == 0 {
			sb.WriteString("func handleNeedle(ctx context.Context) error { return nil }\n")
		} else {
			sb.WriteString("\tresult = append(result, computeValue(index, offset+1)) // filler\n")
		}
	}
	content := []byte(sb.String())
	for i := range 40 {
		name := filepath.Join(root, "file"+strconv.Itoa(i)+".go")
		require.NoError(b, os.WriteFile(name, content, 0o644))
	}
	tool := New(root)
	b.Cleanup(func() { _ = tool.Close() })
	ctx := b.Context()
	queries := []SearchFilesContentArgs{
		{Path: ".", Query: "handleNeedle"},
		{Path: ".", Query: `func handle\w+\(`, IsRegex: true},
	}
	b.ReportAllocs()
	for b.Loop() {
		for _, q := range queries {
			res, err := tool.handleSearchFilesContent(ctx, q)
			if err != nil || res.IsError {
				b.Fatal(err, res.Output)
			}
		}
	}
}
