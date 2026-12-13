package openapi

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
)

type openAPIDocument struct {
	Servers []openAPIServer
	Paths   []openAPIPathItem
}

type openAPIServer struct {
	URL string
}

type openAPIPathItem struct {
	Path       string
	Operations []openAPIMethodOp
}

type openAPIMethodOp struct {
	Method    string
	Operation *openAPIOperation
}

type openAPIOperation struct {
	OperationID string
	Summary     string
	Description string
	Parameters  []openAPIParameter
	RequestBody *openAPIRequestBody
}

type openAPIParameter struct {
	Name        string
	In          string
	Description string
	Required    bool
	Schema      map[string]any
}

type openAPIRequestBody struct {
	Properties []openAPIProperty
	Required   []string
}

type openAPIProperty struct {
	Name   string
	Schema map[string]any
}

var httpMethods = []struct {
	key    string
	method string
}{
	{"get", http.MethodGet},
	{"post", http.MethodPost},
	{"put", http.MethodPut},
	{"patch", http.MethodPatch},
	{"delete", http.MethodDelete},
	{"head", http.MethodHead},
	{"options", http.MethodOptions},
}

func parseOpenAPISpec(body []byte) (*openAPIDocument, error) {
	var raw any
	if err := yaml.UnmarshalWithOptions(body, &raw, yaml.UseOrderedMap()); err != nil {
		return nil, fmt.Errorf("failed to parse OpenAPI spec: %w", err)
	}

	root, ok := asMapSlice(raw)
	if !ok || len(root) == 0 {
		return nil, errors.New("failed to parse OpenAPI spec: expected object root")
	}
	rawVersion, hasOpenAPI := mapLookup(root, "openapi")
	if !hasOpenAPI {
		if _, hasSwagger := mapLookup(root, "swagger"); hasSwagger {
			return nil, errors.New("failed to parse OpenAPI spec: Swagger 2.0 is not supported (expected OpenAPI 3.x)")
		}
		return nil, errors.New("failed to parse OpenAPI spec: missing openapi version field")
	}
	version, ok := rawVersion.(string)
	version = strings.TrimSpace(version)
	if !ok || !strings.HasPrefix(version, "3.") {
		return nil, fmt.Errorf("failed to parse OpenAPI spec: unsupported openapi version %q (expected 3.x)", rawVersion)
	}

	r := &specResolver{
		root:        root,
		mergedPairs: make(map[[2]string]yaml.MapSlice),
	}
	doc := &openAPIDocument{}

	if serversRaw, ok := mapLookup(root, "servers"); ok {
		if servers, ok := serversRaw.([]any); ok {
			for _, item := range servers {
				m := r.resolveMapping(item, map[string]bool{})
				if u, ok := mapLookupString(m, "url"); ok {
					doc.Servers = append(doc.Servers, openAPIServer{URL: u})
				}
			}
		}
	}

	if pathsRaw, ok := mapLookup(root, "paths"); ok {
		pathsMap := r.resolveMapping(pathsRaw, map[string]bool{})
		for _, entry := range pathsMap {
			pathStr, ok := entry.Key.(string)
			if !ok {
				continue
			}
			pathItem := r.resolveMapping(entry.Value, map[string]bool{})
			if pathItem == nil {
				continue
			}
			sharedParams := r.parseParameters(pathItem)
			var ops []openAPIMethodOp
			for _, m := range httpMethods {
				opRaw, ok := mapLookup(pathItem, m.key)
				if !ok {
					continue
				}
				opMap := r.resolveMapping(opRaw, map[string]bool{})
				if opMap == nil {
					continue
				}
				ops = append(ops, openAPIMethodOp{
					Method:    m.method,
					Operation: r.parseOperation(opMap, sharedParams),
				})
			}
			doc.Paths = append(doc.Paths, openAPIPathItem{
				Path:       pathStr,
				Operations: ops,
			})
		}
	}

	if r.budgetExceeded {
		return nil, errors.New("failed to parse OpenAPI spec: reference resolution exceeded complexity limit")
	}

	return doc, nil
}

const maxResolveSteps = 10000

type specResolver struct {
	root           yaml.MapSlice
	steps          int
	budgetExceeded bool
	mergedPairs    map[[2]string]yaml.MapSlice
}

func (r *specResolver) consumeStep() bool {
	r.steps++
	if r.steps > maxResolveSteps {
		r.budgetExceeded = true
		return false
	}
	return true
}

func (r *specResolver) parseOperation(opMap yaml.MapSlice, sharedParams []openAPIParameter) *openAPIOperation {
	op := &openAPIOperation{}
	op.OperationID, _ = mapLookupString(opMap, "operationId")
	op.Summary, _ = mapLookupString(opMap, "summary")
	op.Description, _ = mapLookupString(opMap, "description")
	op.Parameters = mergeParameters(sharedParams, r.parseParameters(opMap))
	op.RequestBody = r.parseRequestBody(opMap)
	return op
}

func (r *specResolver) parseParameters(container yaml.MapSlice) []openAPIParameter {
	raw, ok := mapLookup(container, "parameters")
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil
	}

	params := make([]openAPIParameter, 0, len(list))
	for _, item := range list {
		pm := r.resolveMapping(item, map[string]bool{})
		if pm == nil {
			continue
		}
		name, _ := mapLookupString(pm, "name")
		in, _ := mapLookupString(pm, "in")
		if name == "" || (in != "path" && in != "query") {
			continue
		}
		desc, _ := mapLookupString(pm, "description")
		req, _ := mapLookupBool(pm, "required")
		var schema map[string]any
		if sRaw, ok := mapLookup(pm, "schema"); ok {
			schema = r.schemaToProperty(sRaw)
		} else {
			schema = map[string]any{"type": "string"}
		}
		params = append(params, openAPIParameter{
			Name:        name,
			In:          in,
			Description: desc,
			Required:    req,
			Schema:      schema,
		})
	}
	return params
}

func mergeParameters(shared, op []openAPIParameter) []openAPIParameter {
	if len(shared) == 0 {
		return op
	}
	if len(op) == 0 {
		return shared
	}
	type paramKey struct{ name, in string }
	overridden := make(map[paramKey]bool, len(op))
	for _, p := range op {
		overridden[paramKey{p.Name, p.In}] = true
	}
	merged := make([]openAPIParameter, 0, len(shared)+len(op))
	for _, p := range shared {
		if !overridden[paramKey{p.Name, p.In}] {
			merged = append(merged, p)
		}
	}
	return append(merged, op...)
}

func (r *specResolver) parseRequestBody(opMap yaml.MapSlice) *openAPIRequestBody {
	rbRaw, ok := mapLookup(opMap, "requestBody")
	if !ok {
		return nil
	}
	rbMap := r.resolveMapping(rbRaw, map[string]bool{})
	contentRaw, ok := mapLookup(rbMap, "content")
	if !ok {
		return nil
	}
	contentMap := r.resolveMapping(contentRaw, map[string]bool{})
	jsonRaw, ok := mapLookup(contentMap, "application/json")
	if !ok {
		return nil
	}
	jsonMap := r.resolveMapping(jsonRaw, map[string]bool{})
	schemaRaw, ok := mapLookup(jsonMap, "schema")
	if !ok {
		return nil
	}
	schemaMap := r.resolveMapping(schemaRaw, map[string]bool{})
	propsRaw, ok := mapLookup(schemaMap, "properties")
	if !ok {
		return nil
	}
	propsMap := r.resolveMapping(propsRaw, map[string]bool{})
	if propsMap == nil {
		return nil
	}

	rb := &openAPIRequestBody{
		Properties: make([]openAPIProperty, 0, len(propsMap)),
	}
	for _, entry := range propsMap {
		propName, ok := entry.Key.(string)
		if !ok {
			continue
		}
		rb.Properties = append(rb.Properties, openAPIProperty{
			Name:   propName,
			Schema: r.schemaToProperty(entry.Value),
		})
	}
	if reqRaw, ok := mapLookup(schemaMap, "required"); ok {
		if reqList, ok := reqRaw.([]any); ok {
			for _, item := range reqList {
				if s, ok := item.(string); ok {
					rb.Required = append(rb.Required, s)
				}
			}
		}
	}
	return rb
}

func (r *specResolver) schemaToProperty(raw any) map[string]any {
	s := r.resolveMapping(raw, map[string]bool{})
	if s == nil {
		return map[string]any{"type": "string"}
	}

	prop := map[string]any{
		"type": schemaTypeFromMap(s),
	}
	if desc, ok := mapLookupString(s, "description"); ok && desc != "" {
		prop["description"] = desc
	}
	if enumRaw, ok := mapLookup(s, "enum"); ok {
		if enumSlice, ok := enumRaw.([]any); ok {
			vals := make([]any, 0, len(enumSlice))
			for _, item := range enumSlice {
				vals = append(vals, normalizeYAMLValue(item))
			}
			prop["enum"] = vals
		}
	}
	if defRaw, ok := mapLookup(s, "default"); ok {
		prop["default"] = normalizeYAMLValue(defRaw)
	}
	return prop
}

var jsonPointerUnescape = strings.NewReplacer("~1", "/", "~0", "~")

func parseLocalJSONPointer(ref string) (string, bool) {
	frag, ok := strings.CutPrefix(ref, "#")
	if !ok {
		return "", false
	}
	ptr, err := url.PathUnescape(frag)
	if err != nil {
		return "", false
	}
	if ptr != "" && !strings.HasPrefix(ptr, "/") {
		return "", false
	}
	return ptr, true
}

func (r *specResolver) resolveMapping(val any, visited map[string]bool) yaml.MapSlice {
	resolved, _, _ := r.resolveMappingTracked(val, visited)
	return resolved
}

func (r *specResolver) resolveMappingTracked(val any, visited map[string]bool) (resolved yaml.MapSlice, refs []string, truncated bool) {
	m, ok := asMapSlice(val)
	if !ok {
		return nil, nil, false
	}
	ref, ok := mapLookupString(m, "$ref")
	if !ok {
		return m, nil, false
	}
	ptr, ok := parseLocalJSONPointer(ref)
	if !ok {
		return nil, nil, false
	}
	if visited[ptr] {
		return nil, nil, true
	}
	if !r.consumeStep() {
		return nil, nil, false
	}
	visited[ptr] = true
	defer delete(visited, ptr)

	target := r.resolvePointer(ptr)
	res, targetRefs, targetTrunc := r.resolveMappingTracked(target, visited)
	if res == nil {
		return nil, nil, targetTrunc
	}
	mergedRefs := append([]string{ptr}, targetRefs...)
	// Combine OpenAPI 3.1 siblings of $ref as a conjunction with the target.
	if len(m) == 1 {
		return res, mergedRefs, targetTrunc
	}
	merged, mergeTrunc := r.mergeSchemaSlices(res, m, visited)
	return merged, mergedRefs, targetTrunc || mergeTrunc
}

func pureLocalRefPtr(val any) (string, bool) {
	m, ok := asMapSlice(val)
	if !ok || len(m) != 1 {
		return "", false
	}
	ref, ok := mapLookupString(m, "$ref")
	if !ok {
		return "", false
	}
	return parseLocalJSONPointer(ref)
}

func markVisited(visited map[string]bool, refSets ...[]string) func() {
	var added []string
	for _, refs := range refSets {
		for _, ref := range refs {
			if visited[ref] {
				continue
			}
			visited[ref] = true
			added = append(added, ref)
		}
	}
	return func() {
		for _, ref := range added {
			delete(visited, ref)
		}
	}
}

func (r *specResolver) resolvePointer(ptr string) any {
	if ptr == "" {
		return r.root
	}
	ptr = strings.TrimPrefix(ptr, "/")
	var cur any = r.root
	for segment := range strings.SplitSeq(ptr, "/") {
		segment = jsonPointerUnescape.Replace(segment)

		switch node := cur.(type) {
		case yaml.MapSlice:
			val, ok := mapLookup(node, segment)
			if !ok {
				return nil
			}
			cur = val
		case []any:
			idx, err := strconv.Atoi(segment)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil
			}
			cur = node[idx]
		default:
			return nil
		}
	}
	return cur
}

func schemaTypeFromMap(m yaml.MapSlice) string {
	raw, ok := mapLookup(m, "type")
	if !ok {
		return "string"
	}
	if types := schemaTypeList(raw); len(types) > 0 {
		return types[0]
	}
	return "string"
}

func normalizeYAMLValue(val any) any {
	switch v := val.(type) {
	case yaml.MapSlice:
		out := make(map[string]any, len(v))
		for _, item := range v {
			out[fmt.Sprint(item.Key)] = normalizeYAMLValue(item.Value)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = normalizeYAMLValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = normalizeYAMLValue(item)
		}
		return out
	case uint64:
		if v <= math.MaxInt {
			return int(v)
		}
		return v
	case int64:
		if v >= math.MinInt && v <= math.MaxInt {
			return int(v)
		}
		return v
	default:
		return val
	}
}

func asMapSlice(val any) (yaml.MapSlice, bool) {
	ms, ok := val.(yaml.MapSlice)
	return ms, ok
}

func mapLookup(ms yaml.MapSlice, key string) (any, bool) {
	for _, item := range ms {
		if k, ok := item.Key.(string); ok && k == key {
			return item.Value, true
		}
	}
	return nil, false
}

func mapLookupString(ms yaml.MapSlice, key string) (string, bool) {
	v, ok := mapLookup(ms, key)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func mapLookupBool(ms yaml.MapSlice, key string) (bool, bool) {
	v, ok := mapLookup(ms, key)
	if !ok {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func setMapSliceEntry(ms yaml.MapSlice, key, val any) yaml.MapSlice {
	if keyStr, ok := key.(string); ok {
		for i, item := range ms {
			if existing, ok := item.Key.(string); ok && existing == keyStr {
				ms[i].Value = val
				return ms
			}
		}
	}
	return append(ms, yaml.MapItem{Key: key, Value: val})
}

func (r *specResolver) mergeRefSibling(ms yaml.MapSlice, key, val any, visited map[string]bool) (yaml.MapSlice, bool) {
	keyStr, ok := key.(string)
	if !ok {
		return setMapSliceEntry(ms, key, val), false
	}
	prev, exists := mapLookup(ms, keyStr)
	if !exists {
		return append(ms, yaml.MapItem{Key: key, Value: val}), false
	}

	switch keyStr {
	case "enum":
		if a, okA := prev.([]any); okA {
			if b, okB := val.([]any); okB {
				return setMapSliceEntry(ms, key, intersectEnums(a, b)), false
			}
		}
	case "required":
		if a, okA := prev.([]any); okA {
			if b, okB := val.([]any); okB {
				return setMapSliceEntry(ms, key, unionAnyStrings(a, b)), false
			}
		}
	case "properties":
		a, aRefs, aTrunc := r.resolveMappingTracked(prev, visited)
		b, bRefs, bTrunc := r.resolveMappingTracked(val, visited)
		if a != nil && b != nil {
			undo := markVisited(visited, aRefs, bRefs)
			defer undo()
			props, propsTrunc := r.mergePropertiesMapSlice(a, b, visited)
			return setMapSliceEntry(ms, key, props), aTrunc || bTrunc || propsTrunc
		}
		return ms, aTrunc || bTrunc
	case "type":
		combined, valid, disjoint := intersectSchemaTypes(prev, val)
		if valid {
			return setMapSliceEntry(ms, key, combined), false
		}
		if disjoint {
			return setMapSliceEntry(ms, "enum", []any{}), false
		}
		return ms, false
	}
	return setMapSliceEntry(ms, key, val), false
}

func intersectEnums(a, b []any) []any {
	normB := make([]any, len(b))
	for i, item := range b {
		normB[i] = normalizeYAMLValue(item)
	}
	out := make([]any, 0)
	var seen []any
	for _, item := range a {
		na := normalizeYAMLValue(item)
		if !slices.ContainsFunc(normB, func(cand any) bool { return jsonValuesEqual(na, cand) }) {
			continue
		}
		if slices.ContainsFunc(seen, func(prev any) bool { return jsonValuesEqual(na, prev) }) {
			continue
		}
		seen = append(seen, na)
		out = append(out, item)
	}
	return out
}

func jsonValuesEqual(a, b any) bool {
	if ra, okA := jsonNumberRat(a); okA {
		rb, okB := jsonNumberRat(b)
		return okB && ra.Cmp(rb) == 0
	}
	if _, okB := jsonNumberRat(b); okB {
		return false
	}

	switch va := a.(type) {
	case nil:
		return b == nil
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonValuesEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, elemA := range va {
			elemB, exists := vb[k]
			if !exists || !jsonValuesEqual(elemA, elemB) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func jsonNumberRat(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case int:
		return new(big.Rat).SetInt64(int64(n)), true
	case int64:
		return new(big.Rat).SetInt64(n), true
	case uint64:
		return new(big.Rat).SetInt(new(big.Int).SetUint64(n)), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(n), true
	default:
		return nil, false
	}
}

func unionAnyStrings(a, b []any) []any {
	out := make([]any, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, list := range [][]any{a, b} {
		for _, item := range list {
			if s, ok := item.(string); ok {
				if seen[s] {
					continue
				}
				seen[s] = true
			}
			out = append(out, item)
		}
	}
	return out
}

func (r *specResolver) mergePropertiesMapSlice(a, b yaml.MapSlice, visited map[string]bool) (yaml.MapSlice, bool) {
	merged := make(yaml.MapSlice, len(a), len(a)+len(b))
	copy(merged, a)
	truncated := false
	for _, entry := range b {
		if r.budgetExceeded {
			return merged, truncated
		}
		keyStr, ok := entry.Key.(string)
		if !ok {
			merged = setMapSliceEntry(merged, entry.Key, entry.Value)
			continue
		}
		prev, exists := mapLookup(merged, keyStr)
		if !exists {
			merged = setMapSliceEntry(merged, entry.Key, entry.Value)
			continue
		}
		prevPtr, okP := pureLocalRefPtr(prev)
		nextPtr, okN := pureLocalRefPtr(entry.Value)
		if okP && okN && !visited[prevPtr] && !visited[nextPtr] {
			if cached, hit := r.mergedPairs[[2]string{prevPtr, nextPtr}]; hit {
				merged = setMapSliceEntry(merged, entry.Key, cached)
				continue
			}
		}
		prevResolved, prevRefs, prevTrunc := r.resolveMappingTracked(prev, visited)
		nextResolved, nextRefs, nextTrunc := r.resolveMappingTracked(entry.Value, visited)
		subTrunc := prevTrunc || nextTrunc
		switch {
		case prevResolved != nil && nextResolved != nil:
			combined, mergeTrunc := r.mergeResolvedSchemas(prevResolved, nextResolved, prevRefs, nextRefs, visited)
			subTrunc = subTrunc || mergeTrunc
			if okP && okN && !subTrunc && !r.budgetExceeded {
				r.mergedPairs[[2]string{prevPtr, nextPtr}] = combined
			}
			merged = setMapSliceEntry(merged, entry.Key, combined)
		case prevResolved != nil:
			merged = setMapSliceEntry(merged, entry.Key, prevResolved)
		case nextResolved != nil:
			merged = setMapSliceEntry(merged, entry.Key, nextResolved)
		}
		if subTrunc {
			truncated = true
		}
	}
	return merged, truncated
}

func (r *specResolver) mergeResolvedSchemas(a, b yaml.MapSlice, aRefs, bRefs []string, visited map[string]bool) (yaml.MapSlice, bool) {
	undo := markVisited(visited, aRefs, bRefs)
	defer undo()
	return r.mergeSchemaSlices(a, b, visited)
}

func (r *specResolver) mergeSchemaSlices(base, overlay yaml.MapSlice, visited map[string]bool) (yaml.MapSlice, bool) {
	if !r.consumeStep() {
		return base, false
	}
	out := make(yaml.MapSlice, len(base), len(base)+len(overlay))
	copy(out, base)
	truncated := false
	for _, entry := range overlay {
		if r.budgetExceeded {
			break
		}
		if keyStr, ok := entry.Key.(string); ok && keyStr == "$ref" {
			continue
		}
		var subTrunc bool
		out, subTrunc = r.mergeRefSibling(out, entry.Key, entry.Value, visited)
		if subTrunc {
			truncated = true
		}
	}
	return out, truncated
}

func intersectSchemaTypes(prev, next any) (combined any, valid, disjoint bool) {
	a := schemaTypeList(prev)
	b := schemaTypeList(next)
	if len(a) == 0 || len(b) == 0 {
		return nil, false, false
	}
	var out []string
	for _, t := range a {
		if slices.Contains(b, t) && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	if !slices.Contains(out, "number") &&
		((slices.Contains(a, "integer") && slices.Contains(b, "number")) ||
			(slices.Contains(a, "number") && slices.Contains(b, "integer"))) &&
		!slices.Contains(out, "integer") {
		out = append(out, "integer")
	}
	if len(out) == 0 {
		return nil, false, true
	}
	if len(out) == 1 {
		return out[0], true, false
	}
	res := make([]any, len(out))
	for i, t := range out {
		res[i] = t
	}
	return res, true, false
}

func schemaTypeList(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
