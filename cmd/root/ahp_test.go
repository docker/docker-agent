package root

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAHPRejectsUnauthenticatedNonLoopbackBind(t *testing.T) {
	t.Parallel()

	cmd := newAHPCmd()
	cmd.SetArgs([]string{"agent.yaml", "--listen", "0.0.0.0:8085"})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "require --auth-token or --insecure-no-auth")
}

func TestAHPRejectsInvalidSafety(t *testing.T) {
	t.Parallel()

	cmd := newAHPCmd()
	cmd.SetArgs([]string{"agent.yaml", "--safety", "reckless"})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --safety value")
}
