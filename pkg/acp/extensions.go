package acp

import (
	"context"
	"encoding/json"

	"github.com/coder/acp-go-sdk"
)

var _ acp.ExtensionMethodHandler = (*Agent)(nil)

// HandleExtensionMethod implements [acp.ExtensionMethodHandler].
func (a *Agent) HandleExtensionMethod(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case steeringMethod:
		return a.Steer(ctx, params)
	default:
		return nil, acp.NewMethodNotFound(method)
	}
}
