package jsonpatch

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Operation is one validated RFC 6902 operation. Members the RFC does not
// define are dropped.
type Operation struct {
	Op   string
	Path string
	From string
	// Value is set for add, replace and test; it may be nil (null).
	Value any
}

var errMissing = errors.New("the path does not exist")

// Error is an operation that did not apply. Its message names the operation
// and an RFC 6902 reason, never a value.
type Error struct {
	Index  int
	Op     string
	Reason string
}

func (e *Error) Error() string {
	return fmt.Sprintf("operation %d (%s): %s", e.Index, e.Op, e.Reason)
}

// ParseOperations validates a decoded patch: an array of operation objects.
func ParseOperations(patch any) ([]Operation, error) {
	arr, ok := patch.(*Array)
	if !ok {
		return nil, errors.New("the patch must be an array of operations")
	}
	ops := make([]Operation, 0, len(arr.items))
	for i, item := range arr.items {
		op, err := parseOperation(item)
		if err != nil {
			return nil, fmt.Errorf("operation %d: %w", i, err)
		}
		ops = append(ops, op)
	}
	return ops, nil
}

func parseOperation(item any) (Operation, error) {
	obj, ok := item.(*Object)
	if !ok {
		return Operation{}, errors.New("must be an object")
	}
	var op Operation
	name, _ := obj.vals["op"].(string)
	switch name {
	case "add", "remove", "replace", "move", "copy", "test":
		op.Op = name
	default:
		return Operation{}, errors.New(`op must be one of "add", "remove", "replace", "move", "copy", "test"`)
	}
	path, ok := obj.vals["path"].(string)
	if !ok {
		return Operation{}, errors.New("path must be a string")
	}
	if _, err := parsePointer(path); err != nil {
		return Operation{}, fmt.Errorf("path: %w", err)
	}
	op.Path = path
	switch op.Op {
	case "move", "copy":
		from, ok := obj.vals["from"].(string)
		if !ok {
			return Operation{}, fmt.Errorf("from must be a string for %s", op.Op)
		}
		if _, err := parsePointer(from); err != nil {
			return Operation{}, fmt.Errorf("from: %w", err)
		}
		op.From = from
	case "add", "replace", "test":
		value, ok := obj.Get("value")
		if !ok {
			return Operation{}, fmt.Errorf("value is required for %s", op.Op)
		}
		op.Value = value
	}
	return op, nil
}

// parsePointer splits an RFC 6901 pointer into its unescaped tokens; the root
// "" has none. Tokens JavaScript treats as its object prototype are refused,
// as fast-json-patch refuses them.
func parsePointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	rest, ok := strings.CutPrefix(p, "/")
	if !ok {
		return nil, errors.New(`a JSON pointer must be empty or start with "/"`)
	}
	raw := strings.Split(rest, "/")
	tokens := make([]string, len(raw))
	for i, r := range raw {
		for j := range len(r) {
			if r[j] == '~' && (j+1 == len(r) || (r[j+1] != '0' && r[j+1] != '1')) {
				return nil, errors.New(`"~" must be followed by "0" or "1"`)
			}
		}
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(r, "~1", "/"), "~0", "~")
		if tokens[i] == "__proto__" || (tokens[i] == "prototype" && i > 0 && tokens[i-1] == "constructor") {
			return nil, fmt.Errorf("the token %q is not allowed", tokens[i])
		}
	}
	return tokens, nil
}

// Apply applies ops to a copy of doc, all or none, and returns the result.
func Apply(doc any, ops []Operation) (any, error) {
	doc = Clone(doc)
	for i, op := range ops {
		var err error
		doc, err = applyOne(doc, op)
		if err != nil {
			return nil, &Error{Index: i, Op: op.Op, Reason: err.Error()}
		}
	}
	return doc, nil
}

func applyOne(doc any, op Operation) (any, error) {
	path, err := parsePointer(op.Path)
	if err != nil {
		return nil, err
	}
	switch op.Op {
	case "add":
		return add(doc, path, Clone(op.Value))
	case "remove":
		if len(path) == 0 {
			return nil, errors.New("the whole document cannot be removed")
		}
		return doc, remove(doc, path)
	case "replace":
		if len(path) == 0 {
			return Clone(op.Value), nil
		}
		return doc, replace(doc, path, Clone(op.Value))
	case "test":
		v, err := get(doc, path)
		if err != nil {
			return nil, err
		}
		if !Equal(v, op.Value) {
			return nil, errors.New("the test failed: the value differs")
		}
		return doc, nil
	case "move", "copy":
		from, err := parsePointer(op.From)
		if err != nil {
			return nil, err
		}
		v, err := get(doc, from)
		if err != nil {
			return nil, fmt.Errorf("from: %w", err)
		}
		if op.Op == "copy" {
			return add(doc, path, Clone(v))
		}
		if op.From == op.Path {
			return doc, nil
		}
		if isPrefix(from, path) {
			return nil, errors.New("a value cannot be moved into one of its children")
		}
		if err := remove(doc, from); err != nil {
			return nil, err
		}
		return add(doc, path, v)
	}
	return nil, fmt.Errorf("unknown op %q", op.Op)
}

func isPrefix(prefix, path []string) bool {
	if len(prefix) >= len(path) {
		return false
	}
	for i := range prefix {
		if prefix[i] != path[i] {
			return false
		}
	}
	return true
}

func get(doc any, path []string) (any, error) {
	cur := doc
	for _, tok := range path {
		switch c := cur.(type) {
		case *Object:
			v, ok := c.Get(tok)
			if !ok {
				return nil, errMissing
			}
			cur = v
		case *Array:
			i, err := index(tok, len(c.items)-1)
			if err != nil {
				return nil, err
			}
			cur = c.items[i]
		default:
			return nil, errMissing
		}
	}
	return cur, nil
}

// add sets v at path: in an object, or inserted in an array. Its parent must
// exist.
func add(doc any, path []string, v any) (any, error) {
	if len(path) == 0 {
		return v, nil
	}
	parent, err := get(doc, path[:len(path)-1])
	if err != nil {
		return nil, err
	}
	last := path[len(path)-1]
	switch c := parent.(type) {
	case *Object:
		c.set(last, v)
	case *Array:
		i := len(c.items)
		if last != "-" {
			if i, err = index(last, len(c.items)); err != nil {
				return nil, err
			}
		}
		c.items = slices.Insert(c.items, i, v)
	default:
		return nil, errMissing
	}
	return doc, nil
}

func replace(doc any, path []string, v any) error {
	parent, err := get(doc, path[:len(path)-1])
	if err != nil {
		return err
	}
	last := path[len(path)-1]
	switch c := parent.(type) {
	case *Object:
		if _, ok := c.Get(last); !ok {
			return errMissing
		}
		c.set(last, v)
	case *Array:
		i, err := index(last, len(c.items)-1)
		if err != nil {
			return err
		}
		c.items[i] = v
	default:
		return errMissing
	}
	return nil
}

func remove(doc any, path []string) error {
	parent, err := get(doc, path[:len(path)-1])
	if err != nil {
		return err
	}
	last := path[len(path)-1]
	switch c := parent.(type) {
	case *Object:
		if _, ok := c.Get(last); !ok {
			return errMissing
		}
		c.remove(last)
	case *Array:
		i, err := index(last, len(c.items)-1)
		if err != nil {
			return err
		}
		c.items = slices.Delete(c.items, i, i+1)
	default:
		return errMissing
	}
	return nil
}

// index parses an array index of at most limit: digits without a leading
// zero.
func index(tok string, limit int) (int, error) {
	if tok == "" || (len(tok) > 1 && tok[0] == '0') || strings.TrimLeft(tok, "0123456789") != "" {
		// Never the token: it may come from the state.
		return 0, errors.New("a token of the path is not an array index")
	}
	i, err := strconv.Atoi(tok)
	if err != nil || i > limit {
		return 0, errors.New("the array index is out of range")
	}
	return i, nil
}
