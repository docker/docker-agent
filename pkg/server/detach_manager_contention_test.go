package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type gatedAttachedPostRuntime struct {
	fakeRuntime

	started chan struct{}
	output  chan runtime.Event
}

func (r *gatedAttachedPostRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	close(r.started)
	return r.output
}

type gatedColdConfig struct {
	config.Source

	entered chan struct{}
	release chan struct{}
}

func (s *gatedColdConfig) Read(ctx context.Context) ([]byte, error) {
	close(s.entered)
	select {
	case <-s.release:
		return nil, errors.New("sentinel ending blocked config read")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestAttachedPostEOFIndependentOfOtherColdSource(t *testing.T) {
	run := func(t *testing.T, detach bool) {
		t.Helper()
		ctx := t.Context()
		store := session.NewInMemorySessionStore()
		a, b := session.New(session.WithTitle("owner")), session.New()
		for _, s := range []*session.Session{a, b} {
			if err := store.AddSession(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		slow := &gatedColdConfig{config.NewBytesSource("slow.yaml", nil), make(chan struct{}), make(chan struct{})}
		sm := NewSessionManager(ctx, nil, store, 0, &config.RuntimeConfig{})
		sm.Sources = config.Sources{"slow.yaml": slow, "warm.yaml": config.NewBytesSource("warm.yaml", []byte(plainConfig))}
		sm.factory.newRuntime = func(context.Context, *team.Team, ...runtime.Opt) (runtime.Runtime, error) {
			return &closeTrackingRuntime{}, nil
		}
		rt := &gatedAttachedPostRuntime{started: make(chan struct{}), output: make(chan runtime.Event)}
		attachment := sm.AttachRuntime(ctx, a.ID, rt, a)
		srv := httptest.NewServer(NewWithManager(sm, "").e)
		var releaseA, releaseB sync.Once
		t.Cleanup(func() {
			releaseA.Do(func() { close(rt.output) })
			releaseB.Do(func() { close(slow.release) })
			srv.Close()
		})
		type result struct {
			status int
			err    error
		}
		doPost := func(id, agent string) <-chan result {
			out := make(chan result, 1)
			go func() {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/sessions/"+id+"/agent/"+agent, strings.NewReader("{\"messages\":[{\"content\":\"ping\"}]}"))
				if err != nil {
					out <- result{err: err}
					return
				}
				req.Header.Set("Content-Type", "application/json")
				resp, err := srv.Client().Do(req)
				if err != nil {
					out <- result{err: err}
					return
				}
				_, err = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				out <- result{resp.StatusCode, err}
			}()
			return out
		}
		aEOF := doPost(a.ID, "warm.yaml")
		select {
		case <-rt.started:
		case r := <-aEOF:
			t.Fatalf("first POST never reached runtime: %+v", r)
		case <-time.After(5 * time.Second):
			t.Fatal("first POST start timed out")
		}
		if detach {
			attachment.Detach()
		}
		bDone := doPost(b.ID, "slow.yaml")
		select {
		case <-slow.entered:
		case r := <-bDone:
			t.Fatalf("second POST never reached config source: %+v", r)
		case <-time.After(5 * time.Second):
			t.Fatal("second config read did not start")
		}
		releaseA.Do(func() { close(rt.output) })
		touch := time.Now()
		select {
		case r := <-aEOF:
			t.Logf("session A EOF after %v while B config read blocked; status=%d error=%v", time.Since(touch), r.status, r.err)
			if r.status != http.StatusOK || r.err != nil {
				t.Fatalf("first POST did not finish cleanly: %+v", r)
			}
		case <-time.After(5 * time.Second):
			releaseB.Do(func() { close(slow.release) })
			select {
			case r := <-aEOF:
				t.Fatalf("session A EOF arrived only after B config was released: A status=%d error=%v", r.status, r.err)
			case <-time.After(5 * time.Second):
				t.Fatal("session A still did not EOF after releasing B")
			}
		}
		select {
		case r := <-bDone:
			t.Fatalf("cold config finished before its gate was released: %+v", r)
		default:
		}
		if detach {
			if _, err := sm.GetSessionStatus(ctx, a.ID); err == nil {
				t.Fatal("idle detached runtime remains visible after EOF")
			}
			if sm.WaitSessionAttached(ctx, a.ID, time.Millisecond) {
				t.Fatal("idle detached runtime reported as attached")
			}
			if _, ok := sm.sessionQueueStatus(a.ID); ok {
				t.Fatal("idle detached runtime still exposes queue status")
			}
			if _, _, _, err := sm.AvailableSessionModels(ctx, a.ID); !errors.Is(err, ErrSessionNotRunning) {
				t.Fatalf("detached runtime should not expose a model catalog: %v", err)
			}
			snapshot, err := sm.GetSessionSnapshot(ctx, a.ID)
			if err != nil || snapshot.Agent != "" {
				t.Fatalf("detached snapshot must use the store, not the old runtime: %+v, %v", snapshot, err)
			}
			for _, status := range sm.GetActiveSessions() {
				if status.ID == a.ID {
					t.Fatal("idle detached runtime remains in the active list")
				}
			}
		}
		releaseB.Do(func() { close(slow.release) })
		budgetReceive(t, bDone, 5*time.Second, "cold config POST did not return after release")
		if detach {
			reopened := budgetReceive(t, doPost(a.ID, "warm.yaml"), 5*time.Second, "reopened session POST did not return")
			if reopened.status != http.StatusOK || reopened.err != nil {
				t.Fatalf("immediate reopened POST failed: %+v", reopened)
			}
			if err := sm.UpdateSessionTitle(ctx, a.ID, "reopened title"); err != nil {
				t.Fatalf("edit after detached EOF: %v", err)
			}
			saved, err := store.GetSession(ctx, a.ID)
			if err != nil || saved.TitleSnapshot() != "reopened title" {
				t.Fatalf("stored title wasn't updated: %v", err)
			}
		}
	}
	t.Run("attached-live", func(t *testing.T) { run(t, false) })
	t.Run("attached-detaches-before-EOF", func(t *testing.T) { run(t, true) })
}
