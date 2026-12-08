package oaistream

import (
	"errors"
	"fmt"

	"github.com/docker/portcullis"
	openaisdk "github.com/openai/openai-go/v3"

	"github.com/docker/docker-agent/pkg/modelerrors"
)

// WrapOpenAIError wraps an OpenAI SDK error in a *modelerrors.StatusError
// to carry HTTP status code and Retry-After metadata for the retry loop.
// Non-OpenAI errors (e.g. io.EOF, network errors) pass through unchanged.
// Exported so openai/response_stream.go can reuse it without duplication.
func WrapOpenAIError(err error) error {
	if err == nil {
		return nil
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
