package programresume

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSpecClearVector(t *testing.T) {
	assert.Equal(t, "\x1b]7577;pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93\x1b\\", Clear("dummy-token-replace-me", 74877, time.Unix(1795543200, 0)))
}

func TestReportValidation(t *testing.T) {
	token := "dummy-token-replace-me"
	now := time.Unix(1795543200, 0)
	dir := t.TempDir()
	executable := filepath.Join(dir, "docker-agent")
	assert.Contains(t, Report(token, 1, now, []string{executable, "run", "a;$(touch x)"}, dir), "argv="+base64.StdEncoding.EncodeToString([]byte(executable))+",cnVu,YTskKHRvdWNoIHgp:cwd="+base64.StdEncoding.EncodeToString([]byte(dir)))
	for _, tc := range []struct {
		token string
		pid   int
		argv  []string
		cwd   string
	}{
		{"bad", 1, []string{executable}, dir},
		{token, 0, []string{executable}, dir},
		{token, 1, []string{"./x"}, dir},
		{token, 1, []string{executable, "bad\nargument"}, dir},
		{token, 1, []string{executable}, "relative"},
		{token, 1, []string{executable, strings.Repeat("a", 2100)}, dir},
		{token, 1, []string{executable, string([]byte{0xff})}, dir},
	} {
		assert.Empty(t, Report(tc.token, tc.pid, now, tc.argv, tc.cwd))
	}
	assert.False(t, ValidToken(strings.Repeat("!", 22)))
	assert.False(t, ValidToken(strings.Repeat("a", 65)))
}
