package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func patchOpenAIDecoder(dir string) error {
	patches := []struct {
		name  string
		edits []string
	}{
		{"decoder.go", []string{
			"unionRegistry[t.Elem()]", "lookupUnion(t.Elem())",
			"unionRegistry[itemType]", "lookupUnion(itemType)",
			"unionRegistry[t]", "lookupUnion(t)",
			"_, ok := unionVariants[t]; !ok", "!isUnionVariant(t)",
			"validationRegistry[t]", "lookupValidators(t)",
		}},
		{"union.go", []string{
			"unionEntry, discriminated := unionRegistry[t]", "unionEntry, discriminated := lookupUnion(t)",
			"unionEntry, ok := unionRegistry[t]", "unionEntry, ok := lookupUnion(t)",
		}},
		{"enum.go", []string{
			openAIRegisterValidator, openAINewValidator,
			"validationRegistry[parentType] = append(validationRegistry[parentType], newEntry)", "return newEntry",
		}},
	}
	for _, patch := range patches {
		path := filepath.Join(dir, patch.name)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(data)
		for i := 0; i < len(patch.edits); i += 2 {
			old, replacement := patch.edits[i], patch.edits[i+1]
			if strings.Count(src, old) != 1 {
				return fmt.Errorf("expected one %q in OpenAI %s", old, patch.name)
			}
			src = strings.Replace(src, old, replacement, 1)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "wasmsmall_registry.go"), []byte(openAILazyRegistry), 0o600); err != nil {
		return err
	}
	test := strings.ReplaceAll(openAILazyRegistryTest, "'", "`")
	return os.WriteFile(filepath.Join(dir, "wasmsmall_registry_test.go"), []byte(test), 0o600)
}

const openAIRegisterValidator = `func RegisterFieldValidator[T any, V string | bool | int | float64](fieldName string, values ...V) {
	var t T
	parentType := reflect.TypeOf(t)

	if _, ok := validationRegistry[parentType]; !ok {
		validationRegistry[parentType] = []validationEntry{}
	}`

const openAINewValidator = `func RegisterFieldValidator[T any, V string | bool | int | float64](fieldName string, values ...V) {
	parentType := reflect.TypeFor[T]()
	validationRegistry[parentType] = append(validationRegistry[parentType], NewFieldValidator[T](fieldName, values...))
}

type FieldValidator = validationEntry

func NewFieldValidator[T any, V string | bool | int | float64](fieldName string, values ...V) FieldValidator {
	return newFieldValidator(reflect.TypeFor[T](), fieldName, values...)
}

func newFieldValidator[V string | bool | int | float64](parentType reflect.Type, fieldName string, values ...V) FieldValidator {`

const openAILazyRegistry = `package apijson

import "reflect"

type lazyUnion interface {
	APIJSONUnion() (string, []UnionVariant)
}

type lazyUnionVariant interface {
	APIJSONUnionVariant()
}

type lazyValidators interface {
	APIJSONValidators() []FieldValidator
}

func lookupUnion(t reflect.Type) (unionEntry, bool) {
	if entry, ok := unionRegistry[t]; ok {
		return entry, true
	}
	if metadata, ok := reflect.Zero(reflect.PointerTo(t)).Interface().(lazyUnion); ok {
		key, variants := metadata.APIJSONUnion()
		return unionEntry{discriminatorKey: key, variants: variants}, true
	}
	return unionEntry{}, false
}

func isUnionVariant(t reflect.Type) bool {
	_, registered := unionVariants[t]
	return registered || reflect.PointerTo(t).Implements(reflect.TypeFor[lazyUnionVariant]())
}

func lookupValidators(t reflect.Type) []validationEntry {
	if metadata, ok := reflect.Zero(reflect.PointerTo(t)).Interface().(lazyValidators); ok {
		return metadata.APIJSONValidators()
	}
	return validationRegistry[t]
}
`

// The SDK's decoder tests only register eagerly. Single quotes stand for backquotes.
const openAILazyRegistryTest = `package apijson

import (
	"testing"

	"github.com/openai/openai-go/v3/packages/param"
)

type lazyTestUnion struct {
	OfPlain *lazyTestPlain 'json:",omitzero,inline"'
	OfEnum  *lazyTestEnum  'json:",omitzero,inline"'
	param.APIUnion
}

func (*lazyTestUnion) APIJSONUnion() (string, []UnionVariant) {
	return "type", []UnionVariant{
		Discriminator[lazyTestPlain]("plain"),
		Discriminator[lazyTestEnum]("enum"),
	}
}

type lazyTestPlain struct {
	Type string 'json:"type"'
}

type lazyTestEnum struct {
	Type string 'json:"type"'
	Mode string 'json:"mode"'
}

func (r *lazyTestEnum) UnmarshalJSON(data []byte) error { return UnmarshalRoot(data, r) }

func (*lazyTestEnum) APIJSONUnionVariant() {}

func (*lazyTestEnum) APIJSONValidators() []FieldValidator {
	return []FieldValidator{NewFieldValidator[lazyTestEnum]("mode", "fast")}
}

// Without the lazy union, the first variant wins. Without the lazy validators
// or the variant marker, an unknown mode still counts as an exact match.
func TestLazyMetadata(t *testing.T) {
	var union lazyTestUnion
	if _, err := new(decoderBuilder).unmarshalWithExactness([]byte('{"type":"enum"}'), &union); err != nil || union.OfEnum == nil {
		t.Errorf("union: enum variant %t, error %v", union.OfEnum != nil, err)
	}
	var holder struct {
		Enum lazyTestEnum 'json:"enum"'
	}
	for raw, want := range map[string]exactness{
		'{"enum":{"mode":"fast"}}': exact,
		'{"enum":{"mode":"slow"}}': loose,
	} {
		if got, err := new(decoderBuilder).unmarshalWithExactness([]byte(raw), &holder); err != nil || got != want {
			t.Errorf("%s: exactness %d, error %v", raw, got, err)
		}
	}
}
`
