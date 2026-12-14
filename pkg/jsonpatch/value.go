// Package jsonpatch applies RFC 6902 JSON Patch documents with strict
// semantics to JSON values that keep their key order and the exact text of
// their numbers.
package jsonpatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
)

// A value is nil, bool, json.Number, string, *Array or *Object.

// Object is a JSON object that keeps the order of its keys.
type Object struct {
	keys []string
	vals map[string]any
}

// Array is a JSON array, held by pointer so it can grow in place.
type Array struct {
	items []any
}

// Get returns the value of key.
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// set keeps the position of an existing key, as a JavaScript object does.
func (o *Object) set(key string, v any) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

func (o *Object) remove(key string) {
	delete(o.vals, key)
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == key })
}

// Decode reads one JSON value. A duplicate key keeps its first position and
// its last value, as JSON.parse does.
func Decode(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

// decodeValue reads the value of the next token. Token reads ahead with the
// decoder's scanner, which refuses nesting deeper than 10000 (TestDecode).
func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := &Object{vals: make(map[string]any)}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				o.set(keyTok.(string), v)
			}
			_, err := dec.Token()
			return o, err
		case '[':
			a := &Array{items: []any{}}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				a.items = append(a.items, v)
			}
			_, err := dec.Token()
			return a, err
		}
		return nil, fmt.Errorf("unexpected %q", t)
	default:
		return t, nil
	}
}

// Encode writes v as compact JSON: keys in order, numbers as they came,
// no HTML escaping.
func Encode(v any) []byte {
	var buf bytes.Buffer
	encodeValue(&buf, v)
	return buf.Bytes()
}

// Size returns the length of Encode(v), without building the encoding.
func Size(v any) int {
	var c counter
	encodeValue(&c, v)
	return int(c)
}

type writer interface {
	io.Writer
	io.ByteWriter
	io.StringWriter
}

// counter is a writer that only counts bytes.
type counter int

func (c *counter) Write(p []byte) (int, error) {
	*c += counter(len(p))
	return len(p), nil
}

func (c *counter) WriteByte(byte) error {
	*c++
	return nil
}

func (c *counter) WriteString(s string) (int, error) {
	*c += counter(len(s))
	return len(s), nil
}

func encodeValue(w writer, v any) {
	switch t := v.(type) {
	case nil:
		_, _ = w.WriteString("null")
	case bool:
		_, _ = w.WriteString(strconv.FormatBool(t))
	case json.Number:
		_, _ = w.WriteString(string(t))
	case string:
		encodeString(w, t)
	case *Array:
		_ = w.WriteByte('[')
		for i, item := range t.items {
			if i > 0 {
				_ = w.WriteByte(',')
			}
			encodeValue(w, item)
		}
		_ = w.WriteByte(']')
	case *Object:
		_ = w.WriteByte('{')
		for i, key := range t.keys {
			if i > 0 {
				_ = w.WriteByte(',')
			}
			encodeString(w, key)
			_ = w.WriteByte(':')
			encodeValue(w, t.vals[key])
		}
		_ = w.WriteByte('}')
	default:
		panic(fmt.Sprintf("jsonpatch: unexpected value type %T", v))
	}
}

func encodeString(w writer, s string) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	// Encode ends with a newline.
	_, _ = w.Write(buf.Bytes()[:buf.Len()-1])
}

func stringSize(s string) int {
	var c counter
	encodeString(&c, s)
	return int(c)
}

// Clone returns a deep copy of v.
func Clone(v any) any {
	switch t := v.(type) {
	case *Array:
		items := make([]any, len(t.items))
		for i, item := range t.items {
			items[i] = Clone(item)
		}
		return &Array{items: items}
	case *Object:
		o := &Object{keys: slices.Clone(t.keys), vals: make(map[string]any, len(t.vals))}
		for k, item := range t.vals {
			o.vals[k] = Clone(item)
		}
		return o
	}
	return v
}

// IsEmpty reports whether v carries no data: null, {}, [] or "".
func IsEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case *Object:
		return len(t.keys) == 0
	case *Array:
		return len(t.items) == 0
	case string:
		return t == ""
	}
	return false
}

// NewObject returns an empty object.
func NewObject() *Object {
	return &Object{vals: make(map[string]any)}
}

// Equal compares as JavaScript's fast-deep-equal does on parsed JSON:
// numbers as float64, objects whatever their key order.
func Equal(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		return ok && toFloat(x) == toFloat(y)
	case *Array:
		y, ok := b.(*Array)
		if !ok || len(x.items) != len(y.items) {
			return false
		}
		for i := range x.items {
			if !Equal(x.items[i], y.items[i]) {
				return false
			}
		}
		return true
	case *Object:
		y, ok := b.(*Object)
		if !ok || len(x.vals) != len(y.vals) {
			return false
		}
		for k, v := range x.vals {
			w, ok := y.vals[k]
			if !ok || !Equal(v, w) {
				return false
			}
		}
		return true
	}
	return false
}

// toFloat parses as JSON.parse does: out of range is ±Inf.
func toFloat(n json.Number) float64 {
	f, _ := strconv.ParseFloat(string(n), 64)
	return f
}
