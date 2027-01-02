package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPatchParamEncoder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "packages", "param", "encoder.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	const src = `package param

func MarshalObject[T ParamStruct](f T, underlying any) ([]byte, error) {
	return MarshalWithExtras(f, underlying, f.extraFields())
}

func MarshalWithExtras[T ParamStruct, R any](f T, underlying any, extras map[string]R) ([]byte, error) {
	return nil, nil
}

func MarshalUnion[T ParamStruct](metadata T, variants ...any) ([]byte, error) {
	return nil, &json.MarshalerError{
		Type: typeFor[T](),
	}
}
`
	require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
	require.NoError(t, patchParamEncoder(dir))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `package param

func MarshalObject(f ParamStruct, underlying any) ([]byte, error) {
	return MarshalWithExtras(f, underlying, f.extraFields())
}

func MarshalWithExtras[R any](f ParamStruct, underlying any, extras map[string]R) ([]byte, error) {
	return nil, nil
}

func MarshalUnion(metadata ParamStruct, variants ...any) ([]byte, error) {
	return nil, &json.MarshalerError{
		Type: reflect.TypeOf(metadata),
	}
}
`, string(got))
}

func TestPatchParamEncoderRejectsUnexpectedSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "packages", "param", "encoder.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte("package param\n"), 0o600))

	err := patchParamEncoder(dir)
	require.ErrorContains(t, err, "MarshalObject[T ParamStruct]")
}

func TestPatchOpenAIConstants(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "shared", "constant", "constants.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	const src = `package constant

` + openAIMarshalString + "\n"
	require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
	require.NoError(t, patchOpenAIConstants(dir))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "package constant\n\n"+openAIMarshalStringShared+"\n", string(got))
}

func TestPatchOpenAIConstantsRejectsUnexpectedSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "shared", "constant", "constants.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte("package constant\n"), 0o600))

	err := patchOpenAIConstants(dir)
	require.ErrorContains(t, err, "marshalString[T ~string, PT constant[T]]")
}
