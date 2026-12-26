package a2a

import (
	"context"
	"io"
	"net/http"
	"time"
)

// maxAnswerBytes bounds what one call can receive: an agent that keeps sending
// is never silent.
const maxAnswerBytes = 10 << 20

type limitTransport struct{ base http.RoundTripper }

func (t limitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxAnswerBytes)
	return resp, nil
}

// silenceTransport cancels a request when the agent sends nothing for timeout.
// Unlike [http.Client.Timeout], it does not limit an answer that keeps arriving.
type silenceTransport struct {
	base    http.RoundTripper
	timeout time.Duration // no limit when zero, as in [http.Client]
}

func (t *silenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.timeout <= 0 {
		return t.base.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(t.timeout, cancel)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	timer.Stop()
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &silenceBody{ReadCloser: resp.Body, cancel: cancel, timer: timer, timeout: t.timeout}
	return resp, nil
}

// silenceBody runs the timer only while a read waits for the agent.
type silenceBody struct {
	io.ReadCloser

	cancel  context.CancelFunc
	timer   *time.Timer
	timeout time.Duration
}

func (b *silenceBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.timeout)
	defer b.timer.Stop()
	return b.ReadCloser.Read(p)
}

func (b *silenceBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}
