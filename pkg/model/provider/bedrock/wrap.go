package bedrock

import (
	"errors"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/docker/docker-agent/pkg/modelerrors"
)

// wrapBedrockError wraps an AWS Bedrock SDK error in a *modelerrors.StatusError
// to carry HTTP status code metadata for the retry loop.
// Transport-level errors expose HTTP status via *smithyhttp.ResponseError;
// in-band ConverseStream EventStream exceptions arrive after HTTP 200 without
// a >= 400 HTTP status and are mapped by exception type.
// Non-AWS errors (e.g., io.EOF, network errors) pass through unchanged.
func wrapBedrockError(err error) error {
	if err == nil {
		return nil
	}

	var statusCode int
	var httpResp *http.Response
	if respErr, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
		statusCode = respErr.HTTPStatusCode()
		if respErr.HTTPResponse() != nil {
			httpResp = respErr.HTTPResponse().Response
		}
	}

	if statusCode < 400 {
		statusCode = statusCodeForBedrockException(err)
	}

	return modelerrors.WrapHTTPError(statusCode, httpResp, err)
}

func statusCodeForBedrockException(err error) int {
	switch {
	case isErrorType[*types.ThrottlingException](err):
		return http.StatusTooManyRequests
	case isErrorType[*types.ServiceUnavailableException](err):
		return http.StatusServiceUnavailable
	case isErrorType[*types.InternalServerException](err):
		return http.StatusInternalServerError
	case isErrorType[*types.ModelTimeoutException](err):
		return http.StatusRequestTimeout
	case isErrorType[*types.ModelNotReadyException](err):
		return http.StatusTooManyRequests
	case isErrorType[*types.ValidationException](err),
		isErrorType[*types.ServiceQuotaExceededException](err),
		isErrorType[*types.ConflictException](err):
		return http.StatusBadRequest
	case isErrorType[*types.AccessDeniedException](err):
		return http.StatusForbidden
	case isErrorType[*types.ResourceNotFoundException](err):
		return http.StatusNotFound
	}

	if e, ok := errors.AsType[*types.ModelStreamErrorException](err); ok {
		return statusCodeFromOriginal(e.OriginalStatusCode)
	}
	if e, ok := errors.AsType[*types.ModelErrorException](err); ok {
		return statusCodeFromOriginal(e.OriginalStatusCode)
	}
	return 0
}

func isErrorType[T error](err error) bool {
	_, ok := errors.AsType[T](err)
	return ok
}

func statusCodeFromOriginal(code *int32) int {
	if code != nil && *code >= 400 {
		return int(*code)
	}
	return http.StatusInternalServerError
}
