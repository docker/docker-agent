package tools

import (
	"context"
	"reflect"
	"slices"
)

// Catalog is implemented by toolsets holding tools the model reaches through
// provider-native tool search (e.g. the deferred toolset's deferred tools).
// CatalogTools returns every catalog tool, handler included, whether or not
// the toolset currently also lists it through Tools() (e.g. after add_tool):
// the provider owns discovery, so the declaration must not change with
// activation state. The host marks catalog tools [Tool.InCatalog], those no
// toolset lists also [Tool.SearchOnly], and keeps a same-named regular tool
// from another toolset instead.
type Catalog interface {
	CatalogTools(ctx context.Context) ([]Tool, error)
}

// WithCatalogActivator marks t as the activation tool for c (e.g. add_tool on
// a deferred toolset) so callers can verify ownership despite name collisions.
// Only comparable catalog values are stored so callers can compare safely.
func WithCatalogActivator(t Tool, c Catalog) Tool {
	if c != nil && reflect.TypeOf(c).Comparable() {
		t.catalogActivator = c
	}
	return t
}

// CatalogActivator returns the [Catalog] that t activates, or nil.
func CatalogActivator(t Tool) Catalog {
	return t.catalogActivator
}

// WithoutSearchOnly returns requestTools without [Tool.SearchOnly] entries,
// for providers that cannot expose them through tool search. Listed
// [Tool.InCatalog] tools stay: they are regular tools for such providers. The
// input is returned as-is when nothing needs dropping.
func WithoutSearchOnly(requestTools []Tool) []Tool {
	if !slices.ContainsFunc(requestTools, func(t Tool) bool { return t.SearchOnly }) {
		return requestTools
	}
	return slices.DeleteFunc(slices.Clone(requestTools), func(t Tool) bool { return t.SearchOnly })
}
