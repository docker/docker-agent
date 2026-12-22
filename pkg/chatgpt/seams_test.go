package chatgpt

import (
	"context"
	"net"
)

// Test helpers swapping the package seams (issuer URL, callback bind address,
// callback listener, browser opener). Tests using them must not run in parallel.

func setAuthBaseURLForTests(url string) (restore func()) {
	old := authBaseURL
	authBaseURL = url
	return func() { authBaseURL = old }
}

func setCallbackAddrForTests(addr string) (restore func()) {
	old := callbackAddr
	callbackAddr = addr
	return func() { callbackAddr = old }
}

func setCallbackListenerForTests(listen func(ctx context.Context, network, addr string) (net.Listener, error)) (restore func()) {
	old := listenCallback
	listenCallback = listen
	return func() { listenCallback = old }
}

func setBrowserOpenerForTests(open func(ctx context.Context, url string) error) (restore func()) {
	old := openBrowser
	openBrowser = open
	return func() { openBrowser = old }
}

func setFileLockModeForTests(mode storeFileLockMode) (restore func()) {
	old := activeFileLockMode
	activeFileLockMode = mode
	return func() { activeFileLockMode = old }
}
