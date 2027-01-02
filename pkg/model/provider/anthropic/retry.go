package anthropic

import (
	"io"
	"sync"

	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
)

// retryableStream wraps an ssestream.Stream and adds a single-retry mechanism
// for context length errors. Both the standard and Beta stream adapters embed
// this to share the retry logic.
type retryableStream[T any] struct {
	mu     sync.Mutex
	stream *ssestream.Stream[T]
	closed bool
	// retryFn, when non-nil, is called once on a context-length error.
	// It should return a new stream to use, or nil to skip retrying.
	retryFn func() *ssestream.Stream[T]
	retried bool
	// failure, when set, ends the stream after the current chunk.
	failure error
}

// next moves the stream forward. If the stream is exhausted it returns
// (false, io.EOF). If it encounters an error it attempts a single retry when
// the error is a context-length error and a retryFn is configured.
// On success it returns (true, nil).
func (r *retryableStream[T]) next() (bool, error) {
	if r.isClosed() {
		return false, io.EOF
	}
	if r.failure != nil {
		return false, r.failure
	}
	if r.stream.Next() {
		return true, nil
	}
	if r.isClosed() {
		return false, io.EOF
	}

	err := r.stream.Err()
	if err != nil && !r.retried && r.retryFn != nil && isContextLengthError(err) {
		r.retried = true
		if newStream := r.retryFn(); newStream != nil {
			if !r.replace(newStream) {
				return false, io.EOF
			}
			ok, err := r.next()
			if !ok && err != nil {
				r.close() // Clean up on retry failure
			}
			return ok, err
		}
	}
	if err != nil {
		return false, err
	}
	return false, io.EOF
}

// replace publishes the retry unless Close won while retryFn was running.
func (r *retryableStream[T]) replace(stream *ssestream.Stream[T]) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		stream.Close()
		return false
	}
	r.stream.Close()
	r.stream = stream
	return true
}

func (r *retryableStream[T]) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *retryableStream[T]) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		r.stream.Close()
	}
}
