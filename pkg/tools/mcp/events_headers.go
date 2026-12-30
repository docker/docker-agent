package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpParamHeaderPrefix            = "Mcp-Param-"
	xMCPHeaderKeyword               = "x-mcp-header"
	maxEventParamHeaderBytes        = 64 * 1024
	eventParamHeaderBindingOverhead = 64 // struct + slice/string headers
	eventParamHeaderSegmentOverhead = 16 // string header slot per path segment
	maxSafeJSONInteger              = int64(1<<53 - 1)
	minSafeJSONInteger              = -maxSafeJSONInteger
)

type eventParamHeaderBinding struct {
	path      []string
	header    string
	valueType string // "string", "integer", or "boolean"
}

type eventParamHeader struct {
	name  string
	value string
}

func (b eventParamHeaderBinding) byteSize() int {
	n := eventParamHeaderBindingOverhead + len(b.header) + len(b.valueType)
	for _, seg := range b.path {
		n += eventParamHeaderSegmentOverhead + len(seg)
	}
	return n
}

func eventParamHeaderBindingsBytes(bindings []eventParamHeaderBinding) int {
	total := 0
	for _, b := range bindings {
		total += b.byteSize()
	}
	return total
}

func sameEventParamBindings(a, b []eventParamHeaderBinding) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i].header, b[i].header) || a[i].valueType != b[i].valueType || !slices.Equal(a[i].path, b[i].path) {
			return false
		}
	}
	return true
}

func isHTTPTokenChar(b byte) bool {
	if (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func truncateDiagnostic(s string) string {
	const maxLen = 64
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func validateEventHeaderName(name string) error {
	if name == "" {
		return errors.New("x-mcp-header must be a non-empty string")
	}
	for i := range len(name) {
		if !isHTTPTokenChar(name[i]) {
			return fmt.Errorf("x-mcp-header %q contains invalid character %q", truncateDiagnostic(name), name[i])
		}
	}
	return nil
}

var (
	eventHeaderSubschemaKeywords = []string{
		"additionalItems",
		"additionalProperties",
		"allOf",
		"anyOf",
		"contains",
		"contentSchema",
		"else",
		"if",
		"items",
		"not",
		"oneOf",
		"prefixItems",
		"propertyNames",
		"then",
		"unevaluatedItems",
		"unevaluatedProperties",
	}
	eventHeaderSubschemaMapKeywords = []string{
		"$defs",
		"definitions",
		"dependencies",
		"dependentSchemas",
		"patternProperties",
	}
)

func normalizeEventInputSchema(inputSchema any) (map[string]any, error) {
	switch s := inputSchema.(type) {
	case nil, bool:
		return nil, nil
	case map[string]any:
		return s, nil
	case json.RawMessage:
		if len(bytes.TrimSpace(s)) == 0 {
			return nil, nil
		}
		var v any
		if err := json.Unmarshal(s, &v); err != nil {
			return nil, fmt.Errorf("invalid inputSchema JSON: %w", err)
		}
		switch m := v.(type) {
		case nil, bool:
			return nil, nil
		case map[string]any:
			return m, nil
		default:
			return nil, nil
		}
	default:
		raw, err := json.Marshal(inputSchema)
		if err != nil {
			return nil, fmt.Errorf("marshal inputSchema: %w", err)
		}
		return normalizeEventInputSchema(json.RawMessage(raw))
	}
}

type schemaPathNode struct {
	parent    *schemaPathNode
	segment   string
	depth     int
	pathBytes int // cumulative eventParamHeaderSegmentOverhead + len(segment)
}

func (n *schemaPathNode) toSlice() []string {
	if n == nil {
		return nil
	}
	path := make([]string, n.depth)
	for cur := n; cur != nil; cur = cur.parent {
		path[cur.depth-1] = cur.segment
	}
	return path
}

func (n *schemaPathNode) diagnosticString() string {
	const maxLen = 256
	if n == nil {
		return ""
	}
	var segs []string
	total := 0
	truncated := false
	for cur := n; cur != nil; cur = cur.parent {
		add := len(cur.segment)
		if len(segs) > 0 {
			add++
		}
		if total+add > maxLen {
			truncated = true
			break
		}
		segs = append(segs, cur.segment)
		total += add
	}
	slices.Reverse(segs)
	if truncated {
		if len(segs) == 0 {
			return fmt.Sprintf("...(%d levels)", n.depth)
		}
		return fmt.Sprintf("...(%d levels).%s", n.depth, strings.Join(segs, "."))
	}
	return strings.Join(segs, ".")
}

func parseEventParamHeaderBindings(inputSchema any) ([]eventParamHeaderBinding, error) {
	return parseEventParamHeaderBindingsMode(inputSchema, true)
}

func parseEventParamHeaderBindingsMode(inputSchema any, collect bool) ([]eventParamHeaderBinding, error) {
	root, err := normalizeEventInputSchema(inputSchema)
	if err != nil || root == nil {
		return nil, err
	}
	if _, ok := root[xMCPHeaderKeyword]; ok {
		return nil, errors.New("x-mcp-header cannot be applied to the schema root")
	}

	var bindings []eventParamHeaderBinding
	seenHeaders := make(map[string]struct{})
	descriptorBytes := 0

	type schemaFrame struct {
		schema     map[string]any
		path       *schemaPathNode
		reachable  bool
		isProperty bool
	}
	stack := []schemaFrame{{schema: root, reachable: true, isProperty: false}}

	for len(stack) > 0 {
		frame := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		schema := frame.schema

		if rawHeader, ok := schema[xMCPHeaderKeyword]; ok {
			if !frame.reachable || !frame.isProperty {
				return nil, errors.New("x-mcp-header is not on a property reached from the schema root through \"properties\" alone")
			}
			headerName, ok := rawHeader.(string)
			if !ok {
				return nil, fmt.Errorf("property %q: x-mcp-header must be a non-empty string", frame.path.diagnosticString())
			}
			if err := validateEventHeaderName(headerName); err != nil {
				return nil, fmt.Errorf("property %q: %w", frame.path.diagnosticString(), err)
			}
			valueType, ok := schema["type"].(string)
			if !ok || (valueType != "string" && valueType != "integer" && valueType != "boolean") {
				return nil, fmt.Errorf("property %q: x-mcp-header requires type string, integer, or boolean", frame.path.diagnosticString())
			}
			lower := strings.ToLower(headerName)
			if _, exists := seenHeaders[lower]; exists {
				return nil, fmt.Errorf("property %q: duplicate x-mcp-header %q (case-insensitive)", frame.path.diagnosticString(), truncateDiagnostic(headerName))
			}
			seenHeaders[lower] = struct{}{}

			bindingBytes := eventParamHeaderBindingOverhead + len(headerName) + len(valueType)
			if frame.path != nil {
				bindingBytes += frame.path.pathBytes
			}
			if descriptorBytes+bindingBytes > maxEventParamHeaderBytes {
				return nil, fmt.Errorf("x-mcp-header annotations exceed %d-byte per-descriptor limit", maxEventParamHeaderBytes)
			}
			descriptorBytes += bindingBytes

			if collect {
				bindings = append(bindings, eventParamHeaderBinding{
					path:      frame.path.toSlice(),
					header:    headerName,
					valueType: valueType,
				})
			}
		}

		if props, ok := schema["properties"].(map[string]any); ok {
			for k, v := range props {
				child, ok := v.(map[string]any)
				if !ok {
					continue
				}
				var childPath *schemaPathNode
				if frame.reachable {
					depth := 1
					pathBytes := eventParamHeaderSegmentOverhead + len(k)
					if frame.path != nil {
						depth = frame.path.depth + 1
						pathBytes += frame.path.pathBytes
					}
					childPath = &schemaPathNode{parent: frame.path, segment: k, depth: depth, pathBytes: pathBytes}
				}
				stack = append(stack, schemaFrame{
					schema:     child,
					path:       childPath,
					reachable:  frame.reachable,
					isProperty: true,
				})
			}
		}

		for _, kw := range eventHeaderSubschemaKeywords {
			sub, ok := schema[kw]
			if !ok {
				continue
			}
			switch s := sub.(type) {
			case map[string]any:
				stack = append(stack, schemaFrame{schema: s})
			case []any:
				for _, elem := range s {
					child, ok := elem.(map[string]any)
					if !ok {
						continue
					}
					stack = append(stack, schemaFrame{schema: child})
				}
			}
		}

		for _, kw := range eventHeaderSubschemaMapKeywords {
			subMap, ok := schema[kw].(map[string]any)
			if !ok {
				continue
			}
			for _, v := range subMap {
				child, ok := v.(map[string]any)
				if !ok {
					continue
				}
				stack = append(stack, schemaFrame{schema: child})
			}
		}
	}

	slices.SortFunc(bindings, func(a, b eventParamHeaderBinding) int {
		if c := cmp.Compare(strings.ToLower(a.header), strings.ToLower(b.header)); c != 0 {
			return c
		}
		return slices.Compare(a.path, b.path)
	})
	return bindings, nil
}

func filterEventDescriptorsForHTTP(ctx context.Context, descriptors []eventDescriptor) []eventDescriptor {
	filtered := make([]eventDescriptor, 0, len(descriptors))
	for _, d := range descriptors {
		if _, err := parseEventParamHeaderBindingsMode(d.InputSchema, false); err != nil {
			slog.WarnContext(ctx, "Excluding MCP event with invalid x-mcp-header annotation", "event", d.Name, "error", err)
			continue
		}
		filtered = append(filtered, d)
	}
	return filtered
}

func formatSafeJSONNumber(num json.Number) (string, bool) {
	if i, err := num.Int64(); err == nil {
		if i < minSafeJSONInteger || i > maxSafeJSONInteger {
			return "", false
		}
		return strconv.FormatInt(i, 10), true
	}
	rat, ok := new(big.Rat).SetString(num.String())
	if !ok || !rat.IsInt() {
		return "", false
	}
	bi := rat.Num()
	if !bi.IsInt64() {
		return "", false
	}
	i := bi.Int64()
	if i < minSafeJSONInteger || i > maxSafeJSONInteger {
		return "", false
	}
	return strconv.FormatInt(i, 10), true
}

func formatEventParamToken(tok json.Token, valueType string) (string, bool) {
	if tok == nil {
		return "", false
	}
	switch valueType {
	case "string":
		s, ok := tok.(string)
		if !ok {
			return "", false
		}
		return encodeMCPHeaderName(s), true
	case "boolean":
		b, ok := tok.(bool)
		if !ok {
			return "", false
		}
		return strconv.FormatBool(b), true
	case "integer":
		num, ok := tok.(json.Number)
		if !ok {
			return "", false
		}
		return formatSafeJSONNumber(num)
	default:
		return "", false
	}
}

type eventParamHeaderNode struct {
	bindingIdx int
	children   map[string]*eventParamHeaderNode
}

func buildEventParamHeaderTrie(bindings []eventParamHeaderBinding) *eventParamHeaderNode {
	root := &eventParamHeaderNode{bindingIdx: -1}
	for i, b := range bindings {
		if len(b.path) == 0 {
			continue
		}
		cur := root
		for _, seg := range b.path {
			if cur.children == nil {
				cur.children = make(map[string]*eventParamHeaderNode)
			}
			next := cur.children[seg]
			if next == nil {
				next = &eventParamHeaderNode{bindingIdx: -1}
				cur.children[seg] = next
			}
			cur = next
		}
		cur.bindingIdx = i
	}
	return root
}

func skipJSONContainer(dec *json.Decoder) error {
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); ok && (delim == '{' || delim == '[') {
		return skipJSONContainer(dec)
	}
	return nil
}

func clearEventParamSubtree(node *eventParamHeaderNode, present []bool) {
	stack := []*eventParamHeaderNode{node}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur.bindingIdx >= 0 {
			present[cur.bindingIdx] = false
		}
		for _, child := range cur.children {
			stack = append(stack, child)
		}
	}
}

func normalizeEventArguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid event arguments: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("event arguments must be a JSON object")
	}
	if !dec.More() {
		endTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid event arguments: %w", err)
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
			return nil, errors.New("invalid event arguments: expected closing brace")
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, errors.New("invalid event arguments: trailing data")
		}
		return nil, nil
	}

	type frame struct {
		isObject bool
		seen     map[string]struct{}
	}
	stack := []frame{{isObject: true, seen: make(map[string]struct{})}}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if !dec.More() {
			endTok, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("invalid event arguments: %w", err)
			}
			want := json.Delim(']')
			if top.isObject {
				want = json.Delim('}')
			}
			if endDelim, ok := endTok.(json.Delim); !ok || endDelim != want {
				return nil, errors.New("invalid event arguments: mismatched delimiter")
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if top.isObject {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("invalid event arguments: %w", err)
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("invalid event arguments: expected object key")
			}
			if _, dup := top.seen[key]; dup {
				return nil, fmt.Errorf("duplicate key %q in event arguments", key)
			}
			top.seen[key] = struct{}{}
		}
		valTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid event arguments: %w", err)
		}
		if d, ok := valTok.(json.Delim); ok {
			switch d {
			case '{':
				stack = append(stack, frame{isObject: true, seen: make(map[string]struct{})})
			case '[':
				stack = append(stack, frame{isObject: false})
			default:
				return nil, errors.New("invalid event arguments: unexpected delimiter")
			}
		}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid event arguments: trailing data")
	}
	return slices.Clone(trimmed), nil
}

func extractEventParamHeaders(arguments json.RawMessage, bindings []eventParamHeaderBinding) []eventParamHeader {
	if len(bindings) == 0 || len(bytes.TrimSpace(arguments)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(arguments))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}

	root := buildEventParamHeaderTrie(bindings)
	values := make([]string, len(bindings))
	present := make([]bool, len(bindings))

	var walkObject func(node *eventParamHeaderNode) error
	walkObject = func(node *eventParamHeaderNode) error {
		var seen map[string]struct{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("expected JSON object key")
			}
			child := node.children[key]
			if child == nil {
				if err := skipJSONValue(dec); err != nil {
					return err
				}
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, 1)
			}
			if _, dup := seen[key]; dup {
				clearEventParamSubtree(child, present)
			} else {
				seen[key] = struct{}{}
			}
			valTok, err := dec.Token()
			if err != nil {
				return err
			}
			if delim, ok := valTok.(json.Delim); ok {
				if child.bindingIdx >= 0 {
					present[child.bindingIdx] = false
				}
				switch delim {
				case '{':
					if len(child.children) > 0 {
						if err := walkObject(child); err != nil {
							return err
						}
					} else if err := skipJSONContainer(dec); err != nil {
						return err
					}
				case '[':
					if err := skipJSONContainer(dec); err != nil {
						return err
					}
				default:
					return errors.New("unexpected JSON delimiter")
				}
				continue
			}
			if child.bindingIdx >= 0 {
				if val, ok := formatEventParamToken(valTok, bindings[child.bindingIdx].valueType); ok {
					values[child.bindingIdx] = val
					present[child.bindingIdx] = true
				} else {
					present[child.bindingIdx] = false
				}
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
			return errors.New("expected closing JSON object delimiter")
		}
		return nil
	}

	if err := walkObject(root); err != nil {
		return nil
	}

	headers := make([]eventParamHeader, 0, len(bindings))
	for i, b := range bindings {
		if present[i] {
			headers = append(headers, eventParamHeader{name: b.header, value: values[i]})
		}
	}
	return headers
}

func isHeaderMismatchError(err error) bool {
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr.Code == gomcp.CodeHeaderMismatch
}
