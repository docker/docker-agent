package acp

import (
	"context"
	"encoding/json"
	"uuid"

	"github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/docker/docker-agent/pkg/elicitationform"
	"github.com/docker/docker-agent/pkg/tools"
)

func (a *Agent) elicitationHandler(sid string) tools.ElicitationHandler {
	a.mu.Lock()
	conn, caps := a.elicitationConn, a.clientElicitation
	a.mu.Unlock()
	if conn == nil || (caps.Form == nil && caps.Url == nil) {
		return nil
	}
	return func(ctx context.Context, req *mcp.ElicitParams) (tools.ElicitationResult, error) {
		decline := tools.ElicitationResult{Action: tools.ElicitationActionDecline}
		if err := ctx.Err(); err != nil {
			return tools.ElicitationResult{}, err
		}
		if req == nil || req.Message == "" || len(req.Message)+len(req.URL) > maxElicitationBytes {
			return decline, nil
		}
		if _, collision := req.Meta[elicitationSessionKey]; collision {
			return decline, nil
		}
		if elicitationform.OAuthFlow(req.Meta) {
			return decline, nil
		}
		meta := traceMeta(ctx, map[string]any(req.Meta))
		if meta == nil {
			meta = make(map[string]any)
		}
		meta[elicitationSessionKey] = sid
		mode := req.Mode
		if mode == "" {
			mode = "form"
			if req.URL != "" || req.ElicitationID != "" {
				mode = "url"
			}
		}
		var params acp.UnstableCreateElicitationRequest
		var schema *elicitationform.Form
		switch mode {
		case "form":
			if caps.Form == nil || elicitationform.CredentialField(req.Message) || elicitationform.SensitiveLabels(meta) {
				return decline, nil
			}
			typed, validated, err := elicitationSchema(req.RequestedSchema)
			if err != nil {
				return decline, nil
			}
			schema = validated
			params.Form = &acp.UnstableCreateElicitationForm{Mode: "form", Message: req.Message, RequestedSchema: typed, Meta: meta}
		case "url":
			if caps.Url == nil {
				return decline, nil
			}
			if !elicitationform.ValidURL(req.URL) {
				return decline, nil
			}
			params.Url = &acp.UnstableCreateElicitationUrl{Mode: "url", Message: req.Message, Url: req.URL, ElicitationId: acp.UnstableElicitationId(uuid.NewV4().String()), Meta: meta}
		default:
			return decline, nil
		}
		// Generated SDK unions round-trip via float64 maps; reject lossy numeric inputs.
		original, err := json.Marshal(struct {
			Message string
			Schema  any
			Meta    map[string]any
		}{req.Message, req.RequestedSchema, meta})
		if err != nil || len(original) > maxElicitationBytes || !elicitationform.SafeNumbers(original) {
			return decline, nil
		}
		if err := ctx.Err(); err != nil {
			return tools.ElicitationResult{}, err
		}
		response, err := conn.UnstableCreateElicitation(ctx, params)
		if err != nil {
			if ctx.Err() != nil {
				return tools.ElicitationResult{}, ctx.Err()
			}
			return decline, nil
		}
		if ctx.Err() != nil {
			return tools.ElicitationResult{}, ctx.Err()
		}
		switch {
		case response.Accept != nil && response.Accept.Action == "accept":
			content := response.Accept.Content
			if mode == "url" {
				content = nil
			} else {
				if content == nil {
					content = map[string]any{}
				}
				if err := schema.Validate(content); err != nil {
					return decline, nil
				}
			}
			return tools.ElicitationResult{Action: tools.ElicitationActionAccept, Content: content}, nil
		case response.Decline != nil && response.Decline.Action == "decline":
			return decline, nil
		case response.Cancel != nil && response.Cancel.Action == "cancel":
			return tools.ElicitationResult{Action: tools.ElicitationActionCancel}, nil
		default:
			return decline, nil
		}
	}
}

func elicitationSchema(input any) (acp.UnstableElicitationSchema, *elicitationform.Form, error) {
	var typed acp.UnstableElicitationSchema
	form, err := elicitationform.Parse(input)
	if err != nil {
		return typed, nil, err
	}
	if err := json.Unmarshal(form.Raw, &typed); err != nil {
		return typed, nil, err
	}
	return typed, form, nil
}
