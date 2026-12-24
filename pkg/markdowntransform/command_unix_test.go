//go:build unix

package markdowntransform

import (
	"errors"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandKillsDescendantsWhenItExitsOnItsOwn(t *testing.T) {
	t.Parallel()
	cmd, err := startCommand(t.Context(), Config{Command: "sleep 30 & echo $!"})
	require.NoError(t, err)
	defer cmd.Close()

	line, ok := <-cmd.lines
	require.True(t, ok)
	child, err := strconv.Atoi(string(line))
	require.NoError(t, err)
	for range cmd.lines {
	}

	assert.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
	}, 5*time.Second, 10*time.Millisecond, "descendants are killed when the transformer exits, before shutdown")
}
