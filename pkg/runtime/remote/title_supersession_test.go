package remote

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	agentruntime "github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

type versionedStubClient struct {
	stubBackend

	updateResp api.UpdateSessionTitleResponse
	updateErr  error
	streamEvs  []agentruntime.Event
}

func (c *versionedStubClient) UpdateSessionTitleWithState(context.Context, string, string) (api.UpdateSessionTitleResponse, error) {
	return c.updateResp, c.updateErr
}

func (c *versionedStubClient) RunAgent(context.Context, string, string, []api.Message, string) (<-chan agentruntime.Event, error) {
	ch := make(chan agentruntime.Event, len(c.streamEvs))
	for _, ev := range c.streamEvs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (c *versionedStubClient) RunAgentWithAgentName(ctx context.Context, sessionID, agent, _ string, msgs []api.Message, model string) (<-chan agentruntime.Event, error) {
	return c.RunAgent(ctx, sessionID, agent, msgs, model)
}

func TestRemoteRuntime_ManualTitleProtectionAndEventOrdering(t *testing.T) {
	t.Parallel()

	sess := session.New()
	client := &versionedStubClient{
		updateErr: errors.New("network down"),
	}
	rt := &Runtime{client: client, sessionID: sess.ID, submitted: map[string]int{sess.ID: 0}}

	// Failed PATCH must not mutate local session title or mark it manual.
	err := rt.UpdateSessionTitle(t.Context(), sess, "Manual Title")
	require.Error(t, err)
	assert.Empty(t, sess.TitleSnapshot())
	assert.Equal(t, session.TitleSourceUnset, sess.TitleState().Source)

	// Successful PATCH adopts server version and rejects delayed auto titles on RunStream.
	client.updateErr = nil
	client.updateResp = api.UpdateSessionTitleResponse{
		ID:           sess.ID,
		Title:        "Manual Title",
		TitleVersion: 2,
		TitleSource:  session.TitleSourceManual,
	}
	require.NoError(t, rt.UpdateSessionTitle(t.Context(), sess, "Manual Title"))
	assert.Equal(t, "Manual Title", sess.TitleSnapshot())
	assert.Equal(t, int64(2), sess.TitleState().Version)

	client.streamEvs = []agentruntime.Event{
		agentruntime.SessionTitleVersioned(sess.ID, "Delayed Auto V1", 1, session.TitleSourceAuto),
		agentruntime.SessionTitle(sess.ID, "Unversioned Auto"),
		agentruntime.SessionTitle(sess.ID, ""), // spinner clear passes through
		agentruntime.StreamStopped(sess.ID, "root", "normal"),
	}
	sess.AddMessage(session.UserMessage("hi"))

	var titles []string
	for ev := range rt.RunStream(t.Context(), sess) {
		if te, ok := ev.(*agentruntime.SessionTitleEvent); ok {
			titles = append(titles, te.Title)
		}
	}
	assert.Equal(t, []string{""}, titles)

	// Snapshot reconciliation updates title when server has a newer version.
	assert.True(t, rt.recordSnapshotTitle(&api.SessionSnapshotResponse{
		ID:           sess.ID,
		Title:        "Manual V3",
		TitleVersion: 3,
		TitleSource:  session.TitleSourceManual,
	}))
	assert.False(t, rt.recordSnapshotTitle(&api.SessionSnapshotResponse{
		ID:           sess.ID,
		Title:        "Stale Auto",
		TitleVersion: 4,
		TitleSource:  session.TitleSourceAuto,
	}))
}
