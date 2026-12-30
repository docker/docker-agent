package bedrock

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/modelerrors"
)

func makeTestBedrockError(statusCode int, retryAfterValue string) error {
	header := http.Header{}
	if retryAfterValue != "" {
		header.Set("Retry-After", retryAfterValue)
	}

	httpResp := &http.Response{
		StatusCode: statusCode,
		Header:     header,
	}
	resp := &smithyhttp.Response{Response: httpResp}

	return &smithy.OperationError{
		ServiceID:     "BedrockRuntime",
		OperationName: "ConverseStream",
		Err: &smithyhttp.ResponseError{
			Response: resp,
			Err: &smithy.GenericAPIError{
				Code:    "ThrottlingException",
				Message: "Rate exceeded",
			},
		},
	}
}

func TestWrapBedrockError(t *testing.T) {
	t.Parallel()

	t.Run("nil returns nil", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, wrapBedrockError(nil))
	})

	t.Run("non-AWS error passes through unchanged", func(t *testing.T) {
		t.Parallel()
		orig := errors.New("some network error")
		result := wrapBedrockError(orig)
		assert.Equal(t, orig, result)
		var se *modelerrors.StatusError
		assert.NotErrorAs(t, result, &se)
	})

	t.Run("429 without Retry-After wraps with zero RetryAfter", func(t *testing.T) {
		t.Parallel()
		awsErr := makeTestBedrockError(429, "")
		result := wrapBedrockError(awsErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, 429, se.StatusCode)
		assert.Equal(t, time.Duration(0), se.RetryAfter)
		// Original error still accessible
		assert.ErrorIs(t, result, awsErr)
	})

	t.Run("429 with Retry-After header sets RetryAfter", func(t *testing.T) {
		t.Parallel()
		awsErr := makeTestBedrockError(429, "20")
		result := wrapBedrockError(awsErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, 429, se.StatusCode)
		assert.Equal(t, 20*time.Second, se.RetryAfter)
	})

	t.Run("500 wraps with correct status code", func(t *testing.T) {
		t.Parallel()
		awsErr := makeTestBedrockError(500, "")
		result := wrapBedrockError(awsErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, 500, se.StatusCode)
		assert.Equal(t, time.Duration(0), se.RetryAfter)
	})

	t.Run("wrapped error is classified correctly by ClassifyModelError", func(t *testing.T) {
		t.Parallel()
		awsErr := makeTestBedrockError(429, "15")
		result := wrapBedrockError(awsErr)
		retryable, rateLimited, retryAfter := modelerrors.ClassifyModelError(result)
		assert.False(t, retryable)
		assert.True(t, rateLimited)
		assert.Equal(t, 15*time.Second, retryAfter)
	})

	t.Run("wrapped in fmt.Errorf still classified correctly", func(t *testing.T) {
		t.Parallel()
		awsErr := makeTestBedrockError(500, "")
		wrapped := fmt.Errorf("bedrock converse stream failed: %w", wrapBedrockError(awsErr))
		retryable, rateLimited, _ := modelerrors.ClassifyModelError(wrapped)
		assert.True(t, retryable)
		assert.False(t, rateLimited)
	})

	t.Run("in-band Bedrock exceptions", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name            string
			err             error
			wantStatus      int
			wantRetryable   bool
			wantRateLimited bool
		}{
			{
				name:            "ThrottlingException",
				err:             &types.ThrottlingException{Message: new("rate exceeded")},
				wantStatus:      http.StatusTooManyRequests,
				wantRetryable:   false,
				wantRateLimited: true,
			},
			{
				name:            "ServiceUnavailableException",
				err:             &types.ServiceUnavailableException{Message: new("service unavailable")},
				wantStatus:      http.StatusServiceUnavailable,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name:            "InternalServerException",
				err:             &types.InternalServerException{Message: new("internal error")},
				wantStatus:      http.StatusInternalServerError,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name:            "ModelTimeoutException",
				err:             &types.ModelTimeoutException{Message: new("model timed out")},
				wantStatus:      http.StatusRequestTimeout,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name: "ModelStreamErrorException with 429 OriginalStatusCode",
				err: &types.ModelStreamErrorException{
					Message:            new("rate limited"),
					OriginalStatusCode: new(int32(http.StatusTooManyRequests)),
				},
				wantStatus:      http.StatusTooManyRequests,
				wantRetryable:   false,
				wantRateLimited: true,
			},
			{
				name: "ModelStreamErrorException with 503 OriginalStatusCode",
				err: &types.ModelStreamErrorException{
					Message:            new("unavailable"),
					OriginalStatusCode: new(int32(http.StatusServiceUnavailable)),
				},
				wantStatus:      http.StatusServiceUnavailable,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name: "ModelStreamErrorException with 400 OriginalStatusCode",
				err: &types.ModelStreamErrorException{
					Message:            new("bad request"),
					OriginalStatusCode: new(int32(http.StatusBadRequest)),
				},
				wantStatus:      http.StatusBadRequest,
				wantRetryable:   false,
				wantRateLimited: false,
			},
			{
				name: "ModelStreamErrorException with < 400 OriginalStatusCode falls back to 500",
				err: &types.ModelStreamErrorException{
					Message:            new("stream failed"),
					OriginalStatusCode: new(int32(http.StatusOK)),
				},
				wantStatus:      http.StatusInternalServerError,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name: "ModelStreamErrorException without OriginalStatusCode falls back to 500",
				err: &types.ModelStreamErrorException{
					Message: new("stream failed"),
				},
				wantStatus:      http.StatusInternalServerError,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name: "ModelErrorException with 429 OriginalStatusCode",
				err: &types.ModelErrorException{
					Message:            new("rate limited"),
					OriginalStatusCode: new(int32(http.StatusTooManyRequests)),
				},
				wantStatus:      http.StatusTooManyRequests,
				wantRetryable:   false,
				wantRateLimited: true,
			},
			{
				name: "ModelErrorException with 503 OriginalStatusCode",
				err: &types.ModelErrorException{
					Message:            new("unavailable"),
					OriginalStatusCode: new(int32(http.StatusServiceUnavailable)),
				},
				wantStatus:      http.StatusServiceUnavailable,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name: "ModelErrorException with 400 OriginalStatusCode",
				err: &types.ModelErrorException{
					Message:            new("bad request"),
					OriginalStatusCode: new(int32(http.StatusBadRequest)),
				},
				wantStatus:      http.StatusBadRequest,
				wantRetryable:   false,
				wantRateLimited: false,
			},
			{
				name: "ModelErrorException with < 400 OriginalStatusCode falls back to 500",
				err: &types.ModelErrorException{
					Message:            new("model failed"),
					OriginalStatusCode: new(int32(http.StatusOK)),
				},
				wantStatus:      http.StatusInternalServerError,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name: "ModelErrorException without OriginalStatusCode falls back to 500",
				err: &types.ModelErrorException{
					Message: new("model failed"),
				},
				wantStatus:      http.StatusInternalServerError,
				wantRetryable:   true,
				wantRateLimited: false,
			},
			{
				name:            "ModelNotReadyException",
				err:             &types.ModelNotReadyException{Message: new("model not ready")},
				wantStatus:      http.StatusTooManyRequests,
				wantRetryable:   false,
				wantRateLimited: true,
			},
			{
				name:            "ValidationException",
				err:             &types.ValidationException{Message: new("invalid input")},
				wantStatus:      http.StatusBadRequest,
				wantRetryable:   false,
				wantRateLimited: false,
			},
			{
				name:            "AccessDeniedException",
				err:             &types.AccessDeniedException{Message: new("access denied")},
				wantStatus:      http.StatusForbidden,
				wantRetryable:   false,
				wantRateLimited: false,
			},
			{
				name:            "ResourceNotFoundException",
				err:             &types.ResourceNotFoundException{Message: new("not found")},
				wantStatus:      http.StatusNotFound,
				wantRetryable:   false,
				wantRateLimited: false,
			},
			{
				name:            "ServiceQuotaExceededException",
				err:             &types.ServiceQuotaExceededException{Message: new("quota exceeded")},
				wantStatus:      http.StatusBadRequest,
				wantRetryable:   false,
				wantRateLimited: false,
			},
			{
				name:            "ConflictException",
				err:             &types.ConflictException{Message: new("conflict")},
				wantStatus:      http.StatusBadRequest,
				wantRetryable:   false,
				wantRateLimited: false,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				result := wrapBedrockError(tc.err)
				var se *modelerrors.StatusError
				require.ErrorAs(t, result, &se)
				assert.Equal(t, tc.wantStatus, se.StatusCode)
				assert.Equal(t, time.Duration(0), se.RetryAfter)
				require.ErrorIs(t, result, tc.err)

				retryable, rateLimited, retryAfter := modelerrors.ClassifyModelError(result)
				assert.Equal(t, tc.wantRetryable, retryable)
				assert.Equal(t, tc.wantRateLimited, rateLimited)
				assert.Equal(t, time.Duration(0), retryAfter)
			})
		}
	})

	t.Run("HTTP 200 ResponseError wrapping Bedrock exception falls back to exception status", func(t *testing.T) {
		t.Parallel()
		header := http.Header{}
		header.Set("Retry-After", "12")
		orig := &types.ThrottlingException{Message: new("rate exceeded")}
		respErr := &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{
				Response: &http.Response{
					StatusCode: http.StatusOK,
					Header:     header,
				},
			},
			Err: orig,
		}

		result := wrapBedrockError(respErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, http.StatusTooManyRequests, se.StatusCode)
		assert.Equal(t, 12*time.Second, se.RetryAfter)
		require.ErrorIs(t, result, orig)
		require.ErrorIs(t, result, respErr)

		retryable, rateLimited, retryAfter := modelerrors.ClassifyModelError(result)
		assert.False(t, retryable)
		assert.True(t, rateLimited)
		assert.Equal(t, 12*time.Second, retryAfter)
	})

	t.Run("wrapped Bedrock exception in fmt.Errorf is unwrapped", func(t *testing.T) {
		t.Parallel()
		orig := &types.ServiceUnavailableException{Message: new("try again")}
		wrapped := fmt.Errorf("bedrock stream failed: %w", orig)

		result := wrapBedrockError(wrapped)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, http.StatusServiceUnavailable, se.StatusCode)
		require.ErrorIs(t, result, orig)

		retryable, rateLimited, _ := modelerrors.ClassifyModelError(result)
		assert.True(t, retryable)
		assert.False(t, rateLimited)
	})

	t.Run("in-band EventStream exception surfaced from streamAdapter.Recv", func(t *testing.T) {
		t.Parallel()
		orig := &types.ThrottlingException{Message: new("rate exceeded")}
		a := scriptedAdapter(orig, textDelta(0, "hi"))

		deltas, err := drain(t, a)
		require.Len(t, deltas, 1)
		assert.Equal(t, "hi", deltas[0].Content)

		var se *modelerrors.StatusError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, http.StatusTooManyRequests, se.StatusCode)
		require.ErrorIs(t, err, orig)

		retryable, rateLimited, retryAfter := modelerrors.ClassifyModelError(err)
		assert.False(t, retryable)
		assert.True(t, rateLimited)
		assert.Equal(t, time.Duration(0), retryAfter)
	})
}
