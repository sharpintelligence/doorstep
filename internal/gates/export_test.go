package gates

import (
	"maps"
	"slices"

	"github.com/sharpintelligence/doorstep/internal/metrics"
)

// RegisteredKinds returns the sorted, distinct metrics kinds of every
// registered gate definition.
func RegisteredKinds(r *Registry) []metrics.GateKind {
	kinds := map[metrics.GateKind]bool{}
	for _, d := range r.definitions {
		kinds[d.Kind] = true
	}
	return slices.Sorted(maps.Keys(kinds))
}
