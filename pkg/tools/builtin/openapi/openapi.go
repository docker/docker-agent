package openapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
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
	opts = append(opts, WithExpander(expander), WithURLTemplate(toolset.URL))

	return New(specURL, toolset.Headers, opts...), nil
}

// ToolSet generates HTTP tools from an OpenAPI specification.
type ToolSet struct {
	specURL     string
	urlTemplate string
	headers     map[string]string

	timeout         time.Duration
	maxOutputBytes  int
	allowPrivateIPs bool
	expander        headerExpander
}

// Verify interface compliance.
var (
	_ tools.ToolSet          = (*ToolSet)(nil)
	_ tools.Instructable     = (*ToolSet)(nil)
	_ tools.SourceIdentifier = (*ToolSet)(nil)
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

func WithExpander(expander headerExpander) Option {
	if expander == nil {
		expander = (*js.Expander)(nil)
	}
	return func(t *ToolSet) { t.expander = expander }
}

// WithURLTemplate records the unexpanded URL template (such as `${env.SPEC_URL}`)
// alongside the resolved spec URL so SourceIdentity stays distinct across env-var
// references without leaking secret values.
func WithURLTemplate(urlTemplate string) Option {
	return func(t *ToolSet) { t.urlTemplate = urlTemplate }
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

// SourceIdentity returns a stable, opaque identifier for deferred toolset persistence.
func (t *ToolSet) SourceIdentity() string {
	idInput := t.urlTemplate + "\x00" + tools.CanonicalEndpointURL(t.specURL)
	sum := sha256.Sum256([]byte(idInput))
	return fmt.Sprintf("openapi(digest=%s)", hex.EncodeToString(sum[:]))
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
		return nil, fmt.Errorf("failed to fetch OpenAPI spec from %s: %w", t.specURL, err)
	}

	return t.buildTools(spec)
}

// fetchSpec retrieves and parses the OpenAPI specification from the configured URL.
func (t *ToolSet) fetchSpec(ctx context.Context) (*openAPIDocument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.specURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	setHeaders(req, t.headers)

	client := httpclient.ClientForAllowPrivateIPs(t.timeout, t.allowPrivateIPs)
	resp, err := client.Do(req)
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

	var result []tools.Tool
	for _, pathItem := range spec.Paths {
		for _, op := range pathItem.Operations {
			result = append(result, t.operationToTool(baseURL, pathItem.Path, op.Method, op.Operation))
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
				return "", fmt.Errorf("failed to resolve server URL: %w", err)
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
			headers:         t.headers,
			timeout:         t.timeout,
			maxOutputBytes:  t.maxOutputBytes,
			allowPrivateIPs: t.allowPrivateIPs,
			expander:        t.expander,
		}).callTool),
		Annotations: tools.ToolAnnotations{
			ReadOnlyHint: readOnly,
			Title:        desc,
		},
	}
}

// operationToolName returns a tool name derived from the operationId or the method+path.
func operationToolName(path, method string, op *openAPIOperation) string {
	if op.OperationID != "" {
		return sanitizeToolName(op.OperationID)
	}

	return sanitizeToolName(strings.ToLower(method) + "_" + path)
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

// sanitizeToolName converts a string into a valid tool name.
func sanitizeToolName(name string) string {
	name = strings.NewReplacer(
		"/", "_",
		"-", "_",
		".", "_",
		"{", "",
		"}", "",
	).Replace(name)

	name = strings.Trim(name, "_")

	// Collapse multiple underscores.
	for strings.Contains(name, "__") {
		name = strings.ReplaceAll(name, "__", "_")
	}

	return name
}

// setHeaders sets identity headers (User-Agent, X-Docker-Agent-Version,
// X-Docker-Desktop-Version) plus any operator-supplied custom headers on
// an HTTP request. Header values may contain ${headers.NAME} placeholders
// that are resolved from upstream headers stored in the request context.
func setHeaders(req *http.Request, headers map[string]string) {
	useragent.SetIdentity(req)
	for k, v := range upstream.ResolveHeaders(req.Context(), headers) {
		req.Header.Set(k, v)
	}
}

// openAPIHandler executes HTTP requests for an OpenAPI operation.
type openAPIHandler struct {
	baseURL string
	path    string
	method  string
	headers map[string]string

	timeout         time.Duration
	maxOutputBytes  int
	allowPrivateIPs bool
	expander        headerExpander
}

type openAPICallArgs map[string]any

func (h *openAPIHandler) callTool(ctx context.Context, params openAPICallArgs) (*tools.ToolCallResult, error) {
	resolvedPath, queryParams, bodyParams := h.classifyParams(params)

	fullURL := h.baseURL + resolvedPath
	if len(queryParams) > 0 {
		fullURL += "?" + queryParams.Encode()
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
	headers := expander.ExpandMap(ctx, h.headers)
	setHeaders(req, headers)

	client := httpclient.ClientForAllowPrivateIPs(h.timeout, h.allowPrivateIPs)
	resp, err := client.Do(req)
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
			resolvedPath = strings.ReplaceAll(resolvedPath, placeholder, url.PathEscape(fmt.Sprintf("%v", value)))
			continue
		}

		// Body parameter? (prefixed with "body_")
		if after, ok := strings.CutPrefix(key, "body_"); ok {
			bodyParams[after] = value
			continue
		}

		// Otherwise it's a query parameter.
		queryParams.Set(key, fmt.Sprintf("%v", value))
	}

	return resolvedPath, queryParams, bodyParams
}
