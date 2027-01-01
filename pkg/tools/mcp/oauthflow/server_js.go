package oauthflow

import (
	"context"
	"errors"
	"net"
)

var errLoopbackCallbackUnsupported = errors.New("OAuth loopback callback server is not supported in browser builds")

// RequestAuthorizationCode is unsupported in js/wasm builds where a loopback
// TCP callback listener cannot be bound.
func RequestAuthorizationCode(context.Context, int, PrepareAuthorization) (string, string, error) {
	return "", "", errLoopbackCallbackUnsupported
}

// RequestAuthorizationCodeOnListenerForTesting is unsupported in js/wasm builds.
func RequestAuthorizationCodeOnListenerForTesting(_ context.Context, listener net.Listener, _ PrepareAuthorization) (string, string, error) {
	if listener != nil {
		_ = listener.Close()
	}
	return "", "", errLoopbackCallbackUnsupported
}
