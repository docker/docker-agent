package markdown

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilePathToURI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "posix simple",
			path: "/home/user/project/loop.go",
			want: "file:///home/user/project/loop.go",
		},
		{
			name: "posix spaces and special chars",
			path: "/home/user/my dir/file #1 (100%).go",
			want: "file:///home/user/my%20dir/file%20%231%20%28100%25%29.go",
		},
		{
			name: "posix root",
			path: "/",
			want: "file:///",
		},
		{
			name: "windows drive backslashes",
			path: `C:\Users\my dir\loop.go`,
			want: "file:///C:/Users/my%20dir/loop.go",
		},
		{
			name: "windows drive forward slashes",
			path: "C:/foo/bar.go",
			want: "file:///C:/foo/bar.go",
		},
		{
			name: "windows unc path",
			path: `\\server\share\my file.go`,
			want: "file://server/share/my%20file.go",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, filePathToURI(tt.path))
		})
	}
}

func TestResolveLinkTarget_LocalFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	subDir := filepath.Join(dir, "pkg", "runtime")
	require.NoError(t, os.MkdirAll(subDir, 0o755))

	loopFile := filepath.Join(subDir, "loop.go")
	require.NoError(t, os.WriteFile(loopFile, []byte("package runtime\n"), 0o644))

	readmeFile := filepath.Join(dir, "README.md")
	require.NoError(t, os.WriteFile(readmeFile, []byte("# Hello\n"), 0o644))

	spaceFile := filepath.Join(dir, "my notes #1.md")
	require.NoError(t, os.WriteFile(spaceFile, []byte("notes\n"), 0o644))

	prefixFile := filepath.Join(dir, "notes")
	require.NoError(t, os.WriteFile(prefixFile, []byte("prefix\n"), 0o644))

	hashDraftFile := filepath.Join(dir, "notes#draft.md")
	require.NoError(t, os.WriteFile(hashDraftFile, []byte("draft\n"), 0o644))

	wantLoopURI := filePathToURI(loopFile)
	wantReadmeURI := filePathToURI(readmeFile)
	wantSpaceURI := filePathToURI(spaceFile)
	wantHashDraftURI := filePathToURI(hashDraftFile)

	tests := []struct {
		name       string
		target     string
		workingDir string
		wantURI    string
		wantClick  bool
	}{
		{
			name:       "relative path",
			target:     "pkg/runtime/loop.go",
			workingDir: dir,
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "dot-relative path",
			target:     "./README.md",
			workingDir: dir,
			wantURI:    wantReadmeURI,
			wantClick:  true,
		},
		{
			name:       "relative path with line suffix",
			target:     "pkg/runtime/loop.go:42",
			workingDir: dir,
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "relative path with line and col suffix",
			target:     "pkg/runtime/loop.go:42:10",
			workingDir: dir,
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "relative path with line range suffix",
			target:     "pkg/runtime/loop.go:42-50",
			workingDir: dir,
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "top-level file with line suffix not mistaken for scheme",
			target:     "README.md:12",
			workingDir: dir,
			wantURI:    wantReadmeURI,
			wantClick:  true,
		},
		{
			name:       "relative path with #L fragment",
			target:     "pkg/runtime/loop.go#L42-L50",
			workingDir: dir,
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "relative path with #L..C.. fragment",
			target:     "pkg/runtime/loop.go#L42C5-L50C10",
			workingDir: dir,
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "filename with # takes priority over prefix file",
			target:     "./notes#draft.md",
			workingDir: dir,
			wantURI:    wantHashDraftURI,
			wantClick:  true,
		},
		{
			name:       "filename with # and trailing #L fragment resolves to full filename",
			target:     "./notes#draft.md#L42",
			workingDir: dir,
			wantURI:    wantHashDraftURI,
			wantClick:  true,
		},
		{
			name:       "nonexistent #suffix does not fall back to prefix file",
			target:     "./notes#missing.md",
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "UNC backslash path is not probed",
			target:     `\\server\share\file.go`,
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "UNC forward-slash path is not probed",
			target:     "//server/share/file.go",
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "percent-encoded UNC path is not probed",
			target:     "%5c%5cserver%5cshare%5cfile.go",
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "percent-encoded forward-slash UNC path is not probed",
			target:     "%2f%2fserver%2fshare%2ffile.go",
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "relative path under UNC workingDir is not probed",
			target:     "file.go",
			workingDir: `\\server\share`,
			wantClick:  false,
		},
		{
			name:       "absolute path with line suffix",
			target:     loopFile + ":42:3",
			workingDir: "",
			wantURI:    wantLoopURI,
			wantClick:  true,
		},
		{
			name:       "filename with spaces and hash",
			target:     "my notes #1.md",
			workingDir: dir,
			wantURI:    wantSpaceURI,
			wantClick:  true,
		},
		{
			name:       "percent-encoded filename",
			target:     "my%20notes%20%231.md",
			workingDir: dir,
			wantURI:    wantSpaceURI,
			wantClick:  true,
		},
		{
			name:       "relative path without working dir is not clickable",
			target:     "pkg/runtime/loop.go",
			workingDir: "",
			wantClick:  false,
		},
		{
			name:       "nonexistent file is not clickable",
			target:     "does/not/exist.go",
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "fragment-only anchor is not clickable",
			target:     "#section-1",
			workingDir: dir,
			wantClick:  false,
		},
		{
			name:       "empty target is not clickable",
			target:     "",
			workingDir: dir,
			wantClick:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveLinkTarget(tt.target, tt.workingDir)
			assert.Equal(t, tt.wantClick, got.clickable)
			assert.Equal(t, tt.wantURI, got.uri)
		})
	}
}

func TestResolveLinkTarget_Schemes(t *testing.T) {
	t.Parallel()

	allowed := []string{
		"https://example.com/path?a=1",
		"http://example.com",
		"HTTPS://EXAMPLE.COM",
		"mailto:user@example.com",
		"file:///tmp/example.txt",
	}
	for _, target := range allowed {
		got := resolveLinkTarget(target, "")
		assert.True(t, got.clickable, "expected %q to be clickable", target)
		assert.Equal(t, target, got.uri)
	}

	rejected := []string{
		"javascript:alert(1)",
		"JAVASCRIPT:void(0)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://example.com/file",
		"vscode://file/tmp/a.go",
		"vbscript:msgbox(1)",
	}
	for _, target := range rejected {
		got := resolveLinkTarget(target, "")
		assert.False(t, got.clickable, "expected %q to be rejected", target)
		assert.Empty(t, got.uri)
	}
}

func TestFastRenderer_LocalFileLinksAndFallbacks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
	filePath := filepath.Join(dir, "pkg", "loop.go")
	require.NoError(t, os.WriteFile(filePath, []byte("package pkg\n"), 0o644))
	wantURI := filePathToURI(filePath)

	t.Run("existing relative file link emits file:// OSC 8", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).Render("See [loop.go](pkg/loop.go:42)")
		require.NoError(t, err)
		assert.Contains(t, rendered, "\x1b]8;;"+wantURI+"\x07")
		assert.Contains(t, rendered, "\x1b]8;;\x07")
		assert.Equal(t, "See loop.go", strings.TrimSpace(ansi.Strip(rendered)))
	})

	t.Run("nonexistent file renders as plain text with target and no OSC 8", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).Render("See [missing](does/not/exist.go)")
		require.NoError(t, err)
		assert.NotContains(t, rendered, "\x1b]8;")
		assert.Equal(t, "See missing (does/not/exist.go)", strings.TrimSpace(ansi.Strip(rendered)))
	})

	t.Run("nonexistent file with identical label does not duplicate target", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).Render("See [does/not/exist.go](does/not/exist.go)")
		require.NoError(t, err)
		assert.NotContains(t, rendered, "\x1b]8;")
		assert.Equal(t, "See does/not/exist.go", strings.TrimSpace(ansi.Strip(rendered)))
	})

	t.Run("unsafe scheme renders as plain text with no OSC 8", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).Render("[click](javascript:alert(1))")
		require.NoError(t, err)
		assert.NotContains(t, rendered, "\x1b]8;")
		assert.Equal(t, "click (javascript:alert(1))", strings.TrimSpace(ansi.Strip(rendered)))
	})

	t.Run("balanced parentheses in file target resolve without truncation", func(t *testing.T) {
		t.Parallel()
		parenFile := filepath.Join(dir, "report(2026).md")
		require.NoError(t, os.WriteFile(parenFile, []byte("# 2026\n"), 0o644))
		wantParenURI := filePathToURI(parenFile)

		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).Render("See [report](./report(2026).md:42)")
		require.NoError(t, err)
		assert.Contains(t, rendered, "\x1b]8;;"+wantParenURI+"\x07")
		assert.Equal(t, "See report", strings.TrimSpace(ansi.Strip(rendered)))

		renderedWithURL, err := NewFastRenderer(80).WithWorkingDir(dir).WithShowLinkURLs(true).Render("See [report](./report(2026).md:42)")
		require.NoError(t, err)
		assert.Equal(t, "See report (./report(2026).md:42)", strings.TrimSpace(ansi.Strip(renderedWithURL)))
	})

	t.Run("balanced parentheses in web URL resolve without truncation", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).Render("[Go](https://en.wikipedia.org/wiki/Go_(programming_language))")
		require.NoError(t, err)
		assert.Contains(t, rendered, "\x1b]8;;https://en.wikipedia.org/wiki/Go_(programming_language)\x07")
		assert.Equal(t, "Go", strings.TrimSpace(ansi.Strip(rendered)))
	})
}

func TestFastRenderer_ShowLinkURLs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "README.md")
	require.NoError(t, os.WriteFile(filePath, []byte("# hi\n"), 0o644))
	wantURI := filePathToURI(filePath)

	t.Run("disabled by default hides target when label differs", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).Render("[Docs](https://example.com) and [README](./README.md)")
		require.NoError(t, err)
		assert.Contains(t, rendered, "\x1b]8;;https://example.com\x07")
		assert.Contains(t, rendered, "\x1b]8;;"+wantURI+"\x07")
		assert.Equal(t, "Docs and README", strings.TrimSpace(ansi.Strip(rendered)))
	})

	t.Run("enabled prints target next to clickable links", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithWorkingDir(dir).WithShowLinkURLs(true).Render("[Docs](https://example.com) and [README](./README.md)")
		require.NoError(t, err)
		assert.Contains(t, rendered, "\x1b]8;;https://example.com\x07")
		assert.Contains(t, rendered, "\x1b]8;;"+wantURI+"\x07")
		assert.Equal(t, "Docs (https://example.com) and README (./README.md)", strings.TrimSpace(ansi.Strip(rendered)))
		// Verify width padding stays exact.
		assert.Equal(t, 80, ansi.StringWidth(rendered))
	})

	t.Run("enabled does not duplicate target when text equals URL", func(t *testing.T) {
		t.Parallel()
		rendered, err := NewFastRenderer(80).WithShowLinkURLs(true).Render("[https://example.com](https://example.com)")
		require.NoError(t, err)
		assert.Contains(t, rendered, "\x1b]8;;https://example.com\x07")
		assert.Equal(t, "https://example.com", strings.TrimSpace(ansi.Strip(rendered)))
	})
}

func TestIncrementalRenderer_LinkOptionsAndSetWidth(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(filePath, []byte("package main\n"), 0o644))

	input := "First paragraph.\n\nSee [main](main.go:10) and [site](https://example.com)."

	inc := NewIncrementalRenderer(80).WithWorkingDir(dir).WithShowLinkURLs(true)
	got1, err := inc.Render(input)
	require.NoError(t, err)

	want1, err := NewFastRenderer(80).WithWorkingDir(dir).WithShowLinkURLs(true).Render(input)
	require.NoError(t, err)
	assert.Equal(t, want1, got1)

	// SetWidth rebuilds the fallback renderer and must preserve both options.
	inc.SetWidth(60)
	got2, err := inc.Render(input)
	require.NoError(t, err)

	want2, err := NewFastRenderer(60).WithWorkingDir(dir).WithShowLinkURLs(true).Render(input)
	require.NoError(t, err)
	assert.Equal(t, want2, got2)

	// Toggling ShowLinkURLs off invalidates the cached prefix and re-renders.
	inc.WithShowLinkURLs(false)
	got3, err := inc.Render(input)
	require.NoError(t, err)

	want3, err := NewFastRenderer(60).WithWorkingDir(dir).WithShowLinkURLs(false).Render(input)
	require.NoError(t, err)
	assert.Equal(t, want3, got3)
}

func TestIsLocalDriveType(t *testing.T) {
	t.Parallel()

	assert.True(t, isLocalDriveType(driveFixed))
	assert.True(t, isLocalDriveType(driveRemovable))
	assert.True(t, isLocalDriveType(driveCDROM))
	assert.True(t, isLocalDriveType(driveRAMDisk))

	assert.False(t, isLocalDriveType(driveRemote))
	assert.False(t, isLocalDriveType(0)) // DRIVE_UNKNOWN
	assert.False(t, isLocalDriveType(1)) // DRIVE_NO_ROOT_DIR
}

func TestIsLocalWindowsDrivePath(t *testing.T) {
	t.Parallel()

	var queried []string
	fakeDriveType := func(root string) uint32 {
		queried = append(queried, root)
		switch strings.ToUpper(root) {
		case `C:\`:
			return driveFixed
		case `Z:\`:
			return driveRemote
		default:
			return 0
		}
	}

	assert.True(t, isLocalWindowsDrivePath(`C:\work\loop.go`, fakeDriveType))
	assert.True(t, isLocalWindowsDrivePath(`C:/work/loop.go`, fakeDriveType))
	assert.False(t, isLocalWindowsDrivePath(`Z:\work\loop.go`, fakeDriveType))
	assert.False(t, isLocalWindowsDrivePath(`z:/work/loop.go`, fakeDriveType))
	assert.Equal(t, []string{`C:\`, `C:\`, `Z:\`, `z:\`}, queried)

	// UNC paths must be rejected before querying drive type.
	queried = nil
	assert.False(t, isLocalWindowsDrivePath(`\\server\share\loop.go`, fakeDriveType))
	assert.False(t, isLocalWindowsDrivePath(`//server/share/loop.go`, fakeDriveType))
	assert.Empty(t, queried)
}

// Not parallel: overrides package-level filesystem hooks.
func TestResolveLinkTarget_MappedDriveNotProbed(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "loop.go"), []byte("package main\n"), 0o644))

	origLocal := isLocalPath
	origStat := statFile
	origOpenRoot := openRootHandle
	t.Cleanup(func() {
		isLocalPath = origLocal
		statFile = origStat
		openRootHandle = origOpenRoot
	})

	probeCalls := 0
	statFile = func(name string) (os.FileInfo, error) {
		probeCalls++
		return os.Stat(name)
	}
	openRootHandle = func(root string) (dirHandle, error) {
		probeCalls++
		return openOSRootHandle(root)
	}

	// Wire locality through isLocalWindowsDrivePath with a mapped drive (Z: -> DRIVE_REMOTE)
	// vs a fixed drive (C: -> DRIVE_FIXED) so the drive-type check itself is exercised.
	fakeDriveType := func(root string) uint32 {
		if strings.EqualFold(root, `C:\`) {
			return driveFixed
		}
		return driveRemote
	}

	isLocalPath = func(resolved string) bool {
		return isLocalWindowsDrivePath(`Z:\`+filepath.Base(resolved), fakeDriveType)
	}

	// Relative link joined to a mapped-drive workingDir must never reach stat/openRoot.
	gotRel := resolveLinkTarget("loop.go:42", dir)
	assert.False(t, gotRel.clickable)
	assert.Empty(t, gotRel.uri)

	// Absolute link on a mapped drive must never reach stat/openRoot.
	gotAbs := resolveLinkTarget(filepath.Join(dir, "loop.go"), "")
	assert.False(t, gotAbs.clickable)
	assert.Empty(t, gotAbs.uri)

	assert.Zero(t, probeCalls, "render-time link resolution must not probe paths on mapped drives")

	// Control: when the same check sees a fixed drive (C: -> DRIVE_FIXED), resolution proceeds.
	isLocalPath = func(resolved string) bool {
		return isLocalWindowsDrivePath(`C:\`+filepath.Base(resolved), fakeDriveType)
	}
	gotFixed := resolveLinkTarget("loop.go:42", dir)
	assert.True(t, gotFixed.clickable)
	assert.Positive(t, probeCalls)
}

type stubFileInfo struct {
	name string
	mode fs.FileMode
}

func (s stubFileInfo) Name() string       { return s.name }
func (s stubFileInfo) Size() int64        { return 0 }
func (s stubFileInfo) Mode() fs.FileMode  { return s.mode }
func (s stubFileInfo) ModTime() time.Time { return time.Time{} }
func (s stubFileInfo) IsDir() bool        { return s.mode.IsDir() }
func (s stubFileInfo) Sys() any           { return nil }

type stubDirNode struct {
	info     stubFileInfo
	children map[string]*stubDirNode
}

type stubDirHandle struct {
	path   string
	node   *stubDirNode
	probed *[]string
}

func (h *stubDirHandle) Lstat(name string) (os.FileInfo, error) {
	*h.probed = append(*h.probed, h.path+name)
	if name == "." {
		return h.node.info, nil
	}
	child, ok := h.node.children[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return child.info, nil
}

func (h *stubDirHandle) OpenDir(name string) (dirHandle, error) {
	child, ok := h.node.children[name]
	if !ok || !child.info.IsDir() {
		return nil, os.ErrNotExist
	}
	return &stubDirHandle{
		path:   h.path + name + `\`,
		node:   child,
		probed: h.probed,
	}, nil
}

func (h *stubDirHandle) Close() error { return nil }

type recordingDirHandle struct {
	inner  dirHandle
	prefix string
	probed *[]string
}

func (h recordingDirHandle) Lstat(name string) (os.FileInfo, error) {
	*h.probed = append(*h.probed, filepath.Join(h.prefix, name))
	return h.inner.Lstat(name)
}

func (h recordingDirHandle) OpenDir(name string) (dirHandle, error) {
	sub, err := h.inner.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return recordingDirHandle{
		inner:  sub,
		prefix: filepath.Join(h.prefix, name),
		probed: h.probed,
	}, nil
}

func (h recordingDirHandle) Close() error { return h.inner.Close() }

func TestWalkLocalPathNoFollow_SymlinkRejected(t *testing.T) {
	t.Parallel()

	isSymlink := func(fi os.FileInfo) bool {
		return fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
	}

	t.Run("windows fixed-drive path through symlink stops before target", func(t *testing.T) {
		t.Parallel()

		rootNode := &stubDirNode{
			info: stubFileInfo{name: `C:\`, mode: fs.ModeDir | 0o755},
			children: map[string]*stubDirNode{
				"work": {
					info: stubFileInfo{name: "work", mode: fs.ModeDir | 0o755},
					children: map[string]*stubDirNode{
						"real.go":     {info: stubFileInfo{name: "real.go", mode: 0o644}},
						"filelink.go": {info: stubFileInfo{name: "filelink.go", mode: fs.ModeSymlink | 0o777}},
						"remote-dir":  {info: stubFileInfo{name: "remote-dir", mode: fs.ModeSymlink | 0o777}},
					},
				},
			},
		}

		var probed []string
		openRoot := func(root string) (dirHandle, error) {
			if root != `C:\` {
				return nil, os.ErrNotExist
			}
			return &stubDirHandle{path: root, node: rootNode, probed: &probed}, nil
		}

		assert.True(t, walkLocalPathNoFollow(`C:\work\real.go`, openRoot, isSymlink))
		assert.Equal(t, []string{`C:\work`, `C:\work\real.go`}, probed)

		probed = nil
		assert.False(t, walkLocalPathNoFollow(`C:\work\filelink.go`, openRoot, isSymlink))
		assert.Equal(t, []string{`C:\work`, `C:\work\filelink.go`}, probed)

		// Intermediate directory symlink pointing to an SMB share must stop at
		// C:\work\remote-dir and never open or probe C:\work\remote-dir\secret.go.
		probed = nil
		assert.False(t, walkLocalPathNoFollow(`C:\work\remote-dir\secret.go`, openRoot, isSymlink))
		assert.Equal(t, []string{`C:\work`, `C:\work\remote-dir`}, probed)
	})

	t.Run("real filesystem symlinks rejected via os.Root without descending", func(t *testing.T) {
		t.Parallel()

		dir, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		subDir := filepath.Join(dir, "real")
		require.NoError(t, os.Mkdir(subDir, 0o755))
		realFile := filepath.Join(subDir, "loop.go")
		require.NoError(t, os.WriteFile(realFile, []byte("package main\n"), 0o644))

		dirLink := filepath.Join(dir, "symdir")
		if err := os.Symlink(subDir, dirLink); err != nil {
			t.Skipf("symlinks unavailable in this environment: %v", err)
		}
		fileLink := filepath.Join(dir, "symfile.go")
		require.NoError(t, os.Symlink(realFile, fileLink))

		assert.True(t, walkLocalPathNoFollow(realFile, openOSRootHandle, isSymlink))
		assert.False(t, walkLocalPathNoFollow(fileLink, openOSRootHandle, isSymlink))

		var probed []string
		recordingOpenRoot := func(root string) (dirHandle, error) {
			h, err := openOSRootHandle(root)
			if err != nil {
				return nil, err
			}
			return recordingDirHandle{inner: h, prefix: root, probed: &probed}, nil
		}
		throughLink := filepath.Join(dirLink, "loop.go")
		assert.False(t, walkLocalPathNoFollow(throughLink, recordingOpenRoot, isSymlink))
		assert.NotContains(t, probed, throughLink, "walk must stop at symlink directory without probing its child")
	})
}

// Not parallel: overrides package-level filesystem hooks.
func TestResolveLinkTarget_LocalDriveSymlinkNotFollowed(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	subDir := filepath.Join(dir, "real")
	require.NoError(t, os.Mkdir(subDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "loop.go"), []byte("package main\n"), 0o644))

	dirLink := filepath.Join(dir, "remote-link")
	if err := os.Symlink(subDir, dirLink); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}

	origExists := localFileExists
	t.Cleanup(func() { localFileExists = origExists })

	var probed []string
	localFileExists = func(path string) bool {
		return walkLocalPathNoFollow(path, func(root string) (dirHandle, error) {
			h, err := openOSRootHandle(root)
			if err != nil {
				return nil, err
			}
			return recordingDirHandle{inner: h, prefix: root, probed: &probed}, nil
		}, func(fi os.FileInfo) bool {
			return fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
		})
	}

	// Regular local path resolves to a file:// URI.
	gotReal := resolveLinkTarget("real/loop.go:42", dir)
	assert.True(t, gotReal.clickable)
	assert.Equal(t, filePathToURI(filepath.Join(subDir, "loop.go")), gotReal.uri)

	// Path traversing a symlink on the local drive is rejected without probing
	// past the symlink component.
	probed = nil
	gotLink := resolveLinkTarget("remote-link/loop.go:42", dir)
	assert.False(t, gotLink.clickable)
	assert.Empty(t, gotLink.uri)
	assert.NotContains(t, probed, filepath.Join(dirLink, "loop.go"))
}
