//go:build !docker_agent_no_js_expansion

package upstream

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The computed-name example of the AG-UI docs.
func TestResolveHeaders_ComputedName(t *testing.T) {
	t.Parallel()

	upstream := http.Header{}
	upstream.Set("X-Token", "secret")

	got := ResolveHeaders(WithHeaders(t.Context(), upstream), map[string]string{"Authorization": "Bearer ${headers['X-' + 'Token']}"})
	assert.Equal(t, map[string]string{"Authorization": "Bearer secret"}, got)
}
