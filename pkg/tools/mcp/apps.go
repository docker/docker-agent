package mcp

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/docker/docker-agent/pkg/tools"
)

func clientCapabilities(req *mcp.InitializeRequest) *mcp.ClientCapabilities {
	caps := &mcp.ClientCapabilities{}
	if req != nil && req.Params != nil && req.Params.Capabilities != nil {
		caps.Extensions = maps.Clone(req.Params.Capabilities.Extensions)
	}
	return caps
}

const (
	appsExtension = "io.modelcontextprotocol/ui"
	appMIMEType   = "text/html;profile=mcp-app"
)

type appPolicy struct {
	enabled  atomic.Bool
	allowed  []string
	readOnly bool
}

// SetAppFilters applies the loader's restrictions to tools hidden from the model.
func (ts *Toolset) SetAppFilters(names []string, readOnly bool) {
	ts.apps.allowed, ts.apps.readOnly = slices.Clone(names), readOnly
}

// EnableMCPApps must be called before the initial connection.
func (ts *Toolset) EnableMCPApps() {
	ts.apps.enabled.Store(true)
}

func (ts *Toolset) exposedName(name string) string {
	if ts.name == "" {
		return name
	}
	return ts.name + "_" + name
}

func visibleTo(t *mcp.Tool, audience string) bool {
	ui, ok := t.Meta["ui"].(map[string]any)
	if !ok {
		return t.Meta["ui"] == nil
	}
	v, present := ui["visibility"]
	if !present {
		return true
	}
	list, _ := v.([]any)
	return slices.Contains(list, any(audience))
}

func appURI(t *mcp.Tool) string {
	ui, _ := t.Meta["ui"].(map[string]any)
	raw, ok := ui["resourceUri"].(string)
	if !ok {
		raw, _ = t.Meta["ui/resourceUri"].(string)
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "ui://") || (u.Host == "" && u.Path == "") || u.User != nil {
		return ""
	}
	return raw
}

type appClient interface {
	getSession() *mcp.ClientSession
	callOnSession(ctx context.Context, expected *mcp.ClientSession, request *mcp.CallToolParams) (*mcp.CallToolResult, error)
}

type appSource struct {
	ts      *Toolset
	client  appClient
	session *mcp.ClientSession
	tool    *mcp.Tool
	uri     string
}

func (ts *Toolset) appSource(name string) *appSource {
	if !ts.apps.enabled.Load() {
		return nil
	}
	client, ok := ts.mcpClient.(appClient)
	if !ok {
		return nil
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.appTools[name]
	if t == nil || !visibleTo(t, "model") {
		return nil
	}
	uri := appURI(t)
	if uri == "" {
		return nil
	}
	return &appSource{ts: ts, client: client, session: client.getSession(), tool: t, uri: uri}
}

func (a *appSource) live() bool {
	if a.session == nil || !a.ts.IsStarted() || a.session != a.client.getSession() {
		return false
	}
	a.ts.mu.Lock()
	defer a.ts.mu.Unlock()
	t := a.ts.appTools[a.tool.Name]
	return t != nil && visibleTo(t, "model") && appURI(t) == a.uri
}

func (a *appSource) ReadResource(ctx context.Context) (*mcp.ReadResourceResult, error) {
	if !a.live() {
		return nil, tools.ErrMCPAppUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := a.session.ReadResource(ctx, &mcp.ReadResourceParams{URI: a.uri})
	if err != nil {
		return nil, err
	}
	for _, content := range res.Contents {
		if content == nil || content.URI != a.uri || content.MIMEType != appMIMEType {
			continue
		}
		html := content.Text
		if html == "" {
			html = string(content.Blob)
		}
		if len(html) > 8<<20 || !utf8.ValidString(html) || strings.TrimSpace(html) == "" {
			continue
		}
		page := &mcp.ResourceContents{URI: a.uri, MIMEType: appMIMEType, Text: html, Meta: a.resourceMeta(ctx, content.Meta)}
		if !a.live() {
			return nil, tools.ErrMCPAppUnavailable
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{page}}, nil
	}
	return nil, errors.New("invalid MCP app resource")
}

// The read response takes precedence over the optional resource listing.
func (a *appSource) resourceMeta(ctx context.Context, meta mcp.Meta) mcp.Meta {
	if _, ok := meta["ui"]; ok {
		return meta
	}
	for resource, err := range a.session.Resources(ctx, nil) {
		if err != nil {
			break
		}
		if resource == nil || resource.URI != a.uri {
			continue
		}
		if ui, ok := resource.Meta["ui"]; ok {
			merged := mcp.Meta{"ui": ui}
			maps.Copy(merged, meta)
			return merged
		}
		break
	}
	return meta
}

func (a *appSource) Tool(name string) (tools.Tool, error) {
	if !a.live() {
		return tools.Tool{}, tools.ErrMCPAppUnavailable
	}
	ts := a.ts
	ts.mu.Lock()
	t := ts.appTools[name]
	ts.mu.Unlock()
	if t == nil || !visibleTo(t, "app") {
		return tools.Tool{}, tools.ErrConfirmationDenied
	}
	tool := ts.definition(t)
	if (len(ts.apps.allowed) > 0 && !slices.Contains(ts.apps.allowed, tool.Name)) || (ts.apps.readOnly && !tool.Annotations.ReadOnlyHint) {
		return tools.Tool{}, tools.ErrConfirmationDenied
	}
	tool.Handler = func(ctx context.Context, tc tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
		// Approval may have waited across a server restart or a list change.
		ts.mu.Lock()
		current := ts.appTools[name]
		ts.mu.Unlock()
		if current != t || !a.live() {
			return nil, tools.ErrMCPAppUnavailable
		}
		var args map[string]any
		if err := tools.UnmarshalToolArguments(ctx, tc, &args); err != nil {
			return nil, err
		}
		if ts.callTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, ts.callTimeout)
			defer cancel()
		}
		resp, err := a.client.callOnSession(ctx, a.session, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return nil, err
		}
		result := processMCPContent(resp)
		result.MCPApp = &tools.MCPApp{Result: resp}
		return result, nil
	}
	return tool, nil
}
