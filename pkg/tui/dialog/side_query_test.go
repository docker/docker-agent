package dialog

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSideQueryDialog_DelayedTickSkipsToCurrentFrame(t *testing.T) {
	t.Parallel()

	now := time.Unix(1, 0)
	runner := func(ctx context.Context, _ string, _ func(string)) error {
		<-ctx.Done()
		return ctx.Err()
	}

	d := NewSideQueryDialog(t.Context(), "what is running?", runner, nil).(*sideQueryDialog)
	d.now = func() time.Time { return now }
	t.Cleanup(d.Close)

	require.NotNil(t, d.Init())
	require.True(t, d.running)
	require.Equal(t, 0, d.frame)

	// Simulate a busy UI loop: the first tick wakes Update 3.5 frames after start.
	now = now.Add(3*sideQueryFrameDuration + sideQueryFrameDuration/2)
	_, cmd := d.Update(sideQueryTickMsg{owner: d})
	require.NotNil(t, cmd)
	assert.Equal(t, 3, d.frame)

	// A subsequent tick at 5 frames advances straight to frame 5.
	now = now.Add(sideQueryFrameDuration + sideQueryFrameDuration/2)
	_, cmd = d.Update(sideQueryTickMsg{owner: d})
	require.NotNil(t, cmd)
	assert.Equal(t, 5, d.frame)
}
