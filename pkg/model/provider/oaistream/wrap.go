package oaistream

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/docker/portcullis"
	openaisdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/docker/docker-agent/pkg/modelerrors"
)

// WrapOpenAIError wraps an OpenAI SDK error in a *modelerrors.StatusError
// to carry HTTP status code and Retry-After metadata for the retry loop.
// Non-OpenAI errors (e.g. io.EOF, network errors) pass through unchanged.
// Exported so openai/response_stream.go can reuse it without duplication.
//
// In-band SSE errors arrive as *ssestream.StreamError on an HTTP 200 response,
// so the provider error type/code is mapped to the equivalent HTTP status and
// the nested retry hints are lifted into the StatusError.
func WrapOpenAIError(err error) error {
	if err == nil {
		return nil
	}
	if streamErr, ok := errors.AsType[*ssestream.StreamError](err); ok {
		if wrapped := wrapStreamError(streamErr); wrapped != nil {
			return wrapped
		}
		return err
	}
	apiErr, ok := errors.AsType[*openaisdk.Error](err)
	if !ok {
		return err
	}
	// Same "(Request-ID: ...)" form as the Anthropic SDK, so the ID survives
	// into the summarized error and can be matched with server-side logs.
	if apiErr.Response != nil {
		if id := apiErr.Response.Header.Get("X-Request-Id"); id != "" {
			err = fmt.Errorf("%w (Request-ID: %s)", err, id)
		}
	}
	// The SDK no longer includes the response body in Error().
	if raw := apiErr.RawJSON(); raw != "" {
		err = fmt.Errorf("%w %s", err, portcullis.Redact(raw))
	}
	return modelerrors.WrapHTTPError(apiErr.StatusCode, apiErr.Response, err)
}

// openAIStreamErrorPayload is the subset of an in-band SSE error event needed
// to classify it: {"error":{"type":...,"code":...,"headers":{...}}} where
// headers carries retry hints (retry-after seconds, retry-after-ms millis).
type openAIStreamErrorPayload struct {
	Error *struct {
		Type    string         `json:"type"`
		Code    string         `json:"code"`
		Headers map[string]any `json:"headers"`
	} `json:"error"`
}

// wrapStreamError converts an in-band SSE error event into a *StatusError so
// the generic retry/format pipeline treats it like a transport-level error.
// Returns nil when the event does not carry a recognised OpenAI error.
func wrapStreamError(streamErr *ssestream.StreamError) *modelerrors.StatusError {
	var payload openAIStreamErrorPayload
	if err := json.Unmarshal(streamErr.Event.Data, &payload); err != nil || payload.Error == nil {
		return nil
	}
	statusCode := statusCodeForStreamError(payload.Error.Type, payload.Error.Code)
	if statusCode == 0 {
		return nil
	}
	return &modelerrors.StatusError{
		StatusCode: statusCode,
		RetryAfter: retryAfterFromStreamHeaders(payload.Error.Headers),
		Err:        streamErr,
	}
}

// statusCodeForStreamError maps an in-band OpenAI error type or code to the
// HTTP status with the same retry/fallback semantics. Unknown values return 0
// so the original error passes through unchanged.
func statusCodeForStreamError(errorType, code string) int {
	switch code {
	case "server_is_overloaded":
		return http.StatusServiceUnavailable
	case "rate_limit_exceeded":
		return http.StatusTooManyRequests
	}
	switch errorType {
	case "service_unavailable_error", "overloaded_error":
		return http.StatusServiceUnavailable
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "timeout_error":
		return http.StatusGatewayTimeout
	case "api_error", "server_error":
		return http.StatusInternalServerError
	case "invalid_request_error":
		return http.StatusBadRequest
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "not_found_error":
		return http.StatusNotFound
	}
	return 0
}

// retryAfterFromStreamHeaders extracts the provider retry interval from the
// in-band error headers, preferring the millisecond form when both are present.
func retryAfterFromStreamHeaders(headers map[string]any) time.Duration {
	var seconds, millis time.Duration
	for name, value := range headers {
		switch {
		case strings.EqualFold(name, "retry-after-ms"):
			millis = parseDurationValue(value, time.Millisecond)
		case strings.EqualFold(name, "retry-after"):
			seconds = parseDurationValue(value, time.Second)
		}
	}
	if millis > 0 {
		return millis
	}
	return seconds
}

// parseDurationValue parses a JSON number or numeric string as a duration in
// the given unit, returning 0 for missing, invalid, or non-positive values.
func parseDurationValue(value any, unit time.Duration) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(value)), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * unit
}
