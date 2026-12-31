package files

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
)

func TestPlaceData(t *testing.T) {
	mode := func(m ahptypes.ResourceWriteMode) *ahptypes.ResourceWriteMode { return &m }
	for _, tc := range []struct {
		mode     *ahptypes.ResourceWriteMode
		position int64
		want     string
	}{
		{nil, 0, "XY"},
		{mode(ahptypes.ResourceWriteModeTruncate), 2, "abXY"},
		{mode(ahptypes.ResourceWriteModeAppend), 0, "abcdXY"},
		{mode(ahptypes.ResourceWriteModeAppend), 1, "abcXYd"},
		{mode(ahptypes.ResourceWriteModeInsert), 1, "aXYbcd"},
	} {
		placed, err := placeData(strings.NewReader("abcd"), 4, []byte("XY"), tc.mode, tc.position)
		require.NoError(t, err)
		got, err := io.ReadAll(placed)
		require.NoError(t, err)
		assert.Equal(t, tc.want, string(got))
	}
	_, err := placeData(strings.NewReader("abcd"), 4, []byte("XY"), nil, 9)
	require.Error(t, err)
}

func TestResourceWrites(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t)
	dir := t.TempDir()
	at := func(name string) string { return wire.FileURI(filepath.Join(dir, name)) }
	call := func(method string, params any) error {
		return client.Request(t.Context(), method, params, nil)
	}
	write := func(name, data string, mutate func(*ahptypes.ResourceWriteParams)) error {
		p := ahptypes.ResourceWriteParams{Channel: ahptypes.RootResourceURI, Uri: at(name), Data: data, Encoding: ahptypes.ContentEncodingUtf8}
		if mutate != nil {
			mutate(&p)
		}
		return call("resourceWrite", p)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return string(data)
	}

	require.NoError(t, call("resourceMkdir", ahptypes.ResourceMkdirParams{Channel: ahptypes.RootResourceURI, Uri: at("a/b")}))
	require.NoError(t, write("a/b/f.txt", "hello", nil))
	assert.Equal(t, ahptypes.ErrorCodeAlreadyExists, ahptest.RPCCode(t, write("a/b/f.txt", "x", func(p *ahptypes.ResourceWriteParams) { p.CreateOnly = new(true) })))

	var resolved ahptypes.ResourceResolveResult
	require.NoError(t, client.Request(t.Context(), "resourceResolve", ahptypes.ResourceResolveParams{Channel: ahptypes.RootResourceURI, Uri: at("a/b/f.txt")}, &resolved))
	require.NoError(t, write("a/b/f.txt", " world", func(p *ahptypes.ResourceWriteParams) {
		p.Mode, p.IfMatch = new(ahptypes.ResourceWriteModeAppend), resolved.Etag
	}))
	assert.Equal(t, "hello world", read("a/b/f.txt"))
	assert.Equal(t, errorCodeConflict, ahptest.RPCCode(t, write("a/b/f.txt", "!", func(p *ahptypes.ResourceWriteParams) { p.IfMatch = resolved.Etag })))

	require.NoError(t, call("resourceCopy", ahptypes.ResourceCopyParams{Channel: ahptypes.RootResourceURI, Source: at("a"), Destination: at("c")}))
	assert.Equal(t, "hello world", read("c/b/f.txt"))
	assert.Equal(t, ahptypes.ErrorCodeAlreadyExists, ahptest.RPCCode(t, call("resourceMove", ahptypes.ResourceMoveParams{
		Channel: ahptypes.RootResourceURI, Source: at("a"), Destination: at("c"), FailIfExists: new(true),
	})))
	require.NoError(t, call("resourceMove", ahptypes.ResourceMoveParams{Channel: ahptypes.RootResourceURI, Source: at("c/b/f.txt"), Destination: at("g.txt")}))
	assert.Equal(t, "hello world", read("g.txt"))

	require.Error(t, call("resourceDelete", ahptypes.ResourceDeleteParams{Channel: ahptypes.RootResourceURI, Uri: at("a")}), "a non-empty folder needs recursive")
	require.NoError(t, call("resourceDelete", ahptypes.ResourceDeleteParams{Channel: ahptypes.RootResourceURI, Uri: at("a"), Recursive: new(true)}))
	assert.NoDirExists(t, filepath.Join(dir, "a"))
	assert.Equal(t, ahptypes.ErrorCodeNotFound, ahptest.RPCCode(t, call("resourceDelete", ahptypes.ResourceDeleteParams{Channel: ahptypes.RootResourceURI, Uri: at("a")})))
}

func TestWritesFollowWorkspaceTrust(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t, ahptypes.RootResourceURI)
	sub := client.AttachSubscription(ahptypes.RootResourceURI)
	trusted, untrusted := t.TempDir(), t.TempDir()
	require.True(t, ahptest.Accepted(t, client, sub, ahptypes.RootResourceURI, &ahptypes.RootConfigChangedAction{
		Type: ahptypes.ActionTypeRootConfigChanged,
		Config: map[string]json.RawMessage{
			trust.Key: json.RawMessage(`{"enabled":true,"trustedUris":["` + wire.FileURI(trusted) + `"]}`),
		},
	}))

	write := func(dir string) error {
		return client.Request(t.Context(), "resourceWrite", ahptypes.ResourceWriteParams{
			Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(filepath.Join(dir, "f")), Data: "x", Encoding: ahptypes.ContentEncodingUtf8,
		}, nil)
	}
	require.NoError(t, write(trusted))
	assert.Equal(t, ahptypes.ErrorCodePermissionDenied, ahptest.RPCCode(t, write(untrusted)))
	err := client.Request(t.Context(), "resourceRequest", ahptypes.ResourceRequestParams{Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(untrusted), Write: new(true)}, nil)
	assert.Equal(t, ahptypes.ErrorCodePermissionDenied, ahptest.RPCCode(t, err))
}

func TestResourceWatch(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t)
	dir := t.TempDir()
	excludes := json.RawMessage(`{"items":["**/ignored/**"]}`)

	var created ahptypes.CreateResourceWatchResult
	require.NoError(t, client.Request(t.Context(), "createResourceWatch", ahptypes.CreateResourceWatchParams{
		Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(dir), Recursive: new(true), Excludes: &excludes,
	}, &created))
	snap, sub, err := client.Subscribe(t.Context(), created.Channel)
	require.NoError(t, err)
	require.NotNil(t, snap.Snapshot.State.ResourceWatch)
	assert.True(t, snap.Snapshot.State.ResourceWatch.Recursive)

	require.NoError(t, os.Mkdir(filepath.Join(dir, "ignored"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	// The watch picks up the new directory before files land in it.
	waitForChange(t, sub, wire.FileURI(filepath.Join(dir, "sub")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored", "x"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "f.txt"), []byte("x"), 0o644))
	waitForChange(t, sub, wire.FileURI(filepath.Join(dir, "sub", "f.txt")))

	require.NoError(t, client.Unsubscribe(t.Context(), created.Channel))
	assert.Eventually(t, func() bool {
		released := false
		h.Server.Hub().Do(func(tx *protocol.Tx) { released = tx.Channel(created.Channel) == nil })
		return released
	}, ahptest.WaitTimeout, ahptest.Tick, "the last subscriber leaving releases the watch")
}

// waitForChange waits for a change of uri, failing on a change under ignored/.
func waitForChange(t *testing.T, sub *ahp.Subscription, uri string) {
	t.Helper()
	for {
		select {
		case ev := <-sub.Events():
			a, ok := ev.(ahp.SubscriptionEventAction)
			if !ok {
				continue
			}
			changed := a.Envelope.Action.Value.(*ahptypes.ResourceWatchChangedAction)
			var batch struct{ Items []ahptypes.ResourceChange }
			require.NoError(t, json.Unmarshal(changed.Changes, &batch))
			for _, c := range batch.Items {
				require.NotContains(t, c.Uri, "/ignored/")
				if c.Uri == uri {
					return
				}
			}
		case <-t.Context().Done():
			t.Fatalf("no change of %s", uri)
		}
	}
}

type stubWatchNote struct{ state *ahptypes.ChatState }

func newStubWatchNote(uri string) *stubWatchNote {
	return &stubWatchNote{state: &ahptypes.ChatState{Resource: uri, Title: uri, Turns: []ahptypes.Turn{}}}
}

func (n *stubWatchNote) Snapshot() ahptypes.SnapshotState {
	return ahptypes.SnapshotState{Chat: n.state}
}

func (n *stubWatchNote) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ApplyActionToChat(n.state, action)
}

func watchActionsContainURI(t *testing.T, actions []ahptypes.ActionEnvelope, wantURI string) bool {
	t.Helper()
	for _, env := range actions {
		changed, ok := env.Action.Value.(*ahptypes.ResourceWatchChangedAction)
		if !ok {
			continue
		}
		var batch struct{ Items []ahptypes.ResourceChange }
		require.NoError(t, json.Unmarshal(changed.Changes, &batch))
		for _, c := range batch.Items {
			if c.Uri == wantURI {
				return true
			}
		}
	}
	return false
}

func TestResourceWatchReconnectAfterUnrelatedChurn(t *testing.T) {
	for _, tc := range []struct {
		name             string
		churnCount       int
		churnURILen      int
		includeFreshSess bool
	}{
		{
			name:             "unrelated churn within retired budget replays fresh session and watch",
			churnCount:       50,
			churnURILen:      512,
			includeFreshSess: true,
		},
		{
			name:        "unrelated churn overflowing retired replays watch",
			churnCount:  200,
			churnURILen: 6 << 10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startHost(t)
			dir := t.TempDir()

			const freshSessionURI = "ahp-session:/fresh"
			longPrefix := "ahp-chat:/" + strings.Repeat("u", tc.churnURILen) + "/"
			h.Server.Hub().Do(func(tx *protocol.Tx) {
				for i := range tc.churnCount {
					uri := fmt.Sprintf("%s%d", longPrefix, i)
					require.NoError(t, tx.Add(uri, newStubWatchNote(uri)))
					tx.Remove(uri)
				}
				if tc.includeFreshSess {
					require.NoError(t, tx.Add(freshSessionURI, newStubWatchNote(freshSessionURI)))
				}
			})

			client1, _ := h.Connect(t)
			client2, _ := h.Connect(t)

			if tc.includeFreshSess {
				_, _, err := client1.Subscribe(t.Context(), freshSessionURI)
				require.NoError(t, err)
			}

			var created ahptypes.CreateResourceWatchResult
			require.NoError(t, client1.Request(t.Context(), "createResourceWatch", ahptypes.CreateResourceWatchParams{
				Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(dir),
			}, &created))

			snap1, _, err := client1.Subscribe(t.Context(), created.Channel)
			require.NoError(t, err)
			lastSeen := snap1.Snapshot.FromSeq

			// Second subscriber keeps the watch alive while client1 disconnects.
			_, sub2, err := client2.Subscribe(t.Context(), created.Channel)
			require.NoError(t, err)
			require.NoError(t, client1.Shutdown(t.Context()))

			// Trigger a file change while client1 is disconnected and wait until client2 sees it.
			changedPath := filepath.Join(dir, "missed.txt")
			changedURI := wire.FileURI(changedPath)
			require.NoError(t, os.WriteFile(changedPath, []byte("hello"), 0o644))
			waitForChange(t, sub2, changedURI)

			subs := []string{created.Channel}
			if tc.includeFreshSess {
				subs = append([]string{freshSessionURI}, subs...)
			}
			res, err := h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, lastSeen, subs)
			require.NoError(t, err)

			replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
			require.True(t, ok, "got %T", res.Value)
			assert.True(t, watchActionsContainURI(t, replay.Actions, changedURI), "missed file change must be in replay actions")
		})
	}
}
