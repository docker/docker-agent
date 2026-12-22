package streamcontent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStreamsCompleteOnlyWhenTheLastStreamStops(t *testing.T) {
	t.Parallel()
	var streams Streams
	stop := func(sessionID string) bool {
		t.Helper()
		finished, handle := streams.Stop(sessionID, "")
		assert.True(t, handle)
		return finished
	}
	streams.Start("root", "")
	streams.Start("root", "")
	streams.Start("child", "")
	assert.False(t, stop("root"), "a nested stream sharing the session keeps it live")
	assert.True(t, stop("child"))
	assert.True(t, stop("root"))
	assert.True(t, stop("unknown"), "a stray stop completes its session")

	streams.Start("root", "")
	streams.Reset()
	assert.True(t, stop("root"))
}
