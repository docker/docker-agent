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
	Explode     bool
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
		// The message of err may hold credentials: it quotes the spec.
		msg := "invalid YAML or JSON"
		if yamlErr, ok := errors.AsType[yaml.Error](err); ok {
			msg = yaml.FormatErrorWithToken(msg, yamlErr.GetToken(), false, false)
		}
		return nil, errors.New("failed to parse OpenAPI spec: " + msg)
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
		return nil, errors.New("failed to parse OpenAPI spec: unsupported openapi version (expected 3.x)")
	}

	r := &specResolver{
		root:             root,
		allowRefSiblings: isOpenAPI31OrLater(version),
		mergedPairs:      make(map[[2]string]yaml.MapSlice),
	}
	doc := &openAPIDocument{}

	if serversRaw, ok := mapLookup(root, "servers"); ok {
		if servers, ok := serversRaw.([]any); ok {
			for _, item := range servers {
				m := r.resolveMapping(item, map[string]bool{}, refSiblingsIgnore)
				if u, ok := mapLookupString(m, "url"); ok {
					doc.Servers = append(doc.Servers, openAPIServer{URL: u})
				}
			}
		}
	}

	if pathsRaw, ok := mapLookup(root, "paths"); ok {
		pathsMap := r.resolveMapping(pathsRaw, map[string]bool{}, refSiblingsIgnore)
		for _, entry := range pathsMap {
			pathStr, ok := entry.Key.(string)
			if !ok || !strings.HasPrefix(pathStr, "/") {
				continue
			}
			pathItem, sharedParams := r.resolvePathItem(entry.Value, map[string]bool{})
			if pathItem == nil {
				continue
			}
			var ops []openAPIMethodOp
			for _, m := range httpMethods {
				opRaw, ok := mapLookup(pathItem, m.key)
				if !ok {
					continue
				}
				opMap := r.resolveMapping(opRaw, map[string]bool{}, refSiblingsIgnore)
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

type refSiblingMode uint8

const (
	refSiblingsIgnore refSiblingMode = iota
	refSiblingsReference
	refSiblingsSchema
)

func isOpenAPI31OrLater(version string) bool {
	rest, ok := strings.CutPrefix(version, "3.")
	if !ok {
		return false
	}
	minorPart, _, _ := strings.Cut(rest, ".")
	minorPart, _, _ = strings.Cut(minorPart, "-")
	minor, err := strconv.Atoi(minorPart)
	return err == nil && minor >= 1
}

type specResolver struct {
	root             yaml.MapSlice
	steps            int
	budgetExceeded   bool
	allowRefSiblings bool
	mergedPairs      map[[2]string]yaml.MapSlice
}

func (r *specResolver) consumeStep() bool {
	return r.consumeSteps(1)
}

func (r *specResolver) consumeSteps(n int) bool {
	if n < 1 {
		n = 1
	}
	r.steps += n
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
		pm := r.resolveMapping(item, map[string]bool{}, refSiblingsReference)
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
		explode, specified := mapLookupBool(pm, "explode")
		if !specified {
			explode = in == "query" // Query parameters default to form with explode enabled.
		}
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
			Explode:     explode,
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
	rbMap := r.resolveMapping(rbRaw, map[string]bool{}, refSiblingsReference)
	contentRaw, ok := mapLookup(rbMap, "content")
	if !ok {
		return nil
	}
	contentMap := r.resolveMapping(contentRaw, map[string]bool{}, refSiblingsIgnore)
	jsonRaw, ok := mapLookup(contentMap, "application/json")
	if !ok {
		return nil
	}
	jsonMap := r.resolveMapping(jsonRaw, map[string]bool{}, refSiblingsIgnore)
	schemaRaw, ok := mapLookup(jsonMap, "schema")
	if !ok {
		return nil
	}
	schemaMap := r.resolveMapping(schemaRaw, map[string]bool{}, refSiblingsSchema)
	propsRaw, ok := mapLookup(schemaMap, "properties")
	if !ok {
		return nil
	}
	propsMap := r.resolveMapping(propsRaw, map[string]bool{}, refSiblingsIgnore)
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
	s := r.resolveMapping(raw, map[string]bool{}, refSiblingsSchema)
	prop := schemaProperty(s)
	if items, ok := mapLookup(s, "items"); ok && prop["type"] == "array" {
		item := r.resolveMapping(items, map[string]bool{}, refSiblingsSchema)
		if typ := scalarItemType(item); typ != nil {
			itemProp := schemaProperty(item)
			itemProp["type"] = typ
			prop["items"] = itemProp
		}
	}
	return prop
}

// scalarItemType returns the type of array items, including "null" when they
// are nullable. It returns nil for items that schemaProperty does not fully
// describe: it drops the fields of objects and the items of nested arrays.
func scalarItemType(s yaml.MapSlice) any {
	raw, _ := mapLookup(s, "type")
	types := schemaTypeList(raw)
	if len(types) == 0 || slices.Contains(types, "array") || slices.Contains(types, "object") {
		return nil
	}
	// OpenAPI 3.0 has no "null" type.
	if nullable, _ := mapLookupBool(s, "nullable"); nullable && !slices.Contains(types, "null") {
		types = append(types, "null")
	}
	if len(types) == 1 {
		return types[0]
	}
	union := make([]any, len(types))
	for i, typ := range types {
		union[i] = typ
	}
	return union
}

func schemaProperty(s yaml.MapSlice) map[string]any {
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

// resolvePathItem resolves a Path Item Object, preserving non-conflicting local
// operations and merging shared parameters alongside $ref in both OpenAPI 3.0 and 3.1.
func (r *specResolver) resolvePathItem(val any, visited map[string]bool) (yaml.MapSlice, []openAPIParameter) {
	m, ok := asMapSlice(val)
	if !ok {
		return nil, nil
	}
	ref, ok := mapLookupString(m, "$ref")
	if !ok {
		return m, r.parseParameters(m)
	}
	ptr, ok := parseLocalJSONPointer(ref)
	if !ok || visited[ptr] {
		return nil, nil
	}
	if !r.consumeStep() {
		return nil, nil
	}
	visited[ptr] = true
	defer delete(visited, ptr)

	base, baseParams := r.resolvePathItem(r.resolvePointer(ptr), visited)
	if base == nil {
		return nil, nil
	}
	if len(m) == 1 {
		return base, baseParams
	}
	localParams := r.parseParameters(m)
	if !r.consumeSteps(1 + (len(base)+len(m)+len(baseParams)+len(localParams))/64) {
		return nil, nil
	}
	mergedParams := mergeParameters(baseParams, localParams)
	out := make(yaml.MapSlice, len(base), len(base)+len(m))
	copy(out, base)
	index := buildMapSliceIndex(out, len(m))
	for _, entry := range m {
		keyStr, ok := entry.Key.(string)
		if !ok || keyStr == "$ref" || keyStr == "parameters" {
			continue
		}
		out = setIndexedMapSliceEntry(out, index, keyStr, entry.Value)
	}
	return out, mergedParams
}

func (r *specResolver) resolveMapping(val any, visited map[string]bool, mode refSiblingMode) yaml.MapSlice {
	resolved, _, _ := r.resolveMappingTracked(val, visited, mode)
	return resolved
}

func (r *specResolver) resolveMappingTracked(val any, visited map[string]bool, mode refSiblingMode) (resolved yaml.MapSlice, refs []string, truncated bool) {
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
		if mode == refSiblingsSchema {
			return r.resolveShallowSchema(val), nil, true
		}
		return nil, nil, true
	}
	if !r.consumeStep() {
		return nil, nil, false
	}
	visited[ptr] = true
	defer delete(visited, ptr)

	target := r.resolvePointer(ptr)
	res, targetRefs, targetTrunc := r.resolveMappingTracked(target, visited, mode)
	if res == nil {
		return nil, nil, targetTrunc
	}
	mergedRefs := append(targetRefs, ptr)
	if !r.allowRefSiblings || len(m) == 1 || mode == refSiblingsIgnore {
		return res, mergedRefs, targetTrunc
	}
	if mode == refSiblingsReference {
		return r.applyReferenceObjectSiblings(res, m), mergedRefs, targetTrunc
	}
	// Combine OpenAPI 3.1 siblings of $ref as a conjunction with the target.
	merged, mergeTrunc := r.mergeSchemaSlices(res, m, visited)
	return merged, mergedRefs, targetTrunc || mergeTrunc
}

func (r *specResolver) applyReferenceObjectSiblings(target, refObj yaml.MapSlice) yaml.MapSlice {
	var out yaml.MapSlice
	var index map[string]int
	for _, entry := range refObj {
		keyStr, ok := entry.Key.(string)
		if !ok || (keyStr != "summary" && keyStr != "description") {
			continue
		}
		if _, ok := entry.Value.(string); !ok {
			continue
		}
		if out == nil {
			if !r.consumeSteps(1 + len(target)/64) {
				return target
			}
			out = make(yaml.MapSlice, len(target), len(target)+2)
			copy(out, target)
			index = buildMapSliceIndex(out, 2)
		}
		out = setIndexedMapSliceEntry(out, index, keyStr, entry.Value)
	}
	if out == nil {
		return target
	}
	return out
}

func (r *specResolver) resolveShallowSchema(val any) yaml.MapSlice {
	return r.resolveShallowSchemaWithSeen(val, map[string]bool{})
}

func (r *specResolver) resolveShallowSchemaWithSeen(val any, seen map[string]bool) yaml.MapSlice {
	m, ok := asMapSlice(val)
	if !ok {
		return nil
	}
	ref, ok := mapLookupString(m, "$ref")
	if !ok {
		return stripSchemaRecursionKeys(m)
	}
	ptr, ok := parseLocalJSONPointer(ref)
	if !ok || seen[ptr] {
		return nil
	}
	if !r.consumeStep() {
		return nil
	}
	seen[ptr] = true
	defer delete(seen, ptr)

	res := r.resolveShallowSchemaWithSeen(r.resolvePointer(ptr), seen)
	if res == nil {
		return nil
	}
	if !r.allowRefSiblings || len(m) == 1 {
		return res
	}
	siblings := stripSchemaRecursionKeys(m)
	if len(siblings) == 0 {
		return res
	}
	merged, _ := r.mergeSchemaSlices(res, siblings, seen)
	return merged
}

func stripSchemaRecursionKeys(m yaml.MapSlice) yaml.MapSlice {
	out := make(yaml.MapSlice, 0, len(m))
	for _, item := range m {
		if k, ok := item.Key.(string); ok && (k == "$ref" || k == "properties") {
			continue
		}
		out = append(out, item)
	}
	return out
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
	types := schemaTypeList(raw)
	if len(types) == 0 {
		return "string"
	}
	for _, t := range types {
		if t != "null" {
			return t
		}
	}
	return types[0]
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

func buildMapSliceIndex(ms yaml.MapSlice, extraCap int) map[string]int {
	index := make(map[string]int, len(ms)+extraCap)
	for i, item := range ms {
		if k, ok := item.Key.(string); ok {
			if _, exists := index[k]; !exists {
				index[k] = i
			}
		}
	}
	return index
}

func setIndexedMapSliceEntry(ms yaml.MapSlice, index map[string]int, key, val any) yaml.MapSlice {
	if keyStr, ok := key.(string); ok {
		if idx, exists := index[keyStr]; exists {
			ms[idx].Value = val
			return ms
		}
		index[keyStr] = len(ms)
	}
	return append(ms, yaml.MapItem{Key: key, Value: val})
}

func (r *specResolver) mergeRefSibling(ms yaml.MapSlice, index map[string]int, key, val any, visited map[string]bool) (yaml.MapSlice, bool) {
	keyStr, ok := key.(string)
	if !ok {
		return append(ms, yaml.MapItem{Key: key, Value: val}), false
	}
	idx, exists := index[keyStr]
	if !exists {
		index[keyStr] = len(ms)
		return append(ms, yaml.MapItem{Key: key, Value: val}), false
	}
	prev := ms[idx].Value

	switch keyStr {
	case "enum":
		if a, okA := prev.([]any); okA {
			if b, okB := val.([]any); okB {
				ms[idx].Value = r.intersectEnums(a, b)
				return ms, false
			}
		}
	case "required":
		if a, okA := prev.([]any); okA {
			if b, okB := val.([]any); okB {
				ms[idx].Value = r.unionAnyStrings(a, b)
				return ms, false
			}
		}
	case "properties":
		a, aRefs, aTrunc := r.resolveMappingTracked(prev, visited, refSiblingsIgnore)
		b, bRefs, bTrunc := r.resolveMappingTracked(val, visited, refSiblingsIgnore)
		if a != nil && b != nil {
			undo := markVisited(visited, aRefs, bRefs)
			defer undo()
			props, propsTrunc := r.mergePropertiesMapSlice(a, b, visited)
			ms[idx].Value = props
			return ms, aTrunc || bTrunc || propsTrunc
		}
		return ms, aTrunc || bTrunc
	case "type":
		combined, valid, disjoint := intersectSchemaTypes(prev, val)
		if valid {
			ms[idx].Value = combined
			return ms, false
		}
		if disjoint {
			return setIndexedMapSliceEntry(ms, index, "enum", []any{}), false
		}
		return ms, false
	}
	ms[idx].Value = val
	return ms, false
}

func (r *specResolver) intersectEnums(a, b []any) []any {
	out := make([]any, 0)
	if !r.consumeSteps(1 + (len(a)+len(b))/64) {
		return out
	}
	inB := make(map[string]struct{}, len(b))
	for _, item := range b {
		if k, ok := canonicalJSONKey(normalizeYAMLValue(item)); ok {
			inB[k] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(a))
	for _, item := range a {
		k, ok := canonicalJSONKey(normalizeYAMLValue(item))
		if !ok {
			continue
		}
		if _, match := inB[k]; !match {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, item)
	}
	return out
}

func canonicalJSONKey(v any) (string, bool) {
	var b strings.Builder
	if !writeCanonicalJSONKey(&b, v) {
		return "", false
	}
	return b.String(), true
}

func writeCanonicalJSONKey(b *strings.Builder, v any) bool {
	if rat, ok := jsonNumberRat(v); ok {
		b.WriteByte('N')
		b.WriteString(rat.RatString())
		b.WriteByte(';')
		return true
	}

	switch val := v.(type) {
	case nil:
		b.WriteString("Z;")
		return true
	case bool:
		if val {
			b.WriteString("T;")
		} else {
			b.WriteString("F;")
		}
		return true
	case string:
		b.WriteByte('S')
		b.WriteString(strconv.Itoa(len(val)))
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte(';')
		return true
	case []any:
		b.WriteByte('A')
		b.WriteString(strconv.Itoa(len(val)))
		b.WriteByte('[')
		for _, elem := range val {
			if !writeCanonicalJSONKey(b, elem) {
				return false
			}
		}
		b.WriteByte(']')
		return true
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b.WriteByte('O')
		b.WriteString(strconv.Itoa(len(keys)))
		b.WriteByte('{')
		for _, k := range keys {
			b.WriteString(strconv.Itoa(len(k)))
			b.WriteByte(':')
			b.WriteString(k)
			b.WriteByte('=')
			if !writeCanonicalJSONKey(b, val[k]) {
				return false
			}
		}
		b.WriteByte('}')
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

func (r *specResolver) unionAnyStrings(a, b []any) []any {
	if !r.consumeSteps(1 + (len(a)+len(b))/64) {
		return a
	}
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
	if !r.consumeSteps(1 + (len(a)+len(b))/64) {
		return a, false
	}
	merged := make(yaml.MapSlice, len(a), len(a)+len(b))
	copy(merged, a)
	index := buildMapSliceIndex(merged, len(b))
	truncated := false
	for _, entry := range b {
		if r.budgetExceeded {
			return merged, truncated
		}
		keyStr, ok := entry.Key.(string)
		if !ok {
			merged = append(merged, entry)
			continue
		}
		idx, exists := index[keyStr]
		if !exists {
			index[keyStr] = len(merged)
			merged = append(merged, entry)
			continue
		}
		prev := merged[idx].Value
		prevPtr, okP := pureLocalRefPtr(prev)
		nextPtr, okN := pureLocalRefPtr(entry.Value)
		if okP && okN && !visited[prevPtr] && !visited[nextPtr] {
			if cached, hit := r.mergedPairs[[2]string{prevPtr, nextPtr}]; hit {
				merged[idx].Value = cached
				continue
			}
		}
		prevResolved, prevRefs, prevTrunc := r.resolveMappingTracked(prev, visited, refSiblingsSchema)
		nextResolved, nextRefs, nextTrunc := r.resolveMappingTracked(entry.Value, visited, refSiblingsSchema)
		subTrunc := prevTrunc || nextTrunc
		switch {
		case prevResolved != nil && nextResolved != nil:
			combined, mergeTrunc := r.mergeResolvedSchemas(prevResolved, nextResolved, prevRefs, nextRefs, visited)
			subTrunc = subTrunc || mergeTrunc
			if okP && okN && !subTrunc && !r.budgetExceeded {
				r.mergedPairs[[2]string{prevPtr, nextPtr}] = combined
			}
			merged[idx].Value = combined
		case prevResolved != nil:
			merged[idx].Value = prevResolved
		case nextResolved != nil:
			merged[idx].Value = nextResolved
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
	if !r.consumeSteps(1 + (len(base)+len(overlay))/64) {
		return base, false
	}
	out := make(yaml.MapSlice, len(base), len(base)+len(overlay))
	copy(out, base)
	index := buildMapSliceIndex(out, len(overlay))
	truncated := false
	for _, entry := range overlay {
		if r.budgetExceeded {
			break
		}
		if keyStr, ok := entry.Key.(string); ok && keyStr == "$ref" {
			continue
		}
		var subTrunc bool
		out, subTrunc = r.mergeRefSibling(out, index, entry.Key, entry.Value, visited)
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
	bothNumber := slices.Contains(a, "number") && slices.Contains(b, "number")
	for _, t := range a {
		if slices.Contains(b, t) {
			if !slices.Contains(out, t) {
				out = append(out, t)
			}
			continue
		}
		if !bothNumber &&
			((t == "number" && slices.Contains(b, "integer")) ||
				(t == "integer" && slices.Contains(b, "number"))) &&
			!slices.Contains(out, "integer") {
			out = append(out, "integer")
		}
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
