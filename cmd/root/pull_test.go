package root

import (
	"bytes"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	testregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/protect"
)

// printAttestation reports the metadata a pull verified, and stays honest about
// a predicate it cannot read: the signature is valid either way.
func TestPrintAttestation(t *testing.T) {
	t.Parallel()

	data := []byte("version: \"2\"\n")
	stmt, err := protect.NewStatement("gtardif/myagent:v1", data, time.Date(2026, 9, 11, 8, 30, 0, 0, time.UTC))
	require.NoError(t, err)

	var buf bytes.Buffer
	printAttestation(cli.NewPrinter(&buf), stmt)
	out := buf.String()
	assert.Contains(t, out, "image:   index.docker.io/gtardif/myagent:v1")
	assert.Contains(t, out, "digest:  sha256:"+protect.SubjectDigest(data)["sha256"])
	assert.Contains(t, out, "created: 2026-09-11T08:30:00Z")

	// Nothing signed (symmetric encrypt-only artifact): nothing to print.
	buf.Reset()
	printAttestation(cli.NewPrinter(&buf), protect.Statement{})
	assert.Empty(t, buf.String())

	// An unknown predicate type is surfaced, not hidden behind blank metadata.
	unknown := stmt
	unknown.PredicateType = "https://docker.com/docker-agent/share/publication/v99"
	unknown.PredicateUnderstood = false
	buf.Reset()
	printAttestation(cli.NewPrinter(&buf), unknown)
	out = buf.String()
	assert.Contains(t, out, "image:   index.docker.io/gtardif/myagent:v1")
	assert.Contains(t, out, "not understood")
	assert.NotContains(t, out, "created:")

	// Unknown predicate fields of a known predicate type are shown, sorted, so
	// metadata added by a newer publisher is not silently swallowed.
	extended := stmt
	extended.Predicate.Unknown = map[string]string{"zeta": `"z"`, "builder": `"docker-agent/9.9.9"`}
	buf.Reset()
	printAttestation(cli.NewPrinter(&buf), extended)
	out = buf.String()
	assert.Less(t, strings.Index(out, "builder"), strings.Index(out, "zeta"))
	assert.Contains(t, out, `builder: "docker-agent/9.9.9"`)
}

func TestPull_File(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })
	t.Chdir(t.TempDir())
	server := httptest.NewServer(testregistry.New(testregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	registry := strings.TrimPrefix(server.URL, "http://")
	tagged, untagged := registry+"/myorg/agent:v1", registry+"/myorg/agent_v1"
	filePrefix := strings.ReplaceAll(registry, ":", "@") + "_myorg_agent"

	publish := func(ref, yaml string) {
		img, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte(yaml), types.OCIUncompressedLayer))
		require.NoError(t, err)
		img = mutate.Annotations(img, map[string]string{"io.docker.agent.version": "test"}).(v1.Image)
		require.NoError(t, crane.Push(img, ref, crane.Insecure))
	}
	pull := func(args ...string) error {
		cmd := newPullCmd()
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return cmd.ExecuteContext(t.Context())
	}
	requireFile := func(suffix, want string) {
		t.Helper()
		got, err := os.ReadFile(filePrefix + suffix)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}

	// A file that no pull wrote is kept, even an empty one.
	publish(tagged, "tagged")
	require.NoError(t, os.WriteFile(filePrefix+"@v1.yaml", nil, 0o600))
	require.ErrorContains(t, pull(tagged), "--force")
	require.NoError(t, os.Remove(filePrefix+"@v1.yaml"))

	// References that differ only by ":" and "_" get their own file.
	publish(untagged, "untagged")
	require.NoError(t, pull(tagged))
	require.NoError(t, pull(untagged))

	// An unedited file follows the published version.
	publish(tagged, "tagged, newer")
	require.NoError(t, pull(tagged))
	requireFile("@v1.yaml", "tagged, newer")
	requireFile("_v1.yaml", "untagged")

	// Also when the last pull was made in another directory, or this one is reached by a link.
	publish(tagged, "tagged, newer still")
	dir, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(t.TempDir())
	require.NoError(t, pull(tagged))
	link := filepath.Join(t.TempDir(), "link")
	if os.Symlink(dir, link) != nil {
		link = dir // Windows can refuse to create links
	}
	t.Chdir(link)
	require.NoError(t, pull(tagged))
	requireFile("@v1.yaml", "tagged, newer still")

	// An edited one is kept, also at the second try, unless forced.
	require.NoError(t, os.WriteFile(filePrefix+"@v1.yaml", []byte("edited"), 0o600))
	publish(untagged, "edited") // the edits are published, but as another agent
	require.NoError(t, pull(untagged))
	publish(tagged, "tagged, newest")
	for range 2 {
		require.ErrorContains(t, pull(tagged), "--force")
		requireFile("@v1.yaml", "edited")
	}
	require.NoError(t, pull(tagged, "--force"))
	requireFile("@v1.yaml", "tagged, newest")

	// A link never sends the file elsewhere.
	target := filepath.Join(t.TempDir(), "elsewhere.yaml")
	require.NoError(t, os.Remove(filePrefix+"@v1.yaml"))
	if os.Symlink(target, filePrefix+"@v1.yaml") == nil {
		require.ErrorContains(t, pull(tagged), "not a regular file")
		require.ErrorContains(t, pull(tagged, "--force"), "not a regular file")
		require.NoFileExists(t, target)
	}
}
