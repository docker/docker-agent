package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func patchParamEncoder(dir string) error {
	return replaceOnce(
		filepath.Join(dir, "packages", "param", "encoder.go"),
		"func MarshalObject[T ParamStruct](f T, underlying any) ([]byte, error) {",
		"func MarshalObject(f ParamStruct, underlying any) ([]byte, error) {",
		"func MarshalWithExtras[T ParamStruct, R any](f T, underlying any, extras map[string]R) ([]byte, error) {",
		"func MarshalWithExtras[R any](f ParamStruct, underlying any, extras map[string]R) ([]byte, error) {",
		"func MarshalUnion[T ParamStruct](metadata T, variants ...any) ([]byte, error) {",
		"func MarshalUnion(metadata ParamStruct, variants ...any) ([]byte, error) {",
		"Type: typeFor[T](),",
		"Type: reflect.TypeOf(metadata),",
	)
}

func replaceOnce(path string, edits ...string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	src := string(data)
	for i := 0; i < len(edits); i += 2 {
		old, replacement := edits[i], edits[i+1]
		if strings.Count(src, old) != 1 {
			return fmt.Errorf("expected one %q in %s", old, path)
		}
		src = strings.Replace(src, old, replacement, 1)
	}
	return os.WriteFile(path, []byte(src), 0o600)
}
