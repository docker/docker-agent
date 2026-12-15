package deferred

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/mcp"
)

// gatewayStub lists fixed tools for a real, unstarted catalog toolset so the
// restore path sees the identity NewGatewayToolset assigns.
type gatewayStub struct {
	*mcp.GatewayToolset

	list []tools.Tool
}

func (s *gatewayStub) Tools(context.Context) ([]tools.Tool, error) { return s.list, nil }

// remoteStub lists fixed tools for a real, unstarted remote toolset so the
// restore path sees the identity NewRemoteToolsetFromConfig assigns.
type remoteStub struct {
	*mcp.Toolset

	list []tools.Tool
}

func (s *remoteStub) Tools(context.Context) ([]tools.Tool, error) { return s.list, nil }

type envMap map[string]string

func (e envMap) Get(_ context.Context, name string) (string, bool) {
	v, ok := e[name]
	return v, ok
}

// activatedDescription returns the description of the one activated tool
// listed after search_tool and add_tool, or "" when none was restored.
func activatedDescription(t *testing.T, dt *ToolSet) string {
	t.Helper()
	listed, err := dt.Tools(t.Context())
	require.NoError(t, err)
	for _, tool := range listed {
		if tool.Name == "shared_tool" {
			return tool.Description
		}
	}
	return ""
}

// Two unnamed ref: toolsets run the same docker command; reordering them must
// not move a saved activation to the other catalog server.
func TestDeferredToolset_ReorderedGatewayRefsStayPinned(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	gatewaySource := func(ref string) tools.ToolSet {
		gt, err := mcp.NewGatewayToolset(ctx, "", ref, nil, nil, nil, "")
		require.NoError(t, err)
		return &gatewayStub{GatewayToolset: gt, list: []tools.Tool{{Name: "shared_tool", Description: "from " + ref}}}
	}

	dt1 := New()
	dt1.AddSource(gatewaySource("github-official"), true, nil)
	dt1.AddSource(gatewaySource("notion"), true, nil)
	_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
	require.NoError(t, err)
	snap, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)

	dt2 := New()
	dt2.AddSource(gatewaySource("notion"), true, nil)
	dt2.AddSource(gatewaySource("github-official"), true, nil)
	require.NoError(t, dt2.RestoreState(ctx, snap))

	assert.Equal(t, "from github-official", activatedDescription(t, dt2))
}

func TestDeferredToolset_RemoteSourceIdentityAcrossRotationAndPaths(t *testing.T) {
	t.Parallel()
	ctx := mcp.WithOAuthTokenStore(t.Context(), mcp.NewInMemoryTokenStore())

	remoteSource := func(url, desc string, env envMap) tools.ToolSet {
		ts := mcp.NewRemoteToolsetFromConfig(ctx, latest.Toolset{
			Type:   "mcp",
			Remote: latest.Remote{URL: url, TransportType: "sse"},
		}, env)
		return &remoteStub{Toolset: ts, list: []tools.Tool{{Name: "shared_tool", Description: desc}}}
	}

	t.Run("rotated query credential keeps the activation", func(t *testing.T) {
		t.Parallel()
		const url = "https://mcp.example.com/sse?key=${env.API_KEY}"

		dt1 := New()
		dt1.AddSource(remoteSource(url, "from example", envMap{"API_KEY": "key-before-rotation"}), true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)
		assert.NotContains(t, snap, "key-before-rotation")

		dt2 := New()
		dt2.AddSource(remoteSource(url, "from example", envMap{"API_KEY": "key-after-rotation"}), true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Equal(t, "from example", activatedDescription(t, dt2))
	})

	t.Run("templated URL moved to another host drops the activation", func(t *testing.T) {
		t.Parallel()
		const url = "${env.URL}"

		dt1 := New()
		dt1.AddSource(remoteSource(url, "from server-a", envMap{"URL": "https://server-a.example.com/mcp"}), true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)
		assert.NotContains(t, snap, "server-a")

		dt2 := New()
		dt2.AddSource(remoteSource(url, "from server-b", envMap{"URL": "https://server-b.example.com/mcp"}), true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Empty(t, activatedDescription(t, dt2), "an activation saved against server-a must not bind to server-b")
	})

	t.Run("templated URL switching a routing query parameter drops the activation", func(t *testing.T) {
		t.Parallel()
		const url = "${env.URL}"

		// Supabase-style: project_ref selects the database project.
		dt1 := New()
		dt1.AddSource(remoteSource(url, "project abc", envMap{"URL": "https://mcp.supabase.example/mcp?project_ref=abc"}), true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)

		dt2 := New()
		dt2.AddSource(remoteSource(url, "project xyz", envMap{"URL": "https://mcp.supabase.example/mcp?project_ref=xyz"}), true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Empty(t, activatedDescription(t, dt2), "an activation saved against project abc must not bind to project xyz")
	})

	t.Run("templated URL rotating only a credential next to a routing parameter keeps the activation", func(t *testing.T) {
		t.Parallel()
		const url = "${env.URL}"

		dt1 := New()
		dt1.AddSource(remoteSource(url, "project abc", envMap{"URL": "https://mcp.supabase.example/mcp?project_ref=abc&access_token=before"}), true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)
		assert.NotContains(t, snap, "before")

		dt2 := New()
		dt2.AddSource(remoteSource(url, "project abc", envMap{"URL": "https://mcp.supabase.example/mcp?access_token=after&project_ref=abc"}), true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Equal(t, "project abc", activatedDescription(t, dt2))
	})

	t.Run("templated URL with a rotated query credential keeps the activation", func(t *testing.T) {
		t.Parallel()
		const url = "${env.URL}"

		dt1 := New()
		dt1.AddSource(remoteSource(url, "from example", envMap{"URL": "https://mcp.example.com/mcp?key=key-before-rotation"}), true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)
		assert.NotContains(t, snap, "key-before-rotation")

		dt2 := New()
		dt2.AddSource(remoteSource(url, "from example", envMap{"URL": "https://mcp.example.com/mcp?key=key-after-rotation"}), true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Equal(t, "from example", activatedDescription(t, dt2))
	})

	t.Run("same host different paths stay pinned after reorder", func(t *testing.T) {
		t.Parallel()
		env := envMap{"API_KEY": "k"}
		const (
			urlA = "https://mcp.example.com/mcp-a?key=${env.API_KEY}"
			urlB = "https://mcp.example.com/mcp-b?key=${env.API_KEY}"
		)

		dt1 := New()
		dt1.AddSource(remoteSource(urlA, "from /mcp-a", env), true, nil)
		dt1.AddSource(remoteSource(urlB, "from /mcp-b", env), true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)

		dt2 := New()
		dt2.AddSource(remoteSource(urlB, "from /mcp-b", env), true, nil)
		dt2.AddSource(remoteSource(urlA, "from /mcp-a", env), true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Equal(t, "from /mcp-a", activatedDescription(t, dt2))
	})
}
