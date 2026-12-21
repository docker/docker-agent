package files

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
)

func writeTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("héllo"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.bin"), []byte{0xff, 0x00, 0xfe}, 0o644))
	require.NoError(t, os.Symlink(filepath.Join(dir, "sub"), filepath.Join(dir, "link")))
	return dir
}

// startHost serves files under workspace trust.
func startHost(t *testing.T) *ahptest.Host {
	t.Helper()
	return ahptest.Serve(t, func(s *protocol.Server) {
		folders := trust.New(s.Hub())
		folders.Register(s)
		New(s.Hub(), folders).Register(s)
	})
}

func TestResourceList(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t)
	dir := writeTree(t)

	var result ahptypes.ResourceListResult
	require.NoError(t, client.Request(t.Context(), "resourceList", ahptypes.ResourceListParams{Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(dir)}, &result))
	assert.Equal(t, []ahptypes.DirectoryEntry{
		{Name: "a.bin", Type: "file"},
		{Name: "b.txt", Type: "file"},
		{Name: "link", Type: "directory"},
		{Name: "sub", Type: "directory"},
	}, result.Entries)

	err := client.Request(t.Context(), "resourceList", ahptypes.ResourceListParams{Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(filepath.Join(dir, "nope"))}, nil)
	assert.Equal(t, ahptypes.ErrorCodeNotFound, ahptest.RPCCode(t, err))
	err = client.Request(t.Context(), "resourceList", ahptypes.ResourceListParams{Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(filepath.Join(dir, "b.txt"))}, nil)
	require.Error(t, err)
}

func TestResourceResolve(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t)
	dir := writeTree(t)
	resolve := func(name string, follow bool) ahptypes.ResourceResolveResult {
		var result ahptypes.ResourceResolveResult
		require.NoError(t, client.Request(t.Context(), "resourceResolve", ahptypes.ResourceResolveParams{
			Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(filepath.Join(dir, name)), FollowSymlinks: &follow,
		}, &result))
		return result
	}

	file := resolve("b.txt", true)
	assert.Equal(t, ahptypes.ResourceTypeFile, file.Type)
	assert.Equal(t, int64(len("héllo")), *file.Size)

	target, err := filepath.EvalSymlinks(filepath.Join(dir, "sub"))
	require.NoError(t, err)
	followed := resolve("link", true)
	assert.Equal(t, ahptypes.ResourceTypeDirectory, followed.Type)
	assert.Equal(t, wire.FileURI(target), followed.Uri)
	assert.Equal(t, ahptypes.ResourceTypeSymlink, resolve("link", false).Type)

	err = client.Request(t.Context(), "resourceResolve", ahptypes.ResourceResolveParams{Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(filepath.Join(dir, "nope"))}, nil)
	assert.Equal(t, ahptypes.ErrorCodeNotFound, ahptest.RPCCode(t, err))
}

func TestResourceRead(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t)
	dir := writeTree(t)
	read := func(name string, p ahptypes.ResourceReadParams) ahptypes.ResourceReadResult {
		p.Channel, p.Uri = ahptypes.RootResourceURI, wire.FileURI(filepath.Join(dir, name))
		var result ahptypes.ResourceReadResult
		require.NoError(t, client.Request(t.Context(), "resourceRead", p, &result))
		return result
	}

	text := read("b.txt", ahptypes.ResourceReadParams{})
	assert.Equal(t, ahptypes.ContentEncodingUtf8, text.Encoding)
	assert.Equal(t, "héllo", text.Data)
	assert.Nil(t, text.Size)

	binary := read("a.bin", ahptypes.ResourceReadParams{})
	assert.Equal(t, ahptypes.ContentEncodingBase64, binary.Encoding)
	decoded, err := base64.StdEncoding.DecodeString(binary.Data)
	require.NoError(t, err)
	assert.Equal(t, []byte{0xff, 0x00, 0xfe}, decoded)

	// Bytes 0-1 end inside "é": the UTF-8 answer stops before it.
	partial := read("b.txt", ahptypes.ResourceReadParams{Length: new(int64(2))})
	assert.Equal(t, "h", partial.Data)
	assert.Equal(t, int64(len("héllo")), *partial.Size)
}

func TestResourceReadCapsLargeFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.txt")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", maxReadBytes+10)), 0o644))

	result, err := resourceRead(ahptypes.ResourceReadParams{Uri: wire.FileURI(path)})
	require.NoError(t, err)
	assert.Len(t, result.Data, maxReadBytes)
	assert.Equal(t, int64(maxReadBytes+10), *result.Size)
}

func TestResourceRequestGrantsAccessWithoutTrust(t *testing.T) {
	h := startHost(t)
	client, _ := h.Connect(t)
	dir := wire.FileURI(t.TempDir())

	require.NoError(t, client.Request(t.Context(), "resourceRequest", ahptypes.ResourceRequestParams{Channel: ahptypes.RootResourceURI, Uri: dir, Read: new(true)}, nil))
	require.NoError(t, client.Request(t.Context(), "resourceRequest", ahptypes.ResourceRequestParams{Channel: ahptypes.RootResourceURI, Uri: dir, Write: new(true)}, nil))
}
