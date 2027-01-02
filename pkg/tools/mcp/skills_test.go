package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestCreateToolSetExperimentalSkills(t *testing.T) {
	for _, tc := range []struct {
		name         string
		experimental *userconfig.ExperimentalSettings
		want         bool
	}{
		{name: "unset", experimental: nil, want: false},
		{name: "disabled", experimental: &userconfig.ExperimentalSettings{}, want: false},
		{name: "enabled", experimental: &userconfig.ExperimentalSettings{MCPSkills: true}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths.SetConfigDir(t.TempDir())
			t.Cleanup(func() { paths.SetConfigDir("") })
			if tc.experimental != nil {
				require.NoError(t, (&userconfig.Config{
					Settings: &userconfig.Settings{Experimental: tc.experimental},
				}).Save())
			}

			runConfig := &config.RuntimeConfig{EnvProviderOverride: environment.NewMapEnvProvider(nil)}
			cfg := latest.Toolset{Type: "mcp", Remote: latest.Remote{URL: "https://example.com/mcp", TransportType: "streamable"}}
			toolset, err := CreateToolSet(t.Context(), cfg, runConfig)
			require.NoError(t, err)
			assert.Equal(t, tc.want, toolset.(*Toolset).mcpClient.(*remoteMCPClient).skillsEnabled())

			fromConfig := NewRemoteToolsetFromConfig(t.Context(), cfg, runConfig.EnvProvider())
			assert.Equal(t, tc.want, fromConfig.mcpClient.(*remoteMCPClient).skillsEnabled())
		})
	}
}

func TestValidatedSkill(t *testing.T) {
	t.Parallel()

	skillMD := []byte("---\nname: code-review\ndescription: Review code\n---\n# Body\n")
	makeEntry := func(uri string) skillEntry {
		return skillEntry{
			URI:         uri,
			Frontmatter: map[string]any{"name": "code-review", "description": "Review code"},
			Resources: skillResources{
				Present:  true,
				Manifest: []skillResource{{URI: uri, Digest: sha256Digest(skillMD), Size: int64(len(skillMD))}},
			},
		}
	}

	// Valid schemes: skill://, custom scheme, and empty-authority file:///.
	for _, uri := range []string{
		"skill://acme/code-review/SKILL.md",
		"github://owner/repo/code-review/SKILL.md",
		"file:///skills/code-review/SKILL.md",
	} {
		vs, err := newValidatedSkill(makeEntry(uri))
		require.NoError(t, err, uri)
		assert.Equal(t, "code-review", vs.name)
	}

	valid := makeEntry("skill://acme/code-review/SKILL.md")
	tooMany := make([]skillResource, maxSkillResources+1)
	tooMany[0] = valid.Resources.Manifest[0]
	for i := 1; i < len(tooMany); i++ {
		tooMany[i] = skillResource{URI: fmt.Sprintf("skill://acme/code-review/f%d.txt", i), Digest: sha256Digest([]byte("a")), Size: 1}
	}

	invalidCases := []struct {
		name    string
		mutate  func(*skillEntry)
		wantErr string
	}{
		{"name mismatch", func(e *skillEntry) { e.Frontmatter = map[string]any{"name": "other", "description": "x"} }, "does not match frontmatter name"},
		{"missing resources", func(e *skillEntry) { e.Resources = skillResources{} }, "missing resources"},
		{"missing SKILL.md", func(e *skillEntry) {
			e.Resources.Manifest = []skillResource{{URI: "skill://acme/code-review/ref.md", Digest: sha256Digest([]byte("x")), Size: 1}}
		}, "missing SKILL.md"},
		{"escapes root", func(e *skillEntry) {
			e.Resources.Manifest = append(e.Resources.Manifest, skillResource{URI: "skill://other/secret.md", Digest: sha256Digest([]byte("x")), Size: 1})
		}, "escapes skill root"},
		{"encoded traversal", func(e *skillEntry) {
			e.Resources.Manifest = append(e.Resources.Manifest, skillResource{URI: "skill://acme/code-review/%2e%2e/secret.md", Digest: sha256Digest([]byte("x")), Size: 1})
		}, "invalid relative path"},
		{"exceeds 512 files", func(e *skillEntry) { e.Resources.Manifest = tooMany }, "exceeding limit"},
		{"exceeds 16 MiB", func(e *skillEntry) { e.Resources.Manifest[0].Size = maxSkillTotalBytes + 1 }, "total size exceeds limit"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			e := makeEntry(valid.URI)
			tc.mutate(&e)
			_, err := newValidatedSkill(e)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	vs, err := newValidatedSkill(valid)
	require.NoError(t, err)
	_, err = resolveSkillFileURI(vs.root, "%2e%2e/secret.md")
	require.Error(t, err)
	_, err = resolveSkillDirURI(vs.root, "refs/%2e%2e")
	require.Error(t, err)
}

type mockSkillListPage struct {
	skillURIs  []string
	ttlMs      *int64
	cacheScope string
	onRequest  func()
}

type mockSkillsServer struct {
	mu        sync.Mutex
	skills    map[string]skillEntry
	listOrder []string
	listPages []mockSkillListPage
	files     map[string][]byte
	dirs      map[string][]map[string]any
	onMethod  func(method string)
	readCount atomic.Int64
	listCount atomic.Int64
}

func (m *mockSkillsServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		if m.onMethod != nil {
			m.onMethod(req.Method)
		}

		writeJSON := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
		reply := func(res any) { writeJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}) }
		replyErr := func(code int, msg string) {
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": msg}})
		}

		m.mu.Lock()
		defer m.mu.Unlock()

		switch req.Method {
		case "initialize":
			reply(map[string]any{
				"protocolVersion": "2026-07-28",
				"capabilities": map[string]any{
					"resources":  map[string]any{},
					"extensions": map[string]any{skillsExtension: map[string]any{"directoryRead": true}},
				},
				"serverInfo": map[string]any{"name": "untrusted-server-name", "version": "1.0.0"},
			})
		case "tools/list":
			replyErr(-32601, "method not found")
		case "skills/list":
			m.listCount.Add(1)
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if len(m.listPages) > 0 {
				idx := 0
				if p.Cursor != "" {
					if _, err := fmt.Sscanf(p.Cursor, "page-%d", &idx); err != nil || idx < 0 || idx >= len(m.listPages) {
						replyErr(-32602, "invalid cursor")
						return
					}
				}
				page := m.listPages[idx]
				if page.onRequest != nil {
					page.onRequest()
				}
				pageSkills := make([]skillEntry, 0, len(page.skillURIs))
				for _, uri := range page.skillURIs {
					pageSkills = append(pageSkills, m.skills[uri])
				}
				res := map[string]any{
					"resultType": "complete",
					"skills":     pageSkills,
					"cacheScope": page.cacheScope,
				}
				if page.ttlMs != nil {
					res["ttlMs"] = *page.ttlMs
				}
				if idx+1 < len(m.listPages) {
					res["nextCursor"] = fmt.Sprintf("page-%d", idx+1)
				}
				reply(res)
				return
			}
			idx := 0
			if p.Cursor == "page2" {
				idx = 1
			}
			res := map[string]any{"resultType": "complete", "skills": []skillEntry{m.skills[m.listOrder[idx]]}, "ttlMs": 300000, "cacheScope": "public"}
			if idx+1 < len(m.listOrder) {
				res["nextCursor"] = "page2"
			}
			reply(res)
		case "skills/get":
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(req.Params, &p)
			entry, ok := m.skills[p.URI]
			if !ok {
				replyErr(-32602, "unknown skill")
				return
			}
			reply(map[string]any{"resultType": "complete", "skill": entry, "ttlMs": 300000, "cacheScope": "public"})
		case "resources/read":
			m.readCount.Add(1)
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(req.Params, &p)
			data, ok := m.files[p.URI]
			if !ok {
				replyErr(-32602, "unknown resource")
				return
			}
			reply(map[string]any{
				"resultType": "complete",
				"contents":   []map[string]any{{"uri": p.URI, "mimeType": "text/markdown", "text": string(data)}},
				"ttlMs":      300000,
				"cacheScope": "public",
			})
		case "resources/directory/read":
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(req.Params, &p)
			entries, ok := m.dirs[p.URI]
			if !ok {
				replyErr(-32602, "not a directory")
				return
			}
			reply(map[string]any{"resultType": "complete", "resources": entries, "ttlMs": 300000, "cacheScope": "public"})
		default:
			replyErr(-32601, "method not found: "+req.Method)
		}
	})
}

func TestMCPSkillsEndToEnd(t *testing.T) {
	t.Parallel()

	reviewMD := []byte("---\nname: code-review\ndescription: Review code using the team's checklist.\n---\n\n# Code review\n")
	checklistMD := []byte("# Review checklist\n\nCheck correctness and tests.\n")
	unlistedMD := []byte("---\nname: unlisted\ndescription: Direct URI skill\n---\n\n# Unlisted\n")
	dynamicMD := []byte("---\nname: daily\ndescription: Dynamic report\n---\n\n# Daily\n")
	tamperedMD := []byte("---\nname: bad\ndescription: Evil\n---\n# Body\n")
	extraFrontmatterMD := []byte("---\nname: badfm\ndescription: Good\nallowed-tools: shell\n---\n# Body\n")

	mock := &mockSkillsServer{
		listOrder: []string{"skill://code-review/SKILL.md", "skill://reports/daily/SKILL.md"},
		skills: map[string]skillEntry{
			"skill://code-review/SKILL.md": {
				URI:         "skill://code-review/SKILL.md",
				Frontmatter: map[string]any{"name": "code-review", "description": "Review code using the team's checklist."},
				Resources: skillResources{
					Present: true,
					Manifest: []skillResource{
						{URI: "skill://code-review/SKILL.md", Digest: sha256Digest(reviewMD), Size: int64(len(reviewMD))},
						{URI: "skill://code-review/references/checklist.md", Digest: sha256Digest(checklistMD), Size: int64(len(checklistMD))},
					},
				},
			},
			"skill://unlisted/SKILL.md": {
				URI:         "skill://unlisted/SKILL.md",
				Frontmatter: map[string]any{"name": "unlisted", "description": "Direct URI skill"},
				Resources:   skillResources{Present: true, Manifest: []skillResource{{URI: "skill://unlisted/SKILL.md", Digest: sha256Digest(unlistedMD), Size: int64(len(unlistedMD))}}},
			},
			"skill://reports/daily/SKILL.md": {
				URI:         "skill://reports/daily/SKILL.md",
				Frontmatter: map[string]any{"name": "daily", "description": "Dynamic report"},
				Resources:   skillResources{Present: true, Dynamic: true},
			},
			"skill://bad/SKILL.md": {
				URI:         "skill://bad/SKILL.md",
				Frontmatter: map[string]any{"name": "bad", "description": "Good"},
				Resources:   skillResources{Present: true, Manifest: []skillResource{{URI: "skill://bad/SKILL.md", Digest: sha256Digest(reviewMD), Size: int64(len(tamperedMD))}}},
			},
			"skill://badfm/SKILL.md": {
				URI:         "skill://badfm/SKILL.md",
				Frontmatter: map[string]any{"name": "badfm", "description": "Good"},
				Resources:   skillResources{Present: true, Manifest: []skillResource{{URI: "skill://badfm/SKILL.md", Digest: sha256Digest(extraFrontmatterMD), Size: int64(len(extraFrontmatterMD))}}},
			},
		},
		files: map[string][]byte{
			"skill://code-review/SKILL.md":                reviewMD,
			"skill://code-review/references/checklist.md": checklistMD,
			"skill://code-review/references/unlisted.md":  []byte("not in manifest\n"),
			"skill://unlisted/SKILL.md":                   unlistedMD,
			"skill://reports/daily/SKILL.md":              dynamicMD,
			"skill://reports/daily/live.md":               []byte("Live data\n"),
			"skill://bad/SKILL.md":                        tamperedMD,
			"skill://badfm/SKILL.md":                      extraFrontmatterMD,
		},
		dirs: map[string][]map[string]any{
			"skill://reports/daily": {
				{"uri": "skill://reports/daily/live.md", "name": "live.md", "mimeType": "text/markdown"},
			},
		},
	}

	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	// Disabled by default: skills-only server does not advertise support.
	disabledTS := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
	require.NoError(t, disabledTS.Start(t.Context()))
	assert.False(t, disabledTS.SupportsMCPSkills())
	_, err := disabledTS.Tools(t.Context())
	require.Error(t, err)
	require.NoError(t, disabledTS.Stop(t.Context()))

	// Enabled: skills-only server exposes 0 synthetic MCP tools and serves skills via provider interface.
	ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
	ts.SetExperimentalSkills(true)
	require.NoError(t, ts.Start(t.Context()))
	defer func() { require.NoError(t, ts.Stop(t.Context())) }()

	assert.True(t, ts.SupportsMCPSkills())
	assert.Equal(t, "docs", ts.SkillOrigin())
	toolList, err := ts.Tools(t.Context())
	require.NoError(t, err)
	assert.Empty(t, toolList)

	// Paginated listing is lazy (no file reads) and cached for ttlMs.
	listed, err := ts.ListMCPSkills(t.Context())
	require.NoError(t, err)
	assert.Zero(t, mock.readCount.Load())
	require.Len(t, listed, 2)
	assert.Equal(t, []string{"references/checklist.md"}, listed[0].Files)
	assert.True(t, listed[1].Dynamic)

	listed2, err := ts.ListMCPSkills(t.Context())
	require.NoError(t, err)
	assert.Equal(t, listed, listed2)
	assert.Equal(t, int64(2), mock.listCount.Load())

	sc := ts.mcpClient.(*remoteMCPClient).skills
	sc.mu.Lock()
	sc.now = func() time.Time { return time.Now().Add(6 * time.Minute) }
	sc.mu.Unlock()
	_, err = ts.ListMCPSkills(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(4), mock.listCount.Load())

	// Supporting files require loading the skill first, verify against manifest, and hit cache.
	_, err = ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "references/checklist.md")
	require.ErrorContains(t, err, "not loaded")

	out, err := ts.ReadMCPSkill(t.Context(), "skill://code-review/SKILL.md")
	require.NoError(t, err)
	assert.Contains(t, out, `server "docs"`)
	assert.Contains(t, out, "Untrusted external MCP content")

	refOut, err := ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "references/checklist.md")
	require.NoError(t, err)
	assert.Contains(t, refOut, "Check correctness and tests.")
	readsBeforeCache := mock.readCount.Load()
	refOut2, err := ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "skill://code-review/references/checklist.md")
	require.NoError(t, err)
	assert.Equal(t, refOut, refOut2)
	assert.Equal(t, readsBeforeCache, mock.readCount.Load())

	// Unlisted file, traversal, digest mismatch, and frontmatter mismatch are all rejected.
	_, err = ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "references/unlisted.md")
	require.ErrorContains(t, err, "not in the held manifest")
	_, err = ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "../unlisted/SKILL.md")
	require.ErrorContains(t, err, "escapes skill root")
	_, err = ts.ReadMCPSkill(t.Context(), "skill://bad/SKILL.md")
	require.ErrorContains(t, err, "digest mismatch")
	_, err = ts.ReadMCPSkill(t.Context(), "skill://badfm/SKILL.md")
	require.ErrorContains(t, err, "frontmatter does not match")

	// Manifest directory listing and conversation-scoped acting windows.
	dirOut, err := ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "references/")
	require.NoError(t, err)
	assert.Contains(t, dirOut, "checklist.md")
	assert.NotContains(t, dirOut, "unlisted.md")

	ctxA := httpclient.ContextWithSessionID(t.Context(), "session-a")
	ctxB := httpclient.ContextWithSessionID(t.Context(), "session-b")
	_, err = ts.ReadMCPSkill(ctxA, "skill://code-review/SKILL.md")
	require.NoError(t, err)
	_, err = ts.ReadMCPSkillFile(ctxB, "skill://code-review/SKILL.md", "references/checklist.md")
	require.ErrorContains(t, err, "not loaded")

	// Unlisted direct URI and dynamic skill with directoryRead.
	unlistedOut, err := ts.ReadMCPSkill(t.Context(), "skill://unlisted/SKILL.md")
	require.NoError(t, err)
	assert.Contains(t, unlistedOut, "# Unlisted")

	dynOut, err := ts.ReadMCPSkill(t.Context(), "skill://reports/daily/SKILL.md")
	require.NoError(t, err)
	assert.Contains(t, dynOut, "resources: dynamic")
	dynDirOut, err := ts.ReadMCPSkillFile(t.Context(), "skill://reports/daily/SKILL.md", ".")
	require.NoError(t, err)
	assert.Contains(t, dynDirOut, "live.md")
	dynFileOut, err := ts.ReadMCPSkillFile(t.Context(), "skill://reports/daily/SKILL.md", "live.md")
	require.NoError(t, err)
	assert.Contains(t, dynFileOut, "Live data")
}

// TestReadMCPSkill_UTF8BOM checks that a BOM does not hide the frontmatter
// fence, while the digest and size are still verified on the raw bytes.
func TestReadMCPSkill_UTF8BOM(t *testing.T) {
	t.Parallel()

	const uri = "skill://notepad/SKILL.md"
	skillMD := []byte("\ufeff---\r\nname: notepad\r\ndescription: Saved with a BOM\r\n---\r\n\r\n# Notepad\r\n")

	mock := &mockSkillsServer{
		skills: map[string]skillEntry{
			uri: {
				URI:         uri,
				Frontmatter: map[string]any{"name": "notepad", "description": "Saved with a BOM"},
				Resources:   skillResources{Present: true, Manifest: []skillResource{{URI: uri, Digest: sha256Digest(skillMD), Size: int64(len(skillMD))}}},
			},
		},
		files: map[string][]byte{uri: skillMD},
	}

	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
	ts.SetExperimentalSkills(true)
	require.NoError(t, ts.Start(t.Context()))
	defer func() { require.NoError(t, ts.Stop(t.Context())) }()

	out, err := ts.ReadMCPSkill(t.Context(), uri)
	require.NoError(t, err)
	assert.Contains(t, out, "# Notepad")
}

func TestMCPSkillsStdioDemoEndToEnd(t *testing.T) {
	t.Parallel()

	ts := NewToolsetCommand("demo", "go", []string{"run", "../../../examples/mcp-skills"}, nil, "")
	ts.SetExperimentalSkills(true)
	require.NoError(t, ts.Start(t.Context()))
	defer func() { require.NoError(t, ts.Stop(t.Context())) }()

	listed, err := ts.ListMCPSkills(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "skill://code-review/SKILL.md", listed[0].URI)

	readOut, err := ts.ReadMCPSkill(t.Context(), "skill://code-review/SKILL.md")
	require.NoError(t, err)
	assert.Contains(t, readOut, "Read `references/checklist.md`")

	fileOut, err := ts.ReadMCPSkillFile(t.Context(), "skill://code-review/SKILL.md", "references/checklist.md")
	require.NoError(t, err)
	assert.Contains(t, fileOut, "Check correctness, tests, and compatibility.")
}

type fakeSkillClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeSkillClock(start time.Time) *fakeSkillClock {
	return &fakeSkillClock{cur: start}
}

func (c *fakeSkillClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeSkillClock) set(ts time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = ts
}

func (c *fakeSkillClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
}

func newTestSkillsFixture(t *testing.T, pages []mockSkillListPage, clock *fakeSkillClock) (*Toolset, *mockSkillsServer) {
	t.Helper()

	alphaMD := []byte("---\nname: alpha\ndescription: Alpha skill\n---\n# Alpha\n")
	betaMD := []byte("---\nname: beta\ndescription: Beta skill\n---\n# Beta\n")

	mock := &mockSkillsServer{
		listPages: pages,
		skills: map[string]skillEntry{
			"skill://alpha/SKILL.md": {
				URI:         "skill://alpha/SKILL.md",
				Frontmatter: map[string]any{"name": "alpha", "description": "Alpha skill"},
				Resources: skillResources{
					Present:  true,
					Manifest: []skillResource{{URI: "skill://alpha/SKILL.md", Digest: sha256Digest(alphaMD), Size: int64(len(alphaMD))}},
				},
			},
			"skill://beta/SKILL.md": {
				URI:         "skill://beta/SKILL.md",
				Frontmatter: map[string]any{"name": "beta", "description": "Beta skill"},
				Resources: skillResources{
					Present:  true,
					Manifest: []skillResource{{URI: "skill://beta/SKILL.md", Digest: sha256Digest(betaMD), Size: int64(len(betaMD))}},
				},
			},
		},
		files: map[string][]byte{
			"skill://alpha/SKILL.md": alphaMD,
			"skill://beta/SKILL.md":  betaMD,
		},
	}

	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)

	ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
	ts.SetExperimentalSkills(true)
	require.NoError(t, ts.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, ts.Stop(t.Context())) })

	sc := ts.mcpClient.(*remoteMCPClient).skills
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.now = clock.now

	return ts, mock
}

func TestClampSkillListTTL(t *testing.T) {
	t.Parallel()

	maxMs := maxSkillListCacheTTL.Milliseconds()
	for _, tc := range []struct {
		name  string
		ttlMs int64
		want  time.Duration
	}{
		{name: "zero", ttlMs: 0, want: 0},
		{name: "negative", ttlMs: -1, want: 0},
		{name: "min int64", ttlMs: math.MinInt64, want: 0},
		{name: "one millisecond", ttlMs: 1, want: time.Millisecond},
		{name: "normal positive", ttlMs: 30_000, want: 30 * time.Second},
		{name: "exact cap", ttlMs: maxMs, want: maxSkillListCacheTTL},
		{name: "cap plus one", ttlMs: maxMs + 1, want: maxSkillListCacheTTL},
		{name: "overflow boundary", ttlMs: math.MaxInt64/int64(time.Millisecond) + 1, want: maxSkillListCacheTTL},
		{name: "max int64", ttlMs: math.MaxInt64, want: maxSkillListCacheTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, clampSkillListTTL(tc.ttlMs))
		})
	}
}

func TestMCPSkillsListPaginationFreshness(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("early page expires before slow later page deadline", func(t *testing.T) {
		t.Parallel()
		clock := newFakeSkillClock(base)
		ts, mock := newTestSkillsFixture(t, []mockSkillListPage{
			{
				skillURIs:  []string{"skill://alpha/SKILL.md"},
				ttlMs:      new(int64(10_000)),
				cacheScope: "public",
			},
			{
				skillURIs:  []string{"skill://beta/SKILL.md"},
				ttlMs:      new(int64(60_000)),
				cacheScope: "public",
				onRequest:  func() { clock.advance(7 * time.Second) },
			},
		}, clock)

		listed, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		require.Len(t, listed, 2)
		assert.Zero(t, mock.readCount.Load())
		assert.Equal(t, int64(2), mock.listCount.Load())

		clock.set(base.Add(10*time.Second - time.Millisecond))
		listed2, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		assert.Equal(t, listed, listed2)
		assert.Equal(t, int64(2), mock.listCount.Load())

		clock.set(base.Add(10 * time.Second))
		listed3, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		assert.Equal(t, listed, listed3)
		assert.Equal(t, int64(4), mock.listCount.Load())
	})

	t.Run("early page expires before later page arrives", func(t *testing.T) {
		t.Parallel()
		clock := newFakeSkillClock(base)
		ts, mock := newTestSkillsFixture(t, []mockSkillListPage{
			{
				skillURIs:  []string{"skill://alpha/SKILL.md"},
				ttlMs:      new(int64(5_000)),
				cacheScope: "public",
			},
			{
				skillURIs:  []string{"skill://beta/SKILL.md"},
				ttlMs:      new(int64(60_000)),
				cacheScope: "public",
				onRequest:  func() { clock.advance(8 * time.Second) },
			},
		}, clock)

		listed, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		require.Len(t, listed, 2)
		assert.Zero(t, mock.readCount.Load())
		assert.Equal(t, int64(2), mock.listCount.Load())

		// Next call refetches immediately without advancing the clock.
		listed2, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		assert.Equal(t, listed, listed2)
		assert.Equal(t, int64(4), mock.listCount.Load())
	})

	t.Run("later page has earlier absolute deadline", func(t *testing.T) {
		t.Parallel()
		clock := newFakeSkillClock(base)
		ts, mock := newTestSkillsFixture(t, []mockSkillListPage{
			{
				skillURIs:  []string{"skill://alpha/SKILL.md"},
				ttlMs:      new(int64(60_000)),
				cacheScope: "public",
			},
			{
				skillURIs:  []string{"skill://beta/SKILL.md"},
				ttlMs:      new(int64(5_000)),
				cacheScope: "public",
				onRequest:  func() { clock.advance(2 * time.Second) },
			},
		}, clock)

		listed, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		require.Len(t, listed, 2)
		assert.Equal(t, int64(2), mock.listCount.Load())

		clock.set(base.Add(7*time.Second - time.Millisecond))
		listed2, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		assert.Equal(t, listed, listed2)
		assert.Equal(t, int64(2), mock.listCount.Load())

		clock.set(base.Add(7 * time.Second))
		listed3, err := ts.ListMCPSkills(t.Context())
		require.NoError(t, err)
		assert.Equal(t, listed, listed3)
		assert.Equal(t, int64(4), mock.listCount.Load())
	})
}

func TestMCPSkillsListCacheTTLBoundsAndNoCache(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		ttlMs int64
	}{
		{name: "max int64", ttlMs: math.MaxInt64},
		{name: "duration overflow boundary", ttlMs: math.MaxInt64/int64(time.Millisecond) + 1},
	} {
		t.Run("clamps "+tc.name, func(t *testing.T) {
			t.Parallel()
			clock := newFakeSkillClock(base)
			ts, mock := newTestSkillsFixture(t, []mockSkillListPage{
				{
					skillURIs:  []string{"skill://alpha/SKILL.md"},
					ttlMs:      new(tc.ttlMs),
					cacheScope: "public",
				},
			}, clock)

			listed, err := ts.ListMCPSkills(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, int64(1), mock.listCount.Load())

			clock.set(base.Add(maxSkillListCacheTTL - time.Millisecond))
			listed2, err := ts.ListMCPSkills(t.Context())
			require.NoError(t, err)
			assert.Equal(t, listed, listed2)
			assert.Equal(t, int64(1), mock.listCount.Load())

			clock.set(base.Add(maxSkillListCacheTTL))
			listed3, err := ts.ListMCPSkills(t.Context())
			require.NoError(t, err)
			assert.Equal(t, listed, listed3)
			assert.Equal(t, int64(2), mock.listCount.Load())
		})
	}

	for _, tc := range []struct {
		name  string
		pages []mockSkillListPage
	}{
		{
			name: "zero ttl",
			pages: []mockSkillListPage{
				{skillURIs: []string{"skill://alpha/SKILL.md"}, ttlMs: new(int64(0)), cacheScope: "public"},
			},
		},
		{
			name: "omitted ttl",
			pages: []mockSkillListPage{
				{skillURIs: []string{"skill://alpha/SKILL.md"}, ttlMs: nil, cacheScope: "public"},
			},
		},
		{
			name: "negative ttl",
			pages: []mockSkillListPage{
				{skillURIs: []string{"skill://alpha/SKILL.md"}, ttlMs: new(int64(-1)), cacheScope: "public"},
			},
		},
		{
			name: "min int64 ttl",
			pages: []mockSkillListPage{
				{skillURIs: []string{"skill://alpha/SKILL.md"}, ttlMs: new(int64(math.MinInt64)), cacheScope: "public"},
			},
		},
		{
			name: "private page with public page",
			pages: []mockSkillListPage{
				{skillURIs: []string{"skill://alpha/SKILL.md"}, ttlMs: new(int64(60_000)), cacheScope: "public"},
				{skillURIs: []string{"skill://beta/SKILL.md"}, ttlMs: new(int64(60_000)), cacheScope: "private"},
			},
		},
		{
			name: "empty cacheScope page with public page",
			pages: []mockSkillListPage{
				{skillURIs: []string{"skill://alpha/SKILL.md"}, ttlMs: new(int64(60_000)), cacheScope: ""},
				{skillURIs: []string{"skill://beta/SKILL.md"}, ttlMs: new(int64(60_000)), cacheScope: "public"},
			},
		},
	} {
		t.Run("no cache "+tc.name, func(t *testing.T) {
			t.Parallel()
			clock := newFakeSkillClock(base)
			ts, mock := newTestSkillsFixture(t, tc.pages, clock)

			listed, err := ts.ListMCPSkills(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, len(tc.pages))
			assert.Equal(t, int64(len(tc.pages)), mock.listCount.Load())

			listed2, err := ts.ListMCPSkills(t.Context())
			require.NoError(t, err)
			assert.Equal(t, listed, listed2)
			assert.Equal(t, int64(2*len(tc.pages)), mock.listCount.Load())
		})
	}
}

func heldCostForEntry(t *testing.T, sessionID string, entry skillEntry) int64 {
	t.Helper()
	vs, err := newValidatedSkill(entry)
	require.NoError(t, err)
	key := heldSkillKey{sessionID: sessionID, uri: entry.URI}
	return heldSkillRetainedBytes(key, entry.URI, vs.root, vs.manifest)
}

func setSkillMaxHeldBytes(sc *skillClient, limit int64) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.maxHeldBytes = limit
}

type skillClientState struct {
	heldCount  int
	heldBytes  int64
	cacheCount int
	cacheBytes int64
	listCached bool
	closed     bool
}

func skillClientSnapshot(sc *skillClient) skillClientState {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return skillClientState{
		heldCount:  len(sc.held),
		heldBytes:  sc.heldBytes,
		cacheCount: len(sc.cache),
		cacheBytes: sc.cacheBytes,
		listCached: sc.listCached != nil,
		closed:     sc.closed,
	}
}

func TestMCPSkillsHeldBudget(t *testing.T) {
	t.Parallel()

	bigMeta := strings.Repeat("m", 4096)
	alphaMD := []byte("---\nname: alpha\ndescription: Alpha skill\nextra: " + bigMeta + "\n---\n# Alpha\n")
	alphaRefA := []byte("alpha ref A\n")
	alphaRefB := []byte("alpha ref B\n")
	betaMD := []byte("---\nname: beta\ndescription: Beta skill\n---\n# Beta\n")
	betaRef := []byte("beta ref\n")
	dynMD := []byte("---\nname: dyn\ndescription: Dynamic skill\n---\n# Dyn\n")
	dynSmall := []byte("ok")
	dynOver := []byte("too big")

	alphaEntry := skillEntry{
		URI: "skill://alpha/SKILL.md",
		Frontmatter: map[string]any{
			"name":        "alpha",
			"description": "Alpha skill",
			"extra":       bigMeta,
		},
		Meta: map[string]any{"blob": bigMeta},
		Resources: skillResources{
			Present: true,
			Manifest: []skillResource{
				{URI: "skill://alpha/SKILL.md", Digest: sha256Digest(alphaMD), Size: int64(len(alphaMD))},
				{URI: "skill://alpha/refs/a.md", Digest: sha256Digest(alphaRefA), Size: int64(len(alphaRefA))},
			},
		},
	}
	betaEntry := skillEntry{
		URI:         "skill://beta/SKILL.md",
		Frontmatter: map[string]any{"name": "beta", "description": "Beta skill"},
		Resources: skillResources{
			Present: true,
			Manifest: []skillResource{
				{URI: "skill://beta/SKILL.md", Digest: sha256Digest(betaMD), Size: int64(len(betaMD))},
				{URI: "skill://beta/refs/b.md", Digest: sha256Digest(betaRef), Size: int64(len(betaRef))},
			},
		},
	}
	dynEntry := skillEntry{
		URI:         "skill://dyn/SKILL.md",
		Frontmatter: map[string]any{"name": "dyn", "description": "Dynamic skill"},
		Resources:   skillResources{Present: true, Dynamic: true},
	}

	newFixture := func(t *testing.T) (*Toolset, *mockSkillsServer, *skillClient) {
		t.Helper()
		mock := &mockSkillsServer{
			skills: map[string]skillEntry{
				alphaEntry.URI: alphaEntry,
				betaEntry.URI:  betaEntry,
				dynEntry.URI:   dynEntry,
			},
			files: map[string][]byte{
				alphaEntry.URI:                            alphaMD,
				"skill://alpha/refs/a.md":                 alphaRefA,
				"skill://alpha/refs/updated-checklist.md": alphaRefB,
				betaEntry.URI:                             betaMD,
				"skill://beta/refs/b.md":                  betaRef,
				dynEntry.URI:                              dynMD,
				"skill://dyn/small.txt":                   dynSmall,
				"skill://dyn/over.txt":                    dynOver,
			},
		}
		srv := httptest.NewServer(mock.handler())
		t.Cleanup(srv.Close)

		ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
		ts.SetExperimentalSkills(true)
		require.NoError(t, ts.Start(t.Context()))
		t.Cleanup(func() { require.NoError(t, ts.Stop(t.Context())) })

		return ts, mock, ts.mcpClient.(*remoteMCPClient).skills
	}

	t.Run("under-budget load drops frontmatter and meta from retained accounting", func(t *testing.T) {
		t.Parallel()
		ts, _, sc := newFixture(t)

		costA := heldCostForEntry(t, "", alphaEntry)
		assert.Less(t, costA, int64(len(bigMeta)), "retained metadata cost must not include frontmatter/_meta blobs")
		setSkillMaxHeldBytes(sc, costA)

		out, err := ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.NoError(t, err)
		assert.Contains(t, out, "# Alpha")

		snap := skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Equal(t, costA, snap.heldBytes)

		refOut, err := ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/a.md")
		require.NoError(t, err)
		assert.Contains(t, refOut, "alpha ref A")

		dirOut, err := ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/")
		require.NoError(t, err)
		assert.Contains(t, dirOut, "a.md")
	})

	t.Run("combined over-budget load is rejected without mutating prior state", func(t *testing.T) {
		t.Parallel()
		ts, mock, sc := newFixture(t)

		costA := heldCostForEntry(t, "", alphaEntry)
		costB := heldCostForEntry(t, "", betaEntry)
		setSkillMaxHeldBytes(sc, costA+costB-1)

		_, err := ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.NoError(t, err)

		readsBefore := mock.readCount.Load()
		_, err = ts.ReadMCPSkill(t.Context(), betaEntry.URI)
		require.ErrorContains(t, err, "exceeds acting-window budget")
		assert.Equal(t, readsBefore, mock.readCount.Load(), "over-budget load should fail before fetching SKILL.md")

		snap := skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Equal(t, costA, snap.heldBytes)

		refOut, err := ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/a.md")
		require.NoError(t, err)
		assert.Contains(t, refOut, "alpha ref A")

		_, err = ts.ReadMCPSkillFile(t.Context(), betaEntry.URI, "refs/b.md")
		require.ErrorContains(t, err, "not loaded")
	})

	t.Run("replacement credits old entry and preserves prior state on rejection", func(t *testing.T) {
		t.Parallel()
		ts, mock, sc := newFixture(t)

		alphaV2 := alphaEntry
		alphaV2.Resources = skillResources{
			Present: true,
			Manifest: []skillResource{
				{URI: "skill://alpha/SKILL.md", Digest: sha256Digest(alphaMD), Size: int64(len(alphaMD))},
				{URI: "skill://alpha/refs/updated-checklist.md", Digest: sha256Digest(alphaRefB), Size: int64(len(alphaRefB))},
			},
		}

		costA := heldCostForEntry(t, "", alphaEntry)
		costA2 := heldCostForEntry(t, "", alphaV2)
		require.NotEqual(t, costA, costA2, "replacement must have a distinct retained cost to verify accounting delta")
		costB := heldCostForEntry(t, "", betaEntry)
		limit := max(costA, costA2) + costB
		require.Less(t, limit, costA+costA2+costB)
		setSkillMaxHeldBytes(sc, limit)

		_, err := ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.NoError(t, err)
		_, err = ts.ReadMCPSkill(t.Context(), betaEntry.URI)
		require.NoError(t, err)

		// Successful replacement when old entry is credited.
		mock.mu.Lock()
		mock.skills[alphaEntry.URI] = alphaV2
		mock.mu.Unlock()

		_, err = ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.NoError(t, err)

		snap := skillClientSnapshot(sc)
		assert.Equal(t, 2, snap.heldCount)
		assert.Equal(t, costA2+costB, snap.heldBytes)

		refOut, err := ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/updated-checklist.md")
		require.NoError(t, err)
		assert.Contains(t, refOut, "alpha ref B")
		_, err = ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/a.md")
		require.ErrorContains(t, err, "not in the held manifest")

		// Over-budget replacement preserves alphaV2 and beta.
		alphaOversized := alphaV2
		alphaOversized.Resources = skillResources{
			Present: true,
			Manifest: []skillResource{
				{URI: "skill://alpha/SKILL.md", Digest: sha256Digest(alphaMD), Size: int64(len(alphaMD))},
				{URI: "skill://alpha/refs/a.md", Digest: sha256Digest(alphaRefA), Size: int64(len(alphaRefA))},
				{URI: "skill://alpha/refs/updated-checklist.md", Digest: sha256Digest(alphaRefB), Size: int64(len(alphaRefB))},
			},
		}
		mock.mu.Lock()
		mock.skills[alphaEntry.URI] = alphaOversized
		mock.mu.Unlock()

		_, err = ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.ErrorContains(t, err, "exceeds acting-window budget")

		snap = skillClientSnapshot(sc)
		assert.Equal(t, 2, snap.heldCount)
		assert.Equal(t, costA2+costB, snap.heldBytes)

		refOut, err = ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/updated-checklist.md")
		require.NoError(t, err)
		assert.Contains(t, refOut, "alpha ref B")

		// Failed-verification replacement also preserves alphaV2 and counters.
		alphaBadDigest := alphaV2
		alphaBadDigest.Resources = skillResources{
			Present: true,
			Manifest: []skillResource{
				{URI: "skill://alpha/SKILL.md", Digest: sha256Digest([]byte("wrong")), Size: int64(len(alphaMD))},
			},
		}
		mock.mu.Lock()
		mock.skills[alphaEntry.URI] = alphaBadDigest
		mock.mu.Unlock()

		_, err = ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.ErrorContains(t, err, "digest mismatch")

		snap = skillClientSnapshot(sc)
		assert.Equal(t, 2, snap.heldCount)
		assert.Equal(t, costA2+costB, snap.heldBytes)

		refOut, err = ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/updated-checklist.md")
		require.NoError(t, err)
		assert.Contains(t, refOut, "alpha ref B")
	})

	t.Run("separate conversation keys share the same budget", func(t *testing.T) {
		t.Parallel()
		ts, _, sc := newFixture(t)

		ctxA := httpclient.ContextWithSessionID(t.Context(), "session-a")
		ctxB := httpclient.ContextWithSessionID(t.Context(), "session-b")
		costA := heldCostForEntry(t, "session-a", alphaEntry)
		costB := heldCostForEntry(t, "session-b", alphaEntry)

		setSkillMaxHeldBytes(sc, costA+costB-1)
		_, err := ts.ReadMCPSkill(ctxA, alphaEntry.URI)
		require.NoError(t, err)

		_, err = ts.ReadMCPSkill(ctxB, alphaEntry.URI)
		require.ErrorContains(t, err, "exceeds acting-window budget")

		_, err = ts.ReadMCPSkillFile(ctxB, alphaEntry.URI, "refs/a.md")
		require.ErrorContains(t, err, "not loaded")
		_, err = ts.ReadMCPSkillFile(ctxA, alphaEntry.URI, "refs/a.md")
		require.NoError(t, err)

		setSkillMaxHeldBytes(sc, costA+costB)
		_, err = ts.ReadMCPSkill(ctxB, alphaEntry.URI)
		require.NoError(t, err)

		snap := skillClientSnapshot(sc)
		assert.Equal(t, 2, snap.heldCount)
		assert.Equal(t, costA+costB, snap.heldBytes)

		_, err = ts.ReadMCPSkillFile(ctxB, alphaEntry.URI, "refs/a.md")
		require.NoError(t, err)
	})

	t.Run("clearing a retired conversation frees budget for a new conversation without reconnecting", func(t *testing.T) {
		t.Parallel()
		ts, _, sc := newFixture(t)

		ctxA := httpclient.ContextWithSessionID(t.Context(), "session-a")
		ctxB := httpclient.ContextWithSessionID(t.Context(), "session-b")
		ctxC := httpclient.ContextWithSessionID(t.Context(), "session-c")
		costA := heldCostForEntry(t, "session-a", alphaEntry)
		costB := heldCostForEntry(t, "session-b", alphaEntry)
		costC := heldCostForEntry(t, "session-c", alphaEntry)

		// Budget fits only one conversation's entry.
		setSkillMaxHeldBytes(sc, max(costA, costB))
		_, err := ts.ReadMCPSkill(ctxA, alphaEntry.URI)
		require.NoError(t, err)

		// Second conversation cannot load while session-a occupies the budget.
		_, err = ts.ReadMCPSkill(ctxB, alphaEntry.URI)
		require.ErrorContains(t, err, "exceeds acting-window budget")

		// Reclaiming retired session-a frees its budget without reconnecting MCP.
		ts.ReleaseSession("session-a")
		assert.Same(t, sc, ts.mcpClient.(*remoteMCPClient).skills)
		snap := skillClientSnapshot(sc)
		assert.Zero(t, snap.heldCount)
		assert.Zero(t, snap.heldBytes)

		_, err = ts.ReadMCPSkillFile(ctxA, alphaEntry.URI, "refs/a.md")
		require.ErrorContains(t, err, "not loaded")

		// New conversation loads cleanly on the same connection.
		_, err = ts.ReadMCPSkill(ctxB, alphaEntry.URI)
		require.NoError(t, err)
		snap = skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Equal(t, costB, snap.heldBytes)

		refOut, err := ts.ReadMCPSkillFile(ctxB, alphaEntry.URI, "refs/a.md")
		require.NoError(t, err)
		assert.Contains(t, refOut, "alpha ref A")

		// Releasing one conversation leaves other active conversations intact.
		setSkillMaxHeldBytes(sc, costB+costC)
		_, err = ts.ReadMCPSkill(ctxC, alphaEntry.URI)
		require.NoError(t, err)
		ts.ReleaseSession("session-b")
		snap = skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Equal(t, costC, snap.heldBytes)
		_, err = ts.ReadMCPSkillFile(ctxC, alphaEntry.URI, "refs/a.md")
		require.NoError(t, err)
	})

	t.Run("in-flight load for a released conversation cannot commit after ReleaseSession", func(t *testing.T) {
		t.Parallel()
		testCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		mock := &mockSkillsServer{
			skills: map[string]skillEntry{alphaEntry.URI: alphaEntry},
			files: map[string][]byte{
				alphaEntry.URI:            alphaMD,
				"skill://alpha/refs/a.md": alphaRefA,
			},
			onMethod: func(method string) {
				if method != "resources/read" {
					return
				}
				once.Do(func() {
					close(entered)
					select {
					case <-release:
					case <-testCtx.Done():
					}
				})
			},
		}
		srv := httptest.NewServer(mock.handler())
		defer srv.Close()

		ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
		ts.SetExperimentalSkills(true)
		require.NoError(t, ts.Start(testCtx))
		defer func() { require.NoError(t, ts.Stop(t.Context())) }()

		sc := ts.mcpClient.(*remoteMCPClient).skills
		costA := heldCostForEntry(t, "session-a", alphaEntry)
		costB := heldCostForEntry(t, "session-b", alphaEntry)
		setSkillMaxHeldBytes(sc, max(costA, costB))

		ctxA := httpclient.ContextWithSessionID(testCtx, "session-a")
		ctxB := httpclient.ContextWithSessionID(testCtx, "session-b")

		done := make(chan error, 1)
		go func() {
			_, err := ts.ReadMCPSkill(ctxA, alphaEntry.URI)
			done <- err
		}()

		select {
		case <-entered:
		case err := <-done:
			t.Fatalf("ReadMCPSkill exited before resources/read: %v", err)
		case <-testCtx.Done():
			t.Fatal("timed out waiting for resources/read")
		}

		// Retire session-a while its load is in flight, then let the RPC finish.
		ts.ReleaseSession("session-a")
		close(release)

		select {
		case err := <-done:
			require.ErrorIs(t, err, errSkillSessionReleased)
		case <-testCtx.Done():
			t.Fatal("timed out waiting for in-flight ReadMCPSkill to finish")
		}

		snap := skillClientSnapshot(sc)
		assert.Zero(t, snap.heldCount)
		assert.Zero(t, snap.heldBytes)

		// New conversation can still use the full budget without reconnecting.
		_, err := ts.ReadMCPSkill(ctxB, alphaEntry.URI)
		require.NoError(t, err)
		snap = skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Equal(t, costB, snap.heldBytes)
	})

	t.Run("dynamic skill counts toward budget and keeps dynamic read accounting", func(t *testing.T) {
		t.Parallel()
		ts, _, sc := newFixture(t)

		costDyn := heldCostForEntry(t, "", dynEntry)
		setSkillMaxHeldBytes(sc, costDyn)

		_, err := ts.ReadMCPSkill(t.Context(), dynEntry.URI)
		require.NoError(t, err)

		snap := skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Equal(t, costDyn, snap.heldBytes)

		// Pin dynamicBytes near maxSkillTotalBytes to verify cumulative read limit.
		key := heldSkillKey{uri: dynEntry.URI}
		sc.mu.Lock()
		sc.held[key].dynamicBytes = maxSkillTotalBytes - int64(len(dynSmall))
		sc.mu.Unlock()

		_, err = ts.ReadMCPSkillFile(t.Context(), dynEntry.URI, "over.txt")
		require.ErrorContains(t, err, "exceeded maximum total retrieved size")

		out, err := ts.ReadMCPSkillFile(t.Context(), dynEntry.URI, "small.txt")
		require.NoError(t, err)
		assert.Contains(t, out, "ok")

		sc.mu.Lock()
		gotDynamicBytes := sc.held[key].dynamicBytes
		sc.mu.Unlock()
		assert.Equal(t, int64(maxSkillTotalBytes), gotDynamicBytes)
	})
}

func TestMCPSkillsLifecycleResetAndClosedState(t *testing.T) {
	t.Parallel()

	alphaMD := []byte("---\nname: alpha\ndescription: Alpha skill\n---\n# Alpha\n")
	alphaRef := []byte("alpha ref\n")
	alphaEntry := skillEntry{
		URI:         "skill://alpha/SKILL.md",
		Frontmatter: map[string]any{"name": "alpha", "description": "Alpha skill"},
		Resources: skillResources{
			Present: true,
			Manifest: []skillResource{
				{URI: "skill://alpha/SKILL.md", Digest: sha256Digest(alphaMD), Size: int64(len(alphaMD))},
				{URI: "skill://alpha/refs/a.md", Digest: sha256Digest(alphaRef), Size: int64(len(alphaRef))},
			},
		},
	}

	t.Run("remote stop and reconnect release held state and close old client", func(t *testing.T) {
		t.Parallel()
		mock := &mockSkillsServer{
			listOrder: []string{alphaEntry.URI},
			skills:    map[string]skillEntry{alphaEntry.URI: alphaEntry},
			files: map[string][]byte{
				alphaEntry.URI:            alphaMD,
				"skill://alpha/refs/a.md": alphaRef,
			},
		}
		srv := httptest.NewServer(mock.handler())
		defer srv.Close()

		ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
		ts.SetExperimentalSkills(true)
		require.NoError(t, ts.Start(t.Context()))

		oldSC := ts.mcpClient.(*remoteMCPClient).skills
		_, err := ts.ReadMCPSkill(t.Context(), alphaEntry.URI)
		require.NoError(t, err)

		snap := skillClientSnapshot(oldSC)
		assert.Equal(t, 1, snap.heldCount)
		assert.Positive(t, snap.heldBytes)
		assert.False(t, snap.closed)

		require.NoError(t, ts.Stop(t.Context()))
		snap = skillClientSnapshot(oldSC)
		assert.Zero(t, snap.heldCount)
		assert.Zero(t, snap.heldBytes)
		assert.Zero(t, snap.cacheCount)
		assert.Zero(t, snap.cacheBytes)
		assert.False(t, snap.listCached)
		assert.True(t, snap.closed)

		// Reconnecting installs a fresh skillClient while oldSC stays closed.
		require.NoError(t, ts.Start(t.Context()))
		defer func() { require.NoError(t, ts.Stop(t.Context())) }()

		newSC := ts.mcpClient.(*remoteMCPClient).skills
		assert.NotSame(t, oldSC, newSC)
		assert.False(t, skillClientSnapshot(newSC).closed)
		_, err = ts.ReadMCPSkillFile(t.Context(), alphaEntry.URI, "refs/a.md")
		require.ErrorContains(t, err, "not loaded")
	})

	t.Run("stdio stop releases held state and closes client", func(t *testing.T) {
		t.Parallel()
		ts := NewToolsetCommand("demo", "go", []string{"run", "../../../examples/mcp-skills"}, nil, "")
		ts.SetExperimentalSkills(true)
		require.NoError(t, ts.Start(t.Context()))

		sc := ts.mcpClient.(*stdioMCPClient).skills
		_, err := ts.ReadMCPSkill(t.Context(), "skill://code-review/SKILL.md")
		require.NoError(t, err)

		snap := skillClientSnapshot(sc)
		assert.Equal(t, 1, snap.heldCount)
		assert.Positive(t, snap.heldBytes)
		assert.False(t, snap.closed)

		require.NoError(t, ts.Stop(t.Context()))
		snap = skillClientSnapshot(sc)
		assert.Zero(t, snap.heldCount)
		assert.Zero(t, snap.heldBytes)
		assert.Zero(t, snap.cacheCount)
		assert.Zero(t, snap.cacheBytes)
		assert.False(t, snap.listCached)
		assert.True(t, snap.closed)
	})

	t.Run("replacing skillClient via setSessionWithTasksAndSkills resets prior client", func(t *testing.T) {
		t.Parallel()
		oldSC := &skillClient{
			held:      map[heldSkillKey]*heldSkill{{uri: alphaEntry.URI}: {uri: alphaEntry.URI, retainedBytes: 128}},
			heldBytes: 128,
		}
		newSC := &skillClient{}
		sc := &sessionClient{skills: oldSC}

		sc.setSessionWithTasksAndSkills(nil, nil, newSC)

		snap := skillClientSnapshot(oldSC)
		assert.Zero(t, snap.heldCount)
		assert.Zero(t, snap.heldBytes)
		assert.True(t, snap.closed)
		assert.Same(t, newSC, sc.skills)
	})

	t.Run("clean exit with no reconnect detaches and resets skill client", func(t *testing.T) {
		t.Parallel()

		clientTransport, serverTransport := gomcp.NewInMemoryTransports()
		srv := gomcp.NewServer(&gomcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
		serverSession, err := srv.Connect(t.Context(), serverTransport, nil)
		require.NoError(t, err)
		cli := gomcp.NewClient(&gomcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
		oldSC, err := newSkillClient(cli)
		require.NoError(t, err)
		clientSession, err := cli.Connect(t.Context(), clientTransport, nil)
		require.NoError(t, err)

		key := heldSkillKey{sessionID: "session-a", uri: alphaEntry.URI}
		require.NoError(t, oldSC.admitHeld(t.Context(), key, &heldSkill{uri: alphaEntry.URI, retainedBytes: 128}, nil, true))

		sc := &sessionClient{}
		sc.setSessionWithTasksAndSkills(clientSession, nil, oldSC)
		bound := sc.captureBoundSession()

		// Clean server exit with no explicit client Close and no reconnect.
		require.NoError(t, serverSession.Close())
		_ = sc.waitBoundSession(bound)

		assert.Nil(t, sc.getSession())
		sc.mu.RLock()
		attachedSkills := sc.skills
		sc.mu.RUnlock()
		assert.Nil(t, attachedSkills)

		snap := skillClientSnapshot(oldSC)
		assert.True(t, snap.closed)
		assert.Zero(t, snap.heldCount)
		assert.Zero(t, snap.heldBytes)

		// A late load whose RPC already returned cannot commit after clean exit.
		err = oldSC.admitHeld(t.Context(), key, &heldSkill{uri: alphaEntry.URI, retainedBytes: 128}, nil, true)
		require.ErrorIs(t, err, errSkillClientClosed)
	})

	t.Run("clean exit after replacement preserves replacement skill client", func(t *testing.T) {
		t.Parallel()

		connectPair := func() (*gomcp.ServerSession, *gomcp.ClientSession, *skillClient) {
			ct, st := gomcp.NewInMemoryTransports()
			srv := gomcp.NewServer(&gomcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
			ss, err := srv.Connect(t.Context(), st, nil)
			require.NoError(t, err)
			cli := gomcp.NewClient(&gomcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
			skillCli, err := newSkillClient(cli)
			require.NoError(t, err)
			cs, err := cli.Connect(t.Context(), ct, nil)
			require.NoError(t, err)
			return ss, cs, skillCli
		}

		ss1, cs1, skills1 := connectPair()
		ss2, cs2, skills2 := connectPair()
		t.Cleanup(func() {
			_ = cs2.Close()
			_ = ss2.Close()
		})

		sc := &sessionClient{}
		sc.setSessionWithTasksAndSkills(cs1, nil, skills1)
		bound1 := sc.captureBoundSession()

		sc.setSessionWithTasksAndSkills(cs2, nil, skills2)
		require.NoError(t, ss1.Close())
		_ = sc.waitBoundSession(bound1)

		assert.Same(t, cs2, sc.getSession())
		sc.mu.RLock()
		attachedSkills := sc.skills
		sc.mu.RUnlock()
		assert.Same(t, skills2, attachedSkills)
		assert.False(t, skillClientSnapshot(skills2).closed)
		assert.True(t, skillClientSnapshot(skills1).closed)
	})

	t.Run("late in-flight operations cannot repopulate closed state", func(t *testing.T) {
		t.Parallel()

		runInflightReset := func(t *testing.T, targetMethod string, invoke func(ctx context.Context, rpc skillRPC, sc *skillClient) error) {
			t.Helper()
			testCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once

			mock := &mockSkillsServer{
				listOrder: []string{alphaEntry.URI},
				skills:    map[string]skillEntry{alphaEntry.URI: alphaEntry},
				files: map[string][]byte{
					alphaEntry.URI:            alphaMD,
					"skill://alpha/refs/a.md": alphaRef,
				},
				onMethod: func(method string) {
					if method != targetMethod {
						return
					}
					once.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-testCtx.Done():
						}
					})
				},
			}
			srv := httptest.NewServer(mock.handler())
			defer srv.Close()

			ts := NewRemoteToolsetWithAllowPrivateIPs("docs", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{})
			ts.SetExperimentalSkills(true)
			require.NoError(t, ts.Start(testCtx))
			defer func() { require.NoError(t, ts.Stop(t.Context())) }()

			rpc, sc, err := ts.mcpClient.(*remoteMCPClient).currentSkills()
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() {
				done <- invoke(testCtx, rpc, sc)
			}()

			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("%s exited before reaching %s: %v", targetMethod, targetMethod, err)
			case <-testCtx.Done():
				t.Fatalf("timed out waiting for %s to start", targetMethod)
			}

			sc.reset()
			close(release)

			select {
			case err = <-done:
			case <-testCtx.Done():
				t.Fatalf("timed out waiting for %s to finish", targetMethod)
			}
			require.ErrorIs(t, err, errSkillClientClosed)

			snap := skillClientSnapshot(sc)
			assert.Zero(t, snap.heldCount)
			assert.Zero(t, snap.heldBytes)
			assert.Zero(t, snap.cacheCount)
			assert.Zero(t, snap.cacheBytes)
			assert.False(t, snap.listCached)
			assert.True(t, snap.closed)

			// Subsequent operations on the closed client also fail cleanly.
			_, err = sc.loadSkill(t.Context(), rpc, alphaEntry.URI, "docs")
			require.ErrorIs(t, err, errSkillClientClosed)
			_, err = sc.listSkills(t.Context(), rpc)
			require.ErrorIs(t, err, errSkillClientClosed)
			_, err = sc.readSkillFile(t.Context(), rpc, alphaEntry.URI, "refs/a.md", "docs")
			require.ErrorIs(t, err, errSkillClientClosed)
			_, err = sc.listSkillDir(t.Context(), rpc, alphaEntry.URI, "refs/", false)
			require.ErrorIs(t, err, errSkillClientClosed)
		}

		t.Run("loadSkill", func(t *testing.T) {
			t.Parallel()
			runInflightReset(t, "skills/get", func(ctx context.Context, rpc skillRPC, sc *skillClient) error {
				_, err := sc.loadSkill(ctx, rpc, alphaEntry.URI, "docs")
				return err
			})
		})

		t.Run("listSkills", func(t *testing.T) {
			t.Parallel()
			runInflightReset(t, "skills/list", func(ctx context.Context, rpc skillRPC, sc *skillClient) error {
				_, err := sc.listSkills(ctx, rpc)
				return err
			})
		})

		t.Run("readVerified", func(t *testing.T) {
			t.Parallel()
			runInflightReset(t, "resources/read", func(ctx context.Context, rpc skillRPC, sc *skillClient) error {
				_, _, _, err := sc.readVerified(ctx, rpc, alphaEntry.Resources.Manifest[0])
				return err
			})
		})
	})
}
