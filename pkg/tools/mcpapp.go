package tools

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var ErrMCPAppUnavailable = errors.New("MCP app unavailable")

// MCPAppSource pins a view to its originating connection and declared page.
type MCPAppSource interface {
	ReadResource(ctx context.Context) (*mcp.ReadResourceResult, error)
	Tool(name string) (Tool, error)
}

// MCPApp carries the original MCP wire payload to the runtime, never the model.
type MCPApp struct {
	Source    MCPAppSource
	URI       string
	Tool      *mcp.Tool
	Arguments map[string]any
	Result    *mcp.CallToolResult
}
