package latest

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/token"

	"github.com/docker/docker-agent/pkg/config/types"
)

// Capture the decoder's original AST only when it supports goccy's
// NodeUnmarshaler. Other YAML decoders retain the generic callback path.
type yamlNodeCapture struct {
	node ast.Node
}

func (c *yamlNodeCapture) UnmarshalYAML(node ast.Node) error {
	c.node = node
	return nil
}

func captureYAMLNode(unmarshal func(any) error) ast.Node {
	var capture yamlNodeCapture
	if err := unmarshal(&capture); err != nil {
		return nil
	}
	return capture.node
}

// explicitYAMLValue deliberately does not resolve aliases or merge-only keys.
// The normal YAML decoder handles those using its own declaration-order state.
func explicitYAMLValue(node ast.Node, name string) ast.Node {
	mapping, ok := unwrapYAMLAnchor(node).(ast.MapNode)
	if !ok {
		return nil
	}
	var value ast.Node
	iter := mapping.MapRange()
	for iter.Next() {
		if iter.Key().IsMergeKey() {
			// Leave precedence to the original decoder only if this merge
			// could supply the same key.
			if yamlMergeMayContain(iter.Value(), name) {
				value = nil
			}
		} else if key, known := yamlStringKey(iter.Key()); !known {
			value = nil
		} else if key == name {
			value = iter.Value()
		}
	}
	return unwrapYAMLAnchor(value)
}

// A literal merge containing no matching key cannot affect an explicit value.
// Aliases may depend on declaration order, so conservatively keep their
// existing decoded behavior.
func yamlMergeMayContain(node ast.Node, name string) bool {
	switch node := unwrapYAMLAnchor(node).(type) {
	case ast.MapNode:
		iter := node.MapRange()
		for iter.Next() {
			if iter.Key().IsMergeKey() {
				if yamlMergeMayContain(iter.Value(), name) {
					return true
				}
			} else if key, known := yamlStringKey(iter.Key()); !known || key == name {
				return true
			}
		}
		return false
	case *ast.SequenceNode:
		for _, item := range node.Values {
			if yamlMergeMayContain(item, name) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// Only use key spellings that can be determined without decoder state.
func yamlStringKey(node ast.Node) (string, bool) {
	switch node := unwrapYAMLAnchor(node).(type) {
	case *ast.StringNode:
		return node.Value, true
	case *ast.MappingKeyNode:
		return yamlStringKey(node.Value)
	case *ast.TagNode:
		if node.GetToken().Value == "!!str" {
			return yamlStringKey(node.Value)
		}
	}
	return "", false
}

func unwrapYAMLAnchor(node ast.Node) ast.Node {
	for {
		anchor, ok := node.(*ast.AnchorNode)
		if !ok {
			return node
		}
		node = anchor.Value
	}
}

func explicitYAMLSequenceItem(node ast.Node, i int) ast.Node {
	seq, ok := unwrapYAMLAnchor(node).(*ast.SequenceNode)
	if !ok || i >= len(seq.Values) {
		return nil
	}
	return unwrapYAMLAnchor(seq.Values[i])
}

func normalizeEmbeddingYAMLValue(name string, node ast.Node, value any) (any, error) {
	number, ok := yamlEmbeddingDecimal(node, value)
	if !ok {
		return value, nil
	}
	n, ok := parsePositiveDecimalInt(number)
	if !ok {
		return nil, fmt.Errorf("%s must be an integer of at least 1 and at most %d, got %s", name, math.MaxInt, number)
	}
	if _, taggedInt := value.(int); taggedInt || int64(n) > 1<<53 {
		return n, nil
	}
	return float64(n), nil
}

// yamlEmbeddingDecimal returns the exact decimal spelling of an option.
// Non-decimal YAML representations retain their existing decoded validation.
func yamlEmbeddingDecimal(node ast.Node, value any) (string, bool) {
	tagged := false
	if tag, ok := node.(*ast.TagNode); ok {
		if tag.GetToken().Value != "!!float" && tag.GetToken().Value != "!!int" {
			return "", false
		}
		tagged = true
		node = tag.Value
	}
	var number string
	switch n := node.(type) {
	case *ast.FloatNode:
		number = n.GetToken().Value
	case *ast.IntegerNode:
		if _, ok := value.(float64); !ok {
			return "", false
		}
		number = fmt.Sprint(n.Value)
	case *ast.StringNode:
		number = n.Value
		if !tagged {
			// goccy treats exponent-only JSON numbers as plain strings.
			// Never reinterpret quoted strings as numbers.
			if n.GetToken().Type != token.StringType || number == "" ||
				(number[0] != '-' && (number[0] < '0' || number[0] > '9')) || !json.Valid([]byte(number)) {
				return "", false
			}
		} else {
			if _, ok := value.(float64); !ok {
				return "", false
			}
			// Validate the original tagged string's syntax before removing
			// YAML/Go numeric separators and a leading plus.
			if _, err := strconv.ParseFloat(number, 64); err != nil && !errors.Is(err, strconv.ErrRange) {
				return "", false
			}
			// Explicit YAML float tags also support hexadecimal floats.
			// Keep their existing decoded validation.
			if strings.ContainsAny(number, "xXpP") {
				return "", false
			}
		}
	default:
		return "", false
	}
	return strings.ReplaceAll(strings.TrimPrefix(number, "+"), "_", ""), true
}

// preserveEmbeddingStrategyIntegers carries only explicit embedding integer
// options across the agent's existing YAML re-encode. Copy those paths so
// decoded maps shared by aliases cannot be mutated for unrelated settings.
func preserveEmbeddingStrategyIntegers(agent any, node ast.Node) (any, error) {
	toolsets, ok := yamlMappingValue(agent, "toolsets").([]any)
	if !ok {
		return agent, nil
	}
	agent = cloneYAMLMapping(agent)
	toolsets = slices.Clone(toolsets)
	setYAMLMappingValue(agent, "toolsets", toolsets)
	for i, toolset := range toolsets {
		rag := yamlMappingValue(toolset, "rag_config")
		strategies, _ := yamlMappingValue(rag, "strategies").([]any)
		if len(strategies) == 0 {
			continue
		}
		toolset = cloneYAMLMapping(toolset)
		rag = cloneYAMLMapping(rag)
		strategies = slices.Clone(strategies)
		toolsets[i] = toolset
		setYAMLMappingValue(toolset, "rag_config", rag)
		setYAMLMappingValue(rag, "strategies", strategies)
		toolsetNode := explicitYAMLSequenceItem(explicitYAMLValue(node, "toolsets"), i)
		strategyNodes := explicitYAMLValue(explicitYAMLValue(toolsetNode, "rag_config"), "strategies")
		for j, strategy := range strategies {
			strategyType, _ := yamlMappingValue(strategy, "type").(string)
			if !(RAGStrategyConfig{Type: strategyType}).isEmbeddingStrategy() {
				continue
			}
			strategy = cloneYAMLMapping(strategy)
			strategies[j] = strategy
			strategyNode := explicitYAMLSequenceItem(strategyNodes, j)
			for _, name := range embeddingPositiveIntParams {
				if value := yamlMappingValue(strategy, name); value != nil {
					n, err := normalizeEmbeddingYAMLValue(name, explicitYAMLValue(strategyNode, name), value)
					if err != nil {
						return nil, err
					}
					setYAMLMappingValue(strategy, name, types.CanonicalRAGEmbeddingInteger(strategyType, name, n))
				}
			}
		}
	}
	return agent, nil
}

func yamlMappingValue(mapping any, key string) any {
	switch fields := mapping.(type) {
	case map[string]any:
		return fields[key]
	case yaml.MapSlice:
		for _, item := range fields {
			if item.Key == key {
				return item.Value
			}
		}
	}
	return nil
}

func cloneYAMLMapping(mapping any) any {
	switch fields := mapping.(type) {
	case map[string]any:
		return maps.Clone(fields)
	case yaml.MapSlice:
		return slices.Clone(fields)
	default:
		return mapping
	}
}

func setYAMLMappingValue(mapping any, key string, value any) {
	switch fields := mapping.(type) {
	case map[string]any:
		fields[key] = value
	case yaml.MapSlice:
		for i := range fields {
			if fields[i].Key == key {
				fields[i].Value = value
				return
			}
		}
	}
}
