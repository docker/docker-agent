package acp

import (
	"context"
	"encoding/json"
	"maps"
	"math"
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
		if elicitationform.OAuthFlow(req.Meta) {
			return decline, nil
		}
		rawMeta := map[string]any(req.Meta)
		meta, err := acp.NewMeta(rawMeta)
		if err != nil {
			return decline, nil
		}
		meta = traceMeta(ctx, meta)
		scope := &acp.ElicitationSessionScope{SessionId: acp.SessionId(sid)}
		mode := req.Mode
		if mode == "" {
			mode = "form"
			if req.URL != "" || req.ElicitationID != "" {
				mode = "url"
			}
		}
		var params acp.CreateElicitationRequest
		var schema *elicitationform.Form
		switch mode {
		case "form":
			if caps.Form == nil || elicitationform.CredentialField(req.Message) || elicitationform.SensitiveLabels(rawMeta) {
				return decline, nil
			}
			typed, validated, err := elicitationSchema(req.RequestedSchema)
			if err != nil {
				return decline, nil
			}
			schema = validated
			params.Form = &acp.CreateElicitationForm{Mode: "form", Message: req.Message, RequestedSchema: typed, Session: scope, Meta: meta}
		case "url":
			if caps.Url == nil {
				return decline, nil
			}
			if !elicitationform.ValidURL(req.URL) {
				return decline, nil
			}
			params.Url = &acp.CreateElicitationUrl{Mode: "url", Message: req.Message, Url: req.URL, ElicitationId: acp.ElicitationId(uuid.NewV4().String()), Session: scope, Meta: meta}
		default:
			return decline, nil
		}
		// Reject lossy numeric inputs before decoding into float64 schema fields.
		original, err := json.Marshal(struct {
			Message string
			Schema  any
			Meta    acp.Meta
		}{req.Message, req.RequestedSchema, meta})
		if err != nil || len(original) > maxElicitationBytes || !elicitationform.SafeNumbers(original) {
			return decline, nil
		}
		if err := ctx.Err(); err != nil {
			return tools.ElicitationResult{}, err
		}
		response, err := conn.CreateElicitation(ctx, params)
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
			if mode == "url" {
				return tools.ElicitationResult{Action: tools.ElicitationActionAccept}, nil
			}
			content, err := elicitationContentMap(response.Accept.Content)
			if err != nil {
				return decline, nil
			}
			if err := schema.Validate(content); err != nil {
				return decline, nil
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

func elicitationContentMap(values map[string]acp.ElicitationContentValue) (map[string]any, error) {
	if len(values) == 0 {
		return map[string]any{}, nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	var content map[string]any
	if err := json.Unmarshal(encoded, &content); err != nil {
		return nil, err
	}
	return content, nil
}

func elicitationSchema(input any) (acp.ElicitationSchema, *elicitationform.Form, error) {
	var typed acp.ElicitationSchema
	form, err := elicitationform.Parse(input)
	if err != nil {
		return typed, nil, err
	}
	raw, err := acpElicitationSchemaJSON(form)
	if err != nil {
		return typed, nil, err
	}
	if err := json.Unmarshal(raw, &typed); err != nil {
		return typed, nil, err
	}
	return typed, form, nil
}

// acpElicitationSchemaJSON translates fractional minimum/maximum bounds on integer
// properties into equivalent inclusive int64 bounds for ACP's typed schema while
// leaving form untouched for answer validation.
func acpElicitationSchemaJSON(form *elicitationform.Form) ([]byte, error) {
	properties, ok := form.Schema["properties"].(map[string]any)
	if !ok {
		return form.Raw, nil
	}
	var translatedProps map[string]any
	for name, value := range properties {
		field, ok := value.(map[string]any)
		if !ok || field["type"] != "integer" {
			continue
		}
		minVal, hasMin := field["minimum"].(float64)
		maxVal, hasMax := field["maximum"].(float64)
		if !hasMin && !hasMax {
			continue
		}
		if translatedProps == nil {
			translatedProps = maps.Clone(properties)
		}
		clonedField := maps.Clone(field)
		if hasMin {
			clonedField["minimum"] = int64(math.Ceil(minVal))
		}
		if hasMax {
			clonedField["maximum"] = int64(math.Floor(maxVal))
		}
		translatedProps[name] = clonedField
	}
	if translatedProps == nil {
		return form.Raw, nil
	}
	clonedSchema := maps.Clone(form.Schema)
	clonedSchema["properties"] = translatedProps
	return json.Marshal(clonedSchema)
}
