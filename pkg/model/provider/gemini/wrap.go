package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/docker/portcullis"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/interactions"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// ErrInvalidFunctionCall is returned when Gemini fails to produce a valid
// function call.
var ErrInvalidFunctionCall = modelerrors.ErrInvalidFunctionCall

// apiError is the part of an SDK HTTP error the retry loop and rejection
// classification need. message is the provider's own error message, never
// the raw response body.
type apiError struct {
	status   int
	message  string
	response *http.Response
	details  []map[string]any
	body     string
}

// asAPIError extracts an HTTP error from the Interactions SDK, or from the
// GenAI SDK used for embeddings.
func asAPIError(err error) (apiError, bool) {
	if e, ok := errors.AsType[*apierrors.CreateInteractionClientError](err); ok {
		return interactionAPIError(e.Error_, e.HTTPMeta.Response), true
	}
	if e, ok := errors.AsType[*apierrors.CreateInteractionServerError](err); ok {
		return interactionAPIError(e.Error_, e.HTTPMeta.Response), true
	}
	if e, ok := errors.AsType[*apierrors.APIError](err); ok {
		return apiError{status: e.StatusCode, message: e.Message, response: e.RawResponse, body: e.Body}, true
	}
	if e, ok := errors.AsType[*apierrors.ResponseValidationError](err); ok {
		return apiError{status: e.StatusCode, message: e.Message, response: e.RawResponse, body: e.Body}, true
	}
	// The GenAI SDK returns APIError by value.
	if e, ok := errors.AsType[genai.APIError](err); ok {
		return apiError{status: e.Code, message: e.Message, details: e.Details}, true
	}
	return apiError{}, false
}

func interactionAPIError(body interactions.Error, response *http.Response) apiError {
	e := apiError{response: response}
	if response != nil {
		e.status = response.StatusCode
	}
	if body.Message != nil {
		e.message = *body.Message
	}
	return e
}

// wrapGeminiError wraps an SDK HTTP error in a *modelerrors.StatusError so
// the retry loop sees the status code and Retry-After header. HTTP 400
// rejections are decorated with a bounded [RequestRejectionCategory] derived
// only from the provider's message. Other errors pass through unchanged.
func wrapGeminiError(err error) error {
	if err == nil {
		return nil
	}
	apiErr, ok := asAPIError(err)
	if !ok {
		return err
	}

	wrapped := err
	if apiErr.status == http.StatusBadRequest {
		category, _ := classifyByMessage(apiErr.message)
		wrapped = &APIRejectionError{Category: category, Message: apiErr.message, err: err}
	}
	wrapped = modelerrors.WrapHTTPError(apiErr.status, apiErr.response, wrapped)
	if statusErr, ok := errors.AsType[*modelerrors.StatusError](wrapped); ok &&
		statusErr.StatusCode == http.StatusTooManyRequests && statusErr.RetryAfter <= 0 {
		statusErr.RetryAfter = retryDelayFromAPIError(apiErr)
	}
	return wrapped
}

const maxRetryInfoBodyBytes = 1 << 20

type restoredReadCloser struct {
	io.Reader

	closeFn func() error
}

func (r restoredReadCloser) Close() error { return r.closeFn() }

func retryDelayFromAPIError(apiErr apiError) time.Duration {
	if d := parseGeminiRetryDelay(apiErr.details); d > 0 {
		return d
	}
	if apiErr.body != "" {
		if d := parseGeminiRetryDelayFromBody([]byte(apiErr.body)); d > 0 {
			return d
		}
	}
	if apiErr.response != nil && apiErr.response.Body != nil {
		origBody := apiErr.response.Body
		raw, err := io.ReadAll(io.LimitReader(origBody, maxRetryInfoBodyBytes))
		apiErr.response.Body = restoredReadCloser{
			Reader:  io.MultiReader(bytes.NewReader(raw), origBody),
			closeFn: origBody.Close,
		}
		if err == nil {
			return parseGeminiRetryDelayFromBody(raw)
		}
	}
	return 0
}

func parseGeminiRetryDelay(details []map[string]any) time.Duration {
	for _, detail := range details {
		typ, _ := detail["@type"].(string)
		if !strings.HasSuffix(typ, "google.rpc.RetryInfo") {
			continue
		}
		raw, _ := detail["retryDelay"].(string)
		d, err := time.ParseDuration(strings.TrimSpace(raw))
		if err == nil && d > 0 {
			return d
		}
	}
	return 0
}

func parseGeminiRetryDelayFromBody(body []byte) time.Duration {
	if len(body) == 0 {
		return 0
	}
	var envelope struct {
		Error *struct {
			Details []map[string]any `json:"details"`
		} `json:"error"`
		Details []map[string]any `json:"details"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return 0
	}
	if envelope.Error != nil {
		if d := parseGeminiRetryDelay(envelope.Error.Details); d > 0 {
			return d
		}
	}
	return parseGeminiRetryDelay(envelope.Details)
}

// APIRejectionError adds a fixed category hint and a bounded, sanitized
// provider message to an HTTP 400. Retaining message context supports
// phrase-based overflow/retry classification.
type APIRejectionError struct {
	Category RequestRejectionCategory
	// Message is the provider's raw error message.
	Message string

	err error
}

func (e *APIRejectionError) Unwrap() error { return e.err }

func (e *APIRejectionError) Error() string {
	msg := fmt.Sprintf("provider rejected the request (%s): %s", e.Category, categoryHint(e.Category))
	if detail := sanitizeAPIErrorMessage(e.Message); detail != "" {
		msg += " — provider message: " + detail
	}
	return msg
}

// streamErrorStatuses maps google.rpc status names found in mid-stream error
// codes to HTTP statuses, so the runtime retries them like HTTP errors.
var streamErrorStatuses = []struct {
	code   string
	status int
}{
	{"RESOURCE_EXHAUSTED", http.StatusTooManyRequests},
	{"UNAVAILABLE", http.StatusServiceUnavailable},
	{"DEADLINE_EXCEEDED", http.StatusGatewayTimeout},
	{"INTERNAL", http.StatusInternalServerError},
}

// streamEventError converts an error event received mid-stream.
func streamEventError(e *interactions.Error) error {
	var code, message string
	if e != nil && e.Code != nil {
		code = *e.Code
	}
	if e != nil && e.Message != nil {
		message = *e.Message
	}
	var parts []string
	for _, part := range []string{code, message} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	err := providerFailure("gemini", strings.Join(parts, ": "))
	if errors.Is(err, ErrInvalidFunctionCall) {
		return err
	}
	normalized := strings.ToUpper(strings.ReplaceAll(code, "-", "_"))
	for _, s := range streamErrorStatuses {
		if strings.Contains(normalized, s.code) {
			return modelerrors.WrapHTTPError(s.status, nil, err)
		}
	}
	return err
}

// interactionError reports an interaction that ended without completing.
func interactionError(status interactions.InteractionStatus, detail string) error {
	return providerFailure(fmt.Sprintf("gemini: interaction %s", status), detail)
}

// invalidFunctionCallMarkers identify Gemini's malformed or unexpected tool
// call failures, which the runtime retries.
var invalidFunctionCallMarkers = []string{
	"malformed_function_call", "malformed function call",
	"unexpected_tool_call", "unexpected tool call",
}

func providerFailure(prefix, message string) error {
	lower := strings.ToLower(message)
	for _, marker := range invalidFunctionCallMarkers {
		if strings.Contains(lower, marker) {
			return fmt.Errorf("%s: %w: %s", prefix, ErrInvalidFunctionCall, message)
		}
	}
	if message == "" {
		return errors.New(prefix)
	}
	return fmt.Errorf("%s: %s", prefix, message)
}

// maxSanitizedAPIErrorMessageBytes bounds the provider message preserved in
// [APIRejectionError.Error]: enough for downstream substring classification
// (e.g. "input token count"), well short of an unbounded response body.
const maxSanitizedAPIErrorMessageBytes = 300

// sanitizeAPIErrorMessage returns a bounded, single-line, secret-redacted
// rendering of a provider message. Braces are rewritten to parentheses so a
// JSON envelope embedded in the message (e.g. a proxy forwarding an upstream
// body) can't be re-parsed by modelerrors.StatusError.Error and override this
// package's category and hint.
func sanitizeAPIErrorMessage(message string) string {
	if message == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(message))
	for _, r := range message {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteRune(' ')
		case r == '{':
			b.WriteRune('(')
		case r == '}':
			b.WriteRune(')')
		default:
			b.WriteRune(r)
		}
	}
	collapsed := strings.Join(strings.Fields(b.String()), " ")
	redacted := portcullis.Redact(collapsed)
	return chat.TruncateUTF8Bytes(redacted, maxSanitizedAPIErrorMessageBytes)
}

// categoryHint returns a short, safe, actionable explanation for a
// [RequestRejectionCategory]. It never echoes provider-supplied text.
func categoryHint(c RequestRejectionCategory) string {
	switch c {
	case RejectionMissingResponseModalities:
		return "the response may need an explicit output modality (e.g. image) that this request didn't set"
	case RejectionIncompatibleFunctionOrBuiltinTools:
		return "the combination of tools enabled for this request may not be supported by this model"
	case RejectionIncompatibleToolConfig:
		return "the tool-invocation configuration may not be supported by this model"
	case RejectionStructuredOutputConflict:
		return "structured output may conflict with another option in this request"
	case RejectionModelOrAPICapabilityMismatch:
		return "this model may not support a feature enabled for this request (e.g. thinking/reasoning)"
	default:
		return "the request shape may be incompatible with this model or its current configuration"
	}
}
