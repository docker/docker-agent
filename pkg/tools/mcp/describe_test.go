package mcp

import (
	"context"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"

	"github.com/docker/docker-agent/pkg/config/latest"
)

func TestToolsetDescribe_Stdio(t *testing.T) {
	t.Parallel()

	ts := NewToolsetCommand("", "python", []string{"-m", "mcp_server"}, nil, "")
	assert.Check(t, is.Equal(ts.Describe(), "mcp(stdio cmd=python args_len=2)"))
}

func TestToolsetDescribe_StdioNoArgs(t *testing.T) {
	t.Parallel()

	ts := NewToolsetCommand("", "my-server", nil, nil, "")
	assert.Check(t, is.Equal(ts.Describe(), "mcp(stdio cmd=my-server)"))
}

// Remote-toolset descriptions are exercised against buildRemoteDescription
// directly rather than via NewRemoteToolset: the constructor wires up a real
// OAuth-aware HTTP client backed by KeyringTokenStore, which is enough to
// pop the macOS keychain permission dialog on developer machines that have
// a real docker-agent-oauth keychain item from a prior login.
func TestToolsetDescribe_RemoteHostAndPort(t *testing.T) {
	t.Parallel()

	desc := buildRemoteDescription("http://example.com:8443/mcp/v1?key=secret", "sse")
	assert.Check(t, is.Equal(desc, "mcp(remote host=example.com:8443 transport=sse)"))
}

func TestToolsetDescribe_RemoteDefaultPort(t *testing.T) {
	t.Parallel()

	desc := buildRemoteDescription("https://api.example.com/mcp", "streamable")
	assert.Check(t, is.Equal(desc, "mcp(remote host=api.example.com transport=streamable)"))
}

func TestToolsetDescribe_RemoteInvalidURL(t *testing.T) {
	t.Parallel()

	desc := buildRemoteDescription("://bad-url", "sse")
	assert.Check(t, is.Equal(desc, "mcp(remote transport=sse)"))
}

func TestToolsetDescribe_GatewayRef(t *testing.T) {
	t.Parallel()

	// Build a GatewayToolset manually to avoid needing Docker or a live registry.
	inner := NewToolsetCommand("", "docker", []string{"mcp", "gateway", "run"}, nil, "")
	inner.description = "mcp(ref=github-official)"
	gt := &GatewayToolset{Toolset: inner}
	assert.Check(t, is.Equal(gt.Describe(), "mcp(ref=github-official)"))
}

// TestToolsetName_PrefersConfiguredName guards against shadowing the
// user-set YAML name: the prefix is also applied to every exposed tool
// ("github_get_issue"), so it has to win in the /tools dialog too.
func TestToolsetName_PrefersConfiguredName(t *testing.T) {
	t.Parallel()

	ts := NewToolsetCommand("github", "docker", []string{"mcp", "gateway"}, nil, "")
	assert.Check(t, is.Equal(ts.Name(), "github"))
}

// TestToolsetName_FallsBackToDescription guards against the regression
// of unnamed MCPs all rendering as the YAML type "mcp" in the /tools
// dialog: when no YAML name is set, Name() returns the description so
// every toolset still has a self-identifying label.
//
// Only the stdio path is exercised here. The fallback ("if name set,
// return it; otherwise return description") is the same single branch
// for every transport, and constructing a remote toolset would build a
// real OAuth-aware HTTP client backed by KeyringTokenStore — enough to
// pop the macOS keychain permission dialog on developer machines that
// have a real docker-agent-oauth keychain item from a prior login.
func TestToolsetName_FallsBackToDescription(t *testing.T) {
	t.Parallel()

	stdio := NewToolsetCommand("", "python", nil, nil, "")
	assert.Check(t, is.Equal(stdio.Name(), "mcp(stdio cmd=python)"))
}

type testEnvProvider map[string]string

func (p testEnvProvider) Get(_ context.Context, name string) (string, bool) {
	v, ok := p[name]
	return v, ok
}

func TestToolsetSourceIdentity_RemotePathsAndSecrets(t *testing.T) {
	t.Parallel()

	idA := buildRemoteIdentity("", "https://user:secret@example.com/mcp-a?api_key=xyz#frag", "sse")
	idB := buildRemoteIdentity("", "https://example.com/mcp-b", "sse")
	assert.Check(t, idA != idB)
	assert.Check(t, strings.HasPrefix(idA, "mcp(remote digest="))
	assert.Check(t, !strings.Contains(idA, "secret"))
	assert.Check(t, !strings.Contains(idA, "xyz"))
	assert.Check(t, !strings.Contains(idA, "mcp-a"))
	assert.Check(t, !strings.Contains(idB, "mcp-b"))

	unixID := buildRemoteIdentity("custom", "unix:///tmp/secret-path/mcp.sock", "streamable")
	assert.Check(t, strings.HasPrefix(unixID, "mcp(remote name=custom digest="))
	assert.Check(t, !strings.Contains(unixID, "secret-path"))

	ctx := WithOAuthTokenStore(t.Context(), NewInMemoryTokenStore())
	env := testEnvProvider{
		"PATH_TOKEN_A": "super-secret-path-token-alpha",
		"PATH_TOKEN_B": "super-secret-path-token-beta",
	}
	tsA := NewRemoteToolsetFromConfig(ctx, latest.Toolset{
		Type:   "mcp",
		Remote: latest.Remote{URL: "https://mcp.example.com/${env.PATH_TOKEN_A}/sse", TransportType: "sse"},
	}, env)
	tsB := NewRemoteToolsetFromConfig(ctx, latest.Toolset{
		Type:   "mcp",
		Remote: latest.Remote{URL: "https://mcp.example.com/${env.PATH_TOKEN_B}/sse", TransportType: "sse"},
	}, env)

	assert.Check(t, tsA.SourceIdentity() != "")
	assert.Check(t, tsA.SourceIdentity() != tsB.SourceIdentity())
	assert.Check(t, !strings.Contains(tsA.SourceIdentity(), "super-secret-path-token-alpha"))
	assert.Check(t, !strings.Contains(tsB.SourceIdentity(), "super-secret-path-token-beta"))
}

func TestToolsetSourceIdentity_StdioArgsAndSecrets(t *testing.T) {
	t.Parallel()

	tsA := NewToolsetCommand("", "npx", []string{"-y", "@org/mcp-a", "--token=secret-stdio-1"}, nil, "/ws-a")
	tsB := NewToolsetCommand("", "npx", []string{"-y", "@org/mcp-b", "--token=secret-stdio-2"}, nil, "/ws-a")
	tsOtherCwd := NewToolsetCommand("", "npx", []string{"-y", "@org/mcp-a", "--token=secret-stdio-1"}, nil, "/ws-b")

	// Descriptions stay coarse ("mcp(stdio cmd=npx args_len=3)"), whereas
	// SourceIdentity must distinguish args and cwd without leaking secrets.
	assert.Check(t, is.Equal(tsA.Describe(), tsB.Describe()))
	assert.Check(t, tsA.SourceIdentity() != tsB.SourceIdentity())
	assert.Check(t, tsA.SourceIdentity() != tsOtherCwd.SourceIdentity())
	assert.Check(t, !strings.Contains(tsA.SourceIdentity(), "secret-stdio-1"))
	assert.Check(t, !strings.Contains(tsB.SourceIdentity(), "secret-stdio-2"))
	assert.Check(t, !strings.Contains(tsA.SourceIdentity(), "@org/mcp-a"))
}

func TestToolsetSourceIdentity_GatewayRefs(t *testing.T) {
	t.Parallel()

	newGateway := func(name, ref string) *GatewayToolset {
		gt, err := NewGatewayToolset(t.Context(), name, ref, nil, nil, nil, "")
		assert.NilError(t, err)
		return gt
	}

	github := newGateway("", "github-official")
	notion := newGateway("", "notion")
	assert.Check(t, is.Equal(github.SourceIdentity(), "mcp(ref=github-official)"))
	assert.Check(t, github.SourceIdentity() != notion.SourceIdentity())
	assert.Check(t, is.Equal(github.SourceIdentity(), newGateway("", "github-official").SourceIdentity()))
	assert.Check(t, is.Equal(newGateway("gh", "github-official").SourceIdentity(), "mcp(ref=github-official name=gh)"))

	clusterA, err := NewGatewayToolset(t.Context(), "", "kubernetes", nil, map[string]any{
		"config_path": "/secret/kubeconfig-cluster-a",
		"namespace":   "prod-a",
	}, nil, "")
	assert.NilError(t, err)
	clusterB, err := NewGatewayToolset(t.Context(), "", "kubernetes", nil, map[string]any{
		"config_path": "/secret/kubeconfig-cluster-b",
		"namespace":   "prod-b",
	}, nil, "")
	assert.NilError(t, err)
	assert.Check(t, clusterA.SourceIdentity() != clusterB.SourceIdentity())
	assert.Check(t, !strings.Contains(clusterA.SourceIdentity(), "kubeconfig-cluster-a"))
	assert.Check(t, !strings.Contains(clusterB.SourceIdentity(), "kubeconfig-cluster-b"))

	rebuiltA, err := NewGatewayToolset(t.Context(), "", "kubernetes", nil, map[string]any{
		"namespace":   "prod-a",
		"config_path": "/secret/kubeconfig-cluster-a",
	}, nil, "")
	assert.NilError(t, err)
	assert.Check(t, is.Equal(clusterA.SourceIdentity(), rebuiltA.SourceIdentity()))

	dirA, err := NewGatewayToolset(t.Context(), "", "kubernetes", nil, nil, nil, "/work/cluster-a")
	assert.NilError(t, err)
	dirB, err := NewGatewayToolset(t.Context(), "", "kubernetes", nil, nil, nil, "/work/cluster-b")
	assert.NilError(t, err)
	assert.Check(t, dirA.SourceIdentity() != dirB.SourceIdentity())
	assert.Check(t, !strings.Contains(dirA.SourceIdentity(), "cluster-a"))
}

func TestToolsetSourceIdentity_RemoteStableAcrossCredentialRotation(t *testing.T) {
	t.Parallel()

	ctx := WithOAuthTokenStore(t.Context(), NewInMemoryTokenStore())
	remote := func(url string, env testEnvProvider) *Toolset {
		return NewRemoteToolsetFromConfig(ctx, latest.Toolset{
			Type:   "mcp",
			Remote: latest.Remote{URL: url, TransportType: "sse"},
		}, env)
	}

	const url = "https://mcp.example.com/sse?key=${env.API_KEY}"
	before := remote(url, testEnvProvider{"API_KEY": "rotating-key-one"})
	after := remote(url, testEnvProvider{"API_KEY": "rotating-key-two"})
	assert.Check(t, is.Equal(before.SourceIdentity(), after.SourceIdentity()))
	assert.Check(t, !strings.Contains(before.SourceIdentity(), "rotating-key-one"))
	assert.Check(t, !strings.Contains(before.SourceIdentity(), "API_KEY"))

	otherPath := remote("https://mcp.example.com/other?key=${env.API_KEY}", testEnvProvider{"API_KEY": "rotating-key-one"})
	assert.Check(t, before.SourceIdentity() != otherPath.SourceIdentity())

	directBefore := NewRemoteToolset("", "https://user:pass1@MCP.Example.com/sse?project_ref=p1&token=old#a", "sse", nil, nil)
	directAfter := NewRemoteToolset("", "https://user:pass2@mcp.example.com/sse?token=new&project_ref=p1#b", "sse", nil, nil)
	assert.Check(t, is.Equal(directBefore.SourceIdentity(), directAfter.SourceIdentity()))
	assert.Check(t, !strings.Contains(directBefore.SourceIdentity(), "old"))
	assert.Check(t, !strings.Contains(directBefore.SourceIdentity(), "pass1"))
}

func TestRemoteEndpoint_KeepsServerDropsCredentials(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"https://user:secret@Example.COM:8443/mcp?key=xyz#frag":      "https://example.com:8443/mcp",
		"https://example.com/mcp?key=other":                          "https://example.com/mcp",
		"https://mcp.supabase.example/mcp?project_ref=abc&api_key=x": "https://mcp.supabase.example/mcp?project_ref=abc",
		"https://h.example/mcp?read_only=true&project_ref=abc":       "https://h.example/mcp?project_ref=abc&read_only=true",
		"https://h.example/mcp?API_KEY=x&Token=y&project_key=p":      "https://h.example/mcp?project_key=p",
		"https://h.example/mcp?accessToken=x&X-Amz-Signature=y":      "https://h.example/mcp",
		"https://h.example/mcp?project_ref=%zz&key=x":                "https://h.example/mcp?project_ref=%zz&key=x",
		"localhost:8080/mcp":   "localhost://8080/mcp",
		"unix:///tmp/mcp.sock": "unix:///tmp/mcp.sock",
	} {
		assert.Check(t, is.Equal(remoteEndpoint(raw), want), raw)
	}
}
