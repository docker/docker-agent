package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestServerHostPathConfigKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		server  string
		volumes []string
		want    []string
	}{
		{
			name:    "volume into filter",
			server:  "markitdown",
			volumes: []string{"{{markitdown.paths|volume|into}}"},
			want:    []string{"paths"},
		},
		{
			name:    "explicit source and target",
			server:  "aks",
			volumes: []string{"{{aks.azure_dir}}:/home/mcp/.azure", "{{aks.kubeconfig}}:/home/mcp/.kube/config"},
			want:    []string{"azure_dir", "kubeconfig"},
		},
		{
			name:    "nested key with mode",
			server:  "schemacrawler-ai",
			volumes: []string{"{{schemacrawler-ai.volume.host_share}}:/share:ro"},
			want:    []string{"volume.host_share"},
		},
		{
			name:    "target template is not a source",
			server:  "playwright-mcp-server",
			volumes: []string{"{{playwright-mcp-server.data}}:{{playwright-mcp-server.data}}"},
			want:    []string{"data"},
		},
		{
			name:    "named volumes and duplicates are skipped",
			server:  "okta",
			volumes: []string{"okta-keyring:/root/.local", "{{okta.log_path|volume|into}}", " {{okta.log_path}}:/logs"},
			want:    []string{"log_path"},
		},
		{
			name:    "other server and malformed templates are ignored",
			server:  "git",
			volumes: []string{"{{filesystem.paths|volume|into}}", "{{git.paths", "{{git.}}:/x", "/host:/container"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, Server{Volumes: tt.volumes}.HostPathConfigKeys(tt.server))
		})
	}
}
