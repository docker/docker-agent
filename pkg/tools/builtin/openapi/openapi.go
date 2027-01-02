package openapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/upstream"
	"github.com/docker/docker-agent/pkg/useragent"
)

type headerExpander interface {
	ExpandMap(ctx context.Context, values map[string]string) map[string]string
}

// CreateToolSet is used by the tools registry.
func CreateToolSet(ctx context.Context, toolset latest.Toolset, runConfig *config.RuntimeConfig) (tools.ToolSet, error) {
	expander := js.NewJsExpander(runConfig.EnvProvider())
	specURL := expander.Expand(ctx, toolset.URL, nil)

	var opts []Option
	if toolset.Timeout > 0 {
		opts = append(opts, WithTimeout(time.Duration(toolset.Timeout)*time.Second))
	}
	if toolset.MaxOutputBytes != nil {
		opts = append(opts, WithMaxOutputBytes(*toolset.MaxOutputBytes))
	}
	if toolset.AllowPrivateIPsEnabled() {
		opts = append(opts, WithAllowPrivateIPs(true))
	}
	opts = append(opts, WithAllowedHeaderOrigins(toolset.AllowedHeaderOrigins), WithExpander(expander))

	return New(specURL, toolset.Headers, opts...), nil
}

// ToolSet generates HTTP tools from an OpenAPI specification.
type ToolSet struct {
	specURL string
	headers map[string]string

	timeout         time.Duration
	maxOutputBytes  int
	allowPrivateIPs bool
	expander        headerExpander
	headerOrigins   []string
}

// Verify interface compliance.
var (
	_ tools.ToolSet      = (*ToolSet)(nil)
	_ tools.Instructable = (*ToolSet)(nil)
)

// Option configures an openapi ToolSet.
type Option func(*ToolSet)

// WithTimeout overrides the default HTTP client timeout (see
// [httpclient.DefaultToolHTTPTimeout]) used both for fetching the spec
// and for the generated tools' HTTP calls.
func WithTimeout(d time.Duration) Option {
	return func(t *ToolSet) { t.timeout = d }
}

// WithMaxOutputBytes limits the returned text; zero disables this cutoff.
// The HTTP response still has a separate 1 MiB read limit.
func WithMaxOutputBytes(limit int) Option {
	return func(t *ToolSet) { t.maxOutputBytes = limit }
}

// WithAllowPrivateIPs disables SSRF dial-time protection on both the spec
// fetch and the generated tools' HTTP calls. Operators opt in via
// `allow_private_ips: true` when the spec or its servers legitimately
// target internal services. Tests use this to talk to httptest.NewServer.
func WithAllowPrivateIPs(allow bool) Option {
	return func(t *ToolSet) { t.allowPrivateIPs = allow }
}

// WithAllowedHeaderOrigins names the origins, besides the spec URL's, that
// may receive the headers read from the caller's request.
func WithAllowedHeaderOrigins(origins []string) Option {
	return func(t *ToolSet) { t.headerOrigins = origins }
}

func WithExpander(expander headerExpander) Option {
	if expander == nil {
		expander = (*js.Expander)(nil)
	}
	return func(t *ToolSet) { t.expander = expander }
}

// New creates a new OpenAPI toolset from the given spec URL.
func New(specURL string, headers map[string]string, opts ...Option) *ToolSet {
	t := &ToolSet{
		specURL:        specURL,
		headers:        headers,
		timeout:        httpclient.DefaultToolHTTPTimeout,
		maxOutputBytes: maxOutputSize,
		expander:       (*js.Expander)(nil),
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Instructions returns usage instructions for the OpenAPI toolset.
func (t *ToolSet) Instructions() string {
	return fmt.Sprintf(`## OpenAPI tools

These tools were generated from the OpenAPI specification at %s.
Each tool corresponds to an API endpoint. Use the tool parameters as described.`, t.specURL)
}

// Tools fetches and parses the OpenAPI specification, returning a tool for each operation.
func (t *ToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	spec, err := t.fetchSpec(ctx)
	if err != nil {
		return nil, t.fetchError(err)
	}

	return t.buildTools(spec)
}

var quotedText = regexp.MustCompile(`"(\\.|[^"\\])*"`)

// withoutURL leaves out the URL that net/url and net/http repeat in their
// errors, and the parts of a URL, or of a redirect target, that they quote.
func withoutURL(err error) error {
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	if msg := urlErr.Err.Error(); quotedText.MatchString(msg) {
		return errors.New(quotedText.ReplaceAllString(msg, "(hidden)"))
	}
	return urlErr.Err
}

// fetchError leaves the credentials of the spec URL out of the message.
func (t *ToolSet) fetchError(err error) error {
	err = withoutURL(err)
	u, parseErr := url.Parse(t.specURL)
	if parseErr != nil {
		return fmt.Errorf("invalid OpenAPI spec URL: %w", err)
	}
	shown := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return fmt.Errorf("failed to fetch OpenAPI spec from %s: %w", &shown, err)
}

// fetchSpec retrieves and parses the OpenAPI specification from the configured URL.
func (t *ToolSet) fetchSpec(ctx context.Context) (*openAPIDocument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.specURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	useragent.SetIdentity(req)

	resp, err := headerClient(t.timeout, t.allowPrivateIPs, t.specURL, t.headers, nil).Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d", resp.StatusCode)
	}

	limitedReader := io.LimitReader(resp.Body, 10<<20) // 10MB limit
	body, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// Check if the spec was truncated.
	if len(body) >= 10<<20 {
		return nil, errors.New("OpenAPI spec exceeds 10MB size limit")
	}

	return parseOpenAPISpec(body)
}

// buildTools converts an OpenAPI spec into a list of tools.
func (t *ToolSet) buildTools(spec *openAPIDocument) ([]tools.Tool, error) {
	baseURL, err := t.resolveBaseURL(spec)
	if err != nil {
		return nil, err
	}

	used := make(map[string]bool)
	var result []tools.Tool
	for _, pathItem := range spec.Paths {
		for _, op := range pathItem.Operations {
			tool := t.operationToTool(baseURL, pathItem.Path, op.Method, op.Operation)
			tool.Name = uniqueToolName(tool.Name, used)
			result = append(result, tool)
		}
	}

	return result, nil
}

// resolveBaseURL determines the base URL for API requests.
func (t *ToolSet) resolveBaseURL(spec *openAPIDocument) (string, error) {
	if len(spec.Servers) > 0 && spec.Servers[0].URL != "" {
		serverURL := spec.Servers[0].URL

		// Resolve relative server URLs against the spec URL.
		if !strings.HasPrefix(serverURL, "http://") && !strings.HasPrefix(serverURL, "https://") {
			specParsed, err := url.Parse(t.specURL)
			if err != nil {
				return "", fmt.Errorf("failed to parse spec URL: %w", err)
			}

			resolved, err := specParsed.Parse(serverURL)
			if err != nil {
				return "", fmt.Errorf("failed to resolve server URL: %w", withoutURL(err))
			}

			serverURL = resolved.String()
		}

		return strings.TrimRight(serverURL, "/"), nil
	}

	// Fall back to the spec URL's origin.
	specParsed, err := url.Parse(t.specURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse spec URL: %w", err)
	}

	return fmt.Sprintf("%s://%s", specParsed.Scheme, specParsed.Host), nil
}

// operationToTool converts a single OpenAPI operation to a tool.
func (t *ToolSet) operationToTool(baseURL, path, method string, op *openAPIOperation) tools.Tool {
	name := operationToolName(path, method, op)
	desc := operationDescription(path, method, op)
	schema := operationSchema(op)

	readOnly := method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions

	return tools.Tool{
		Name:        name,
		Category:    "openapi",
		Description: desc,
		Parameters:  schema,
		Handler: tools.NewHandler((&openAPIHandler{
			baseURL:         baseURL,
			path:            path,
			method:          method,
			parameters:      op.Parameters,
			headers:         t.headers,
			timeout:         t.timeout,
			maxOutputBytes:  t.maxOutputBytes,
			allowPrivateIPs: t.allowPrivateIPs,
			expander:        t.expander,
			headerOrigins:   append([]string{t.specURL}, t.headerOrigins...),
		}).callTool),
		Annotations: tools.ToolAnnotations{
			ReadOnlyHint: readOnly,
			Title:        desc,
		},
	}
}

// operationToolName returns a tool name derived from the operationId or the method+path.
func operationToolName(path, method string, op *openAPIOperation) string {
	if name := sanitizeToolName(op.OperationID); name != "" {
		return name
	}

	if name := sanitizeToolName(strings.ToLower(method) + "_" + path); name != "" {
		return name
	}

	return "operation"
}

// operationDescription returns a human-readable description for the operation.
func operationDescription(path, method string, op *openAPIOperation) string {
	if op.Summary != "" {
		return op.Summary
	}

	if op.Description != "" {
		if r := []rune(op.Description); len(r) > 200 {
			return string(r[:200]) + "..."
		}
		return op.Description
	}

	return fmt.Sprintf("%s %s", method, path)
}

// operationSchema builds a JSON Schema object describing the tool parameters.
func operationSchema(op *openAPIOperation) map[string]any {
	properties := map[string]any{}
	var required []string

	// Path and query parameters.
	for _, p := range op.Parameters {
		prop := make(map[string]any, len(p.Schema)+1)
		maps.Copy(prop, p.Schema)
		if p.Description != "" {
			prop["description"] = p.Description
		}

		properties[p.Name] = prop
		if p.Required {
			required = append(required, p.Name)
		}
	}

	// JSON request body properties (prefixed with "body_").
	if op.RequestBody != nil {
		for _, prop := range op.RequestBody.Properties {
			properties["body_"+prop.Name] = prop.Schema
		}
		for _, req := range op.RequestBody.Required {
			required = append(required, "body_"+req)
		}
	}

	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}

	return schema
}

const maxToolNameLen = 64

// sanitizeToolName converts a string into an ASCII tool name matching
// [a-zA-Z0-9_] and bounded to maxToolNameLen bytes.
func sanitizeToolName(name string) string {
	var b strings.Builder
	b.Grow(min(len(name), maxToolNameLen))
	pendingSep := false
	for _, r := range name {
		if r == '{' || r == '}' {
			continue
		}
		if !isASCIIAlnum(r) {
			if b.Len() > 0 {
				pendingSep = true
			}
			continue
		}
		if pendingSep {
			if b.Len() >= maxToolNameLen-1 {
				return b.String()
			}
			b.WriteByte('_')
			pendingSep = false
		}
		b.WriteRune(r)
		if b.Len() >= maxToolNameLen {
			return b.String()
		}
	}
	return b.String()
}

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func uniqueToolName(base string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	for n := 2; ; n++ {
		suffix := "_" + strconv.Itoa(n)
		prefix := base
		if maxPrefix := maxToolNameLen - len(suffix); len(prefix) > maxPrefix {
			prefix = strings.TrimRight(prefix[:maxPrefix], "_")
		}
		candidate := prefix + suffix
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

// headerClient returns a client that sends the operator-supplied headers to
// the origin of rawURL only: a redirect elsewhere does not get them. A nil
// resolve resolves the ${headers.NAME} placeholders of their values from the
// upstream headers stored in the request context.
func headerClient(timeout time.Duration, allowPrivateIPs bool, rawURL string, headers map[string]string, resolve upstream.HeaderResolver) *http.Client {
	client := httpclient.ClientForAllowPrivateIPs(timeout, allowPrivateIPs)
	if len(headers) > 0 {
		client.Transport = upstream.NewHeaderTransportWithResolverForOrigin(client.Transport, rawURL, headers, resolve)
	}
	return client
}

// callerHeaders returns the headers for target and how to resolve them. Unless
// target is one of origins, they come resolved without the caller's request,
// less those that read it: the fetched spec, not the operator, picks the API
// server.
func callerHeaders(ctx context.Context, logger *slog.Logger, headers map[string]string, origins []string, target *url.URL) (map[string]string, upstream.HeaderResolver) {
	if slices.ContainsFunc(origins, func(o string) bool { return upstream.SameOrigin(o, target) }) {
		return headers, nil
	}

	kept, withheld := upstream.ResolveHeadersWithoutCaller(ctx, headers)
	if len(withheld) > 0 {
		logger.WarnContext(ctx, "OpenAPI server is not on the spec's origin: headers read from the request are not sent to it; list its origin in allowed_header_origins to send them",
			"origin", target.Scheme+"://"+target.Host, "headers", withheld)
	}
	// Resolving again would read the request for a value that expands to a placeholder.
	return kept, func(_ context.Context, resolved map[string]string) map[string]string { return resolved }
}

// openAPIHandler executes HTTP requests for an OpenAPI operation.
type openAPIHandler struct {
	baseURL    string
	path       string
	method     string
	parameters []openAPIParameter
	headers    map[string]string

	timeout         time.Duration
	maxOutputBytes  int
	allowPrivateIPs bool
	expander        headerExpander
	// headerOrigins may receive the headers read from the caller's request.
	headerOrigins []string
}

type openAPICallArgs map[string]any

// UnmarshalJSON keeps numbers as written: float64 rounds integers above 2^53
// and prints large ones in scientific notation in URLs.
func (a *openAPICallArgs) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode((*map[string]any)(a))
}

func (h *openAPIHandler) callTool(ctx context.Context, params openAPICallArgs) (*tools.ToolCallResult, error) {
	resolvedPath, queryParams, bodyParams := h.classifyParams(params)

	fullURL := h.baseURL + resolvedPath
	if len(queryParams) > 0 {
		fullURL += "?" + h.encodeQuery(queryParams)
	}

	var reqBody io.Reader = http.NoBody
	if len(bodyParams) > 0 {
		data, err := json.Marshal(bodyParams)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, h.method, fullURL, reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if len(bodyParams) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	expander := h.expander
	if expander == nil {
		expander = (*js.Expander)(nil)
	}
	useragent.SetIdentity(req)

	headers, resolve := callerHeaders(ctx, slog.Default(), expander.ExpandMap(ctx, h.headers), h.headerOrigins, req.URL)
	resp, err := headerClient(h.timeout, h.allowPrivateIPs, fullURL, headers, resolve).Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB limit
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	bodyTruncated := len(body) >= 1<<20
	if bodyTruncated {
		start := len(body) - 1
		for start > 0 && !utf8.RuneStart(body[start]) {
			start--
		}
		if !utf8.FullRune(body[start:]) {
			body = body[:start]
		}
	}
	output := limitOutput(string(body), h.maxOutputBytes)
	if bodyTruncated {
		output = "[WARNING: Response truncated at 1MB limit]\n" + output
	}

	if resp.StatusCode >= 400 {
		return tools.ResultError(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, output)), nil
	}

	return tools.ResultSuccess(output), nil
}

// classifyParams splits tool call arguments into path replacements, query parameters,
// and body parameters based on the OpenAPI path template and "body_" prefix convention.
func (h *openAPIHandler) classifyParams(params openAPICallArgs) (string, url.Values, map[string]any) {
	resolvedPath := h.path
	queryParams := url.Values{}
	bodyParams := map[string]any{}

	for key, value := range params {
		// Path parameter?
		placeholder := "{" + key + "}"
		if strings.Contains(h.path, placeholder) {
			resolvedPath = strings.ReplaceAll(resolvedPath, placeholder, pathParam(value))
			continue
		}

		// Body parameter? (prefixed with "body_") A null is kept: it can clear a nullable field.
		if after, ok := strings.CutPrefix(key, "body_"); ok {
			bodyParams[after] = value
			continue
		}

		// Otherwise it's a query parameter. Some models (e.g. OpenAI) send null for the
		// optional ones they leave out.
		if value == nil {
			continue
		}
		if items, ok := value.([]any); ok {
			if values := arrayItems(items); len(values) > 0 {
				queryParams[key] = values
			}
			continue
		}
		queryParams.Set(key, fmt.Sprint(value))
	}

	return resolvedPath, queryParams, bodyParams
}

func pathParam(value any) string {
	if items, ok := value.([]any); ok {
		if joined := joinEscaped(arrayItems(items), url.PathEscape); joined != "" {
			return joined
		}
		// An empty segment would address the parent collection.
		return url.PathEscape("[]")
	}
	return url.PathEscape(fmt.Sprint(value))
}

// arrayItems formats the items of an array parameter. Null items are left out,
// like null parameters.
func arrayItems(items []any) []string {
	values := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil {
			values = append(values, fmt.Sprint(item))
		}
	}
	return values
}

// joinEscaped separates values with literal commas: an escaped comma is part of
// a value.
func joinEscaped(values []string, escape func(string) string) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = escape(value)
	}
	return strings.Join(parts, ",")
}

// encodeQuery encodes query sorted by key, as [url.Values.Encode] does, but
// joins the values of the parameters that disable explode.
func (h *openAPIHandler) encodeQuery(query url.Values) string {
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(query)) {
		if h.explodes(key) {
			parts = append(parts, url.Values{key: query[key]}.Encode())
		} else {
			parts = append(parts, url.QueryEscape(key)+"="+joinEscaped(query[key], url.QueryEscape))
		}
	}
	return strings.Join(parts, "&")
}

func (h *openAPIHandler) explodes(key string) bool {
	return !slices.ContainsFunc(h.parameters, func(p openAPIParameter) bool {
		return p.In == "query" && p.Name == key && !p.Explode
	})
}
