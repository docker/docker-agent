package deferred

import (
	"context"
	"errors"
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
	err  error
}

func (s *gatewayStub) Tools(context.Context) ([]tools.Tool, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.list, nil
}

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

// Removing one of two same-ref gateway declarations (e.g. docker:kubernetes
// with distinct config_path clusters) must keep activations from the removed
// cluster pending instead of binding onto the remaining cluster.
func TestDeferredToolset_GatewayTargetConfigRemovingOriginalKeepsPending(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	k8sSource := func(configPath, desc string, err error) tools.ToolSet {
		gt, gtErr := mcp.NewGatewayToolset(ctx, "", "kubernetes", nil, map[string]any{"config_path": configPath}, nil, "")
		require.NoError(t, gtErr)
		return &gatewayStub{
			GatewayToolset: gt,
			list:           []tools.Tool{{Name: "shared_tool", Description: desc}},
			err:            err,
		}
	}

	dt1 := New()
	dt1.AddSource(k8sSource("/etc/kube/cluster-a.yaml", "cluster-a", errors.New("cluster-a offline")), true, nil)
	dt1.AddSource(k8sSource("/etc/kube/cluster-b.yaml", "cluster-b", nil), true, nil)
	_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
	require.NoError(t, err)
	snap, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)
	assert.NotContains(t, snap, "cluster-b.yaml")

	// Restart with cluster-b removed and cluster-a now healthy and offering shared_tool.
	dt2 := New()
	dt2.AddSource(k8sSource("/etc/kube/cluster-a.yaml", "cluster-a", nil), true, nil)
	require.NoError(t, dt2.RestoreState(ctx, snap))

	assert.Empty(t, activatedDescription(t, dt2), "removing cluster-b must keep kubectl activation pending rather than binding to cluster-a")
	kept, err := dt2.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, kept, "shared_tool")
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

	t.Run("removing first duplicate-base declaration keeps survivor pending instead of rebinding shifted index", func(t *testing.T) {
		t.Parallel()
		// Two distinct declarations sharing the same base identity: alpha#0 and beta#1.
		const dupURL = "https://dup.example.com/mcp"
		alpha := remoteSource(dupURL, "from alpha", nil)
		beta := remoteSource(dupURL, "from beta", nil)

		dt1 := New()
		dt1.AddSource(alpha, true, nil)
		dt1.AddSource(beta, true, nil)
		_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
		require.NoError(t, err)
		snap, err := dt1.SnapshotState(ctx)
		require.NoError(t, err)

		// Reload with alpha removed: beta now occupies slot #0, but because SourceGroup shrank
		// from 2 to 1 we cannot assume beta was the original declaration (nor probe beta).
		betaReloaded := &countingRemoteSource{ToolSet: beta}
		dt2 := New()
		dt2.AddSource(betaReloaded, true, nil)
		require.NoError(t, dt2.RestoreState(ctx, snap))

		assert.Empty(t, activatedDescription(t, dt2), "removing alpha must keep shared_tool pending rather than binding renumbered beta#0")
		assert.Equal(t, 0, betaReloaded.calls, "shrunk duplicate-base survivor must not be probed on Tools()")
		assert.Contains(t, snap, `"source_group":2`)
	})
}

type countingRemoteSource struct {
	tools.ToolSet

	calls int
}

func (c *countingRemoteSource) Unwrap() tools.ToolSet { return c.ToolSet }

func (c *countingRemoteSource) Tools(ctx context.Context) ([]tools.Tool, error) {
	c.calls++
	return c.ToolSet.Tools(ctx)
}
