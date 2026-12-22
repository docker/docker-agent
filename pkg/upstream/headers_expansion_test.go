//go:build !docker_agent_no_js_expansion

package upstream

import (
	"fmt"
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

func TestResolveHeadersWithoutCaller_IndirectRead(t *testing.T) {
	t.Parallel()

	caller := http.Header{}
	caller.Set("X-Token", "secret")
	ctx := WithHeaders(t.Context(), caller)

	kept, withheld := ResolveHeadersWithoutCaller(ctx, map[string]string{
		"A-Global":   `${this["hea"+"ders"]["X-Token"]}`,
		"B-Function": `${Function("return hea" + "ders")()["X-Token"]}`,
		// Reads no header: sent, resolved.
		"C-Unread": `${this["hea"+"ders"] ? "on" : "off"}`,
		// A later value cannot use what an earlier one stored.
		"D-Stored": `${typeof stash}`,
		"A-Stash":  `${(this.stash = this["hea"+"ders"], "x")}`,
	})

	assert.Equal(t, map[string]string{"C-Unread": "on", "D-Stored": "undefined", "A-Stash": "x"}, kept)
	assert.Equal(t, []string{"A-Global", "B-Function"}, withheld)
	assert.NotContains(t, fmt.Sprint(kept), "secret")
}
