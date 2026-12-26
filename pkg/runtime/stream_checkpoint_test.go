package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type countingAnswerStore struct {
	session.Store

	writes int
}

func (s *countingAnswerStore) AddMessage(ctx context.Context, sessionID string, msg *session.Message) (int64, error) {
	if msg.Message.Role == chat.MessageRoleAssistant {
		s.writes++
	}
	return s.Store.AddMessage(ctx, sessionID, msg)
}

func (s *countingAnswerStore) UpdateMessage(ctx context.Context, sessionID string, messageID int64, msg *session.Message) error {
	if msg.Message.Role == chat.MessageRoleAssistant {
		s.writes++
	}
	return s.Store.UpdateMessage(ctx, sessionID, messageID, msg)
}

func TestRunStreamCoalescesAnswerWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chunks = 4096
		delta := strings.Repeat("x", 16)
		stream := newStreamBuilder()
		for range chunks {
			stream.AddContent(delta)
		}
		model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
			stream.AddStopWithUsage(10, 5).Build(),
		}}
		store := &countingAnswerStore{Store: session.NewInMemorySessionStore()}
		root := agent.New("root", "test", agent.WithModel(model))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store),
			WithModelStore(mockModelStore{}), WithSessionCompaction(false))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("prompt"), session.WithNonInteractive(true))
		requireNoErrorEvents(t, drainRunStream(t, rt, sess))

		assert.LessOrEqual(t, store.writes, 6, "initial row + checkpoints + finalized row")
		reloaded, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		msgs := reloaded.GetAllMessages()
		require.Len(t, msgs, 2)
		assert.Equal(t, strings.Repeat(delta, chunks), msgs[1].Message.Content)
		assert.Equal(t, chat.FinishReasonStop, msgs[1].Message.FinishReason)
		assert.Equal(t, prompt.Messages(sess, root), prompt.Messages(reloaded, root))
	})
}

type answerThenStall struct {
	*mockStream

	stalled *stalledStream
}

func (s *answerThenStall) Recv() (chat.MessageStreamResponse, error) {
	r, err := s.mockStream.Recv()
	if errors.Is(err, io.EOF) {
		return s.stalled.Recv()
	}
	return r, err
}

func (s *answerThenStall) Close() { s.stalled.Close() }

func TestHandleStreamCheckpointsQuietAnswerTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := session.NewInMemorySessionStore()
		r := &LocalRuntime{sessionStore: store}
		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))
		stream := &answerThenStall{
			mockStream: newStreamBuilder().AddContent("first").AddContent(" second").Build(),
			stalled:    newStalledStream(),
		}
		root := agent.New("root", "test")
		draft := r.newAnswerDraft(sess, root.Name())
		result := make(chan error, 1)
		const checkpointWait = 400 * time.Millisecond
		const idleTimeout = time.Second
		go func() {
			_, err := handleStream(ctx, nil, stream, root, nil, sess, EventSinkFunc(func(Event) {}), draft, idleTimeout)
			result <- err
		}()
		synctest.Wait()

		assertContent := func(want string) {
			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			msgs := reloaded.GetAllMessages()
			require.Len(t, msgs, 1)
			assert.Equal(t, want, msgs[0].Message.Content)
		}
		assertContent("first")
		synctest.Sleep(checkpointWait)
		assertContent("first second")

		synctest.Sleep(idleTimeout - checkpointWait)
		select {
		case err := <-result:
			require.ErrorIs(t, err, errStreamIdle)
		default:
			t.Fatal("checkpoint must not extend the provider idle timeout")
		}
	})
}

func TestHandleStreamFlushesPendingAnswerOnInterruption(t *testing.T) {
	for _, mode := range []string{"cancel", "error"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				store := session.NewInMemorySessionStore()
				r := &LocalRuntime{sessionStore: store}
				sess := session.New()
				require.NoError(t, store.AddSession(ctx, sess))
				built := newStreamBuilder().AddContent("first").AddContent(" second").Build()
				wantErr := errors.New("stream failed")
				var stream chat.MessageStream = &failingStream{mockStream: *built, err: wantErr}
				if mode == "cancel" {
					wantErr = context.Canceled
					stream = &answerThenStall{mockStream: built, stalled: newStalledStream()}
				}
				root := agent.New("root", "test")
				draft := r.newAnswerDraft(sess, root.Name())
				events := EventSinkFunc(func(e Event) {
					if choice, ok := e.(*AgentChoiceEvent); ok && choice.Content == " second" && mode == "cancel" {
						cancel()
					}
				})
				start := time.Now()
				_, err := handleStream(ctx, nil, stream, root, nil, sess, events, draft, testStreamIdleTimeout)
				require.ErrorIs(t, err, wantErr)
				assert.Equal(t, start, time.Now(), "teardown must flush without waiting for the timer")
				reloaded, err := store.GetSession(t.Context(), sess.ID)
				require.NoError(t, err)
				msgs := reloaded.GetAllMessages()
				require.Len(t, msgs, 1)
				assert.Equal(t, "first second", msgs[0].Message.Content)
			})
		})
	}
}

type checkpointTestStore struct {
	session.Store

	beforeAdd    func() error
	beforeUpdate func() error
}

func (s *checkpointTestStore) AddMessage(ctx context.Context, sessionID string, msg *session.Message) (int64, error) {
	if s.beforeAdd != nil {
		if err := s.beforeAdd(); err != nil {
			return 0, err
		}
	}
	return s.Store.AddMessage(ctx, sessionID, msg)
}

func (s *checkpointTestStore) UpdateMessage(ctx context.Context, sessionID string, messageID int64, msg *session.Message) error {
	if s.beforeUpdate != nil {
		if err := s.beforeUpdate(); err != nil {
			return err
		}
	}
	return s.Store.UpdateMessage(ctx, sessionID, messageID, msg)
}

func TestHandleStreamRetriesFailedAnswerCheckpoint(t *testing.T) {
	for _, mode := range []string{"quiet add", "quiet update", "cancel after failed update"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				var attempts atomic.Int32
				failFirst := func() error {
					if attempts.Add(1) == 1 {
						return errors.New("temporary store failure")
					}
					return nil
				}
				store := &checkpointTestStore{Store: session.NewInMemorySessionStore()}
				if mode == "quiet add" {
					store.beforeAdd = failFirst
				} else {
					store.beforeUpdate = failFirst
				}
				sess := session.New()
				require.NoError(t, store.AddSession(ctx, sess))
				r := &LocalRuntime{sessionStore: store}
				a := agent.New("root", "test")
				stream := &answerThenStall{
					mockStream: newStreamBuilder().AddContent("first").AddContent(" second").Build(),
					stalled:    newStalledStream(),
				}
				result := make(chan error, 1)
				go func() {
					_, err := handleStream(ctx, nil, stream, a, nil, sess, EventSinkFunc(func(Event) {}),
						r.newAnswerDraft(sess, a.Name()), testStreamIdleTimeout)
					result <- err
				}()
				synctest.Wait()
				const interval = 250 * time.Millisecond
				if mode != "quiet add" {
					synctest.Sleep(interval)
				}
				assert.EqualValues(t, 1, attempts.Load())
				if mode == "cancel after failed update" {
					cancel()
					require.ErrorIs(t, <-result, context.Canceled)
				} else {
					synctest.Sleep(interval - time.Nanosecond)
					assert.EqualValues(t, 1, attempts.Load(), "retry must wait after the store failure")
					synctest.Sleep(time.Nanosecond)
					synctest.Wait()
				}
				assert.EqualValues(t, 2, attempts.Load())
				saved, err := store.GetSession(t.Context(), sess.ID)
				require.NoError(t, err)
				msgs := saved.GetAllMessages()
				require.Len(t, msgs, 1)
				assert.Equal(t, "first second", msgs[0].Message.Content)
			})
		})
	}
}

type delayedAnswerChunk struct {
	*mockStream

	beforeFinal time.Duration
	closed      chan struct{}
	chunks      int
}

func (s *delayedAnswerChunk) Recv() (chat.MessageStreamResponse, error) {
	s.chunks++
	if s.chunks == 3 {
		timer := time.NewTimer(s.beforeFinal)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.closed:
			return chat.MessageStreamResponse{}, io.EOF
		}
	}
	return s.mockStream.Recv()
}

func (s *delayedAnswerChunk) Close() { close(s.closed) }

func TestHandleStreamExcludesCheckpointTimeFromIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const storeLatency = 600 * time.Millisecond
		store := &checkpointTestStore{
			Store: session.NewInMemorySessionStore(),
			beforeUpdate: func() error {
				synctest.Sleep(storeLatency)
				return nil
			},
		}
		r := &LocalRuntime{sessionStore: store}
		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))
		root := agent.New("root", "test")
		stream := &delayedAnswerChunk{
			mockStream: newStreamBuilder().AddContent("first").AddContent(" second").
				AddContent(" third").AddStopWithUsage(1, 1).Build(),
			beforeFinal: storeLatency + 300*time.Millisecond,
			closed:      make(chan struct{}),
		}
		result, err := handleStream(t.Context(), nil, stream, root, nil, sess, EventSinkFunc(func(Event) {}),
			r.newAnswerDraft(sess, root.Name()), 500*time.Millisecond)
		require.NoError(t, err)
		assert.Equal(t, "first second third", result.Content)
	})
}

func TestHandleStreamIdleTimeoutWinsDueCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		providerCtx, cancelStream := context.WithCancelCause(t.Context())
		defer cancelStream(nil)

		const storeLatency = 2 * answerCheckpointInterval
		start := time.Now()
		updates := 0
		stream := &delayedAnswerChunk{
			mockStream: newStreamBuilder().AddContent("first").AddContent(" second").
				AddStopWithUsage(1, 1).Build(),
			// The finish is delivered during the slow write, after the shared
			// deadline. The fake stream can deliver even after cancellation,
			// like a chunk already on its way from the provider.
			beforeFinal: 2 * answerCheckpointInterval,
			closed:      make(chan struct{}),
		}
		store := &checkpointTestStore{
			Store: session.NewInMemorySessionStore(),
			beforeUpdate: func() error {
				updates++
				assert.Equal(t, answerCheckpointInterval, time.Since(start))
				require.ErrorIs(t, context.Cause(providerCtx), errStreamIdle,
					"cancel the provider before persisting the pending answer")
				synctest.Sleep(storeLatency)
				synctest.Wait()
				assert.Equal(t, 3, stream.idx, "the late terminal chunk arrived during the write")
				return nil
			},
		}
		r := &LocalRuntime{sessionStore: store}
		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))
		root := agent.New("root", "test")
		result, err := handleStream(t.Context(), cancelStream, stream, root, nil, sess, EventSinkFunc(func(Event) {}),
			r.newAnswerDraft(sess, root.Name()), answerCheckpointInterval)
		require.ErrorIs(t, err, errStreamIdle)
		assert.True(t, result.ResponseStarted)
		assert.Equal(t, 1, updates, "the pending tail is flushed exactly once")

		saved, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		msgs := saved.GetAllMessages()
		require.Len(t, msgs, 1)
		assert.Equal(t, "first second", msgs[0].Message.Content)
	})
}
