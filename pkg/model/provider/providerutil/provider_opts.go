package providerutil

import (
	"fmt"
	"log/slog"
	"math"
	"slices"
)

// GetProviderOptFloat64 extracts a float64 value from provider opts.
// YAML decodes a positive integer as uint64 and a negative one as int64.
func GetProviderOptFloat64(opts map[string]any, key string) (float64, bool) {
	v, ok := opts[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		slog.Debug("provider_opts type mismatch, ignoring",
			"key", key,
			"expected_type", "numeric",
			"actual_type", fmt.Sprintf("%T", v),
			"value", v)
		return 0, false
	}
}

// GetProviderOptInt64 extracts an int64 value from provider opts.
// YAML decodes a positive integer as uint64 and JSON decodes it as float64.
func GetProviderOptInt64(opts map[string]any, key string) (int64, bool) {
	v, ok := opts[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case uint64:
		if n <= math.MaxInt64 {
			return int64(n), true
		}
		slog.Debug("provider_opts: uint64 value overflows int64",
			"key", key, "value", v)
		return 0, false
	case float64:
		if n == math.Trunc(n) && n >= math.MinInt64 && n <= math.MaxInt64 {
			return int64(n), true
		}
		slog.Debug("provider_opts: float64 value is not a valid integer",
			"key", key, "value", v)
		return 0, false
	default:
		slog.Debug("provider_opts type mismatch, ignoring",
			"key", key,
			"expected_type", "integer",
			"actual_type", fmt.Sprintf("%T", v),
			"value", v)
		return 0, false
	}
}

// GetProviderOptBool extracts a bool value from provider opts.
func GetProviderOptBool(opts map[string]any, key string) (bool, bool) {
	v, ok := opts[key]
	if !ok {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	default:
		slog.Debug("provider_opts type mismatch, ignoring",
			"key", key,
			"expected_type", "bool",
			"actual_type", fmt.Sprintf("%T", v),
			"value", v)
		return false, false
	}
}

// GetProviderOptStringSlice extracts a []string value from provider opts.
// YAML parses sequences as []any, so both []string and []any of strings are
// accepted. A sequence containing any non-string element is rejected.
func GetProviderOptStringSlice(opts map[string]any, key string) ([]string, bool) {
	v, ok := opts[key]
	if !ok {
		return nil, false
	}
	switch s := v.(type) {
	case []string:
		return s, true
	case []any:
		out := make([]string, len(s))
		for i, e := range s {
			str, ok := e.(string)
			if !ok {
				slog.Debug("provider_opts element type mismatch, ignoring",
					"key", key,
					"expected_type", "string",
					"actual_type", fmt.Sprintf("%T", e),
					"value", e)
				return nil, false
			}
			out[i] = str
		}
		return out, true
	default:
		slog.Debug("provider_opts type mismatch, ignoring",
			"key", key,
			"expected_type", "list of strings",
			"actual_type", fmt.Sprintf("%T", v),
			"value", v)
		return nil, false
	}
}

// samplingProviderOptsKeys lists the provider_opts keys that are
// treated as sampling parameters and forwarded to provider APIs.
// Provider-specific infrastructure keys (api_type, transport, region, etc.)
// are NOT included here.
var samplingProviderOptsKeys = []string{
	"top_k",
	"repetition_penalty",
	"seed",
	"min_p",
	"typical_p",
}

// SamplingProviderOptsKeys returns the list of provider_opts keys that are
// treated as sampling parameters and forwarded to provider APIs.
func SamplingProviderOptsKeys() []string {
	return slices.Clone(samplingProviderOptsKeys)
}

// HasProviderOpt reports whether key is set to a non-empty value: absent,
// nil, "" and an empty list all count as unset.
func HasProviderOpt(opts map[string]any, key string) bool {
	switch v := opts[key].(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	default:
		return true
	}
}
