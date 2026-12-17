package ocostsplitterplugin

import "fmt"

// Split methods for the shared/unattributed pool.
const (
	MethodProportional = "proportional"
	MethodEqual        = "equal"
	MethodWeighted     = "weighted"
	MethodNone         = "none"
)

// ValidMethods lists the written, auditable split methods.
var ValidMethods = []string{MethodProportional, MethodEqual, MethodWeighted, MethodNone}

// IsValidMethod reports whether the given method is one of the four written methods.
func IsValidMethod(method string) bool {
	for _, m := range ValidMethods {
		if m == method {
			return true
		}
	}
	return false
}

// Target is one namespace that can receive a share of the shared pool.
type Target struct {
	Namespace string
	Weight    float64
}

// ComputeSplit derives the shared pool, the split targets and the shared cost
// sources from one window of allocation rows. The shared pool is the total cost
// of the configured shared namespaces; the targets are the remaining namespaces
// that ran work in the window; proportional weight is each namespace's own
// total cost, which is the share of cluster work it caused.
//
// For the weighted method the returned targets carry their configured weights,
// and a namespace missing from the weights file carries weight zero: it holds
// no share of the pool. The caller decides whether to say so in a log.
//
// This lives in the plugin package rather than in the plugin's main package so
// that the whole path, response shape included, is testable against a stub. The
// parsing defect found in review, where every row decoded empty against a real
// OpenCost and the pool was always zero, was invisible precisely because only
// the pure split arithmetic was unit tested.
func ComputeSplit(cfg Config, rows []AllocationRow) (pool float64, targets []Target, sources map[string]float64, err error) {
	pool = 0.0
	targets = []Target{}
	sources = map[string]float64{}

	for _, row := range rows {
		if cfg.IsShared(row.Namespace) {
			pool += row.TotalCost
			sources[row.Namespace] += row.TotalCost
			continue
		}
		if row.TotalCost > 0 {
			targets = append(targets, Target{
				Namespace: row.Namespace,
				Weight:    row.TotalCost,
			})
		}
	}

	if cfg.SplitMethod == MethodWeighted {
		weights, err := LoadWeights(cfg.WeightsFile)
		if err != nil {
			return pool, nil, sources, err
		}
		for i := range targets {
			w, found := weights[targets[i].Namespace]
			if !found || w <= 0 {
				targets[i].Weight = 0
				continue
			}
			targets[i].Weight = w
		}
	}

	return pool, targets, sources, nil
}

// SplitShared distributes the shared pool across targets using the selected
// method. The returned map is namespace -> allocated cost. The sum of the
// returned values equals pool (within float rounding).
func SplitShared(pool float64, targets []Target, method string) (map[string]float64, error) {
	if pool < 0 {
		return nil, fmt.Errorf("shared pool cannot be negative: %f", pool)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no targets to split the shared pool across")
	}

	out := map[string]float64{}

	switch method {
	case MethodNone:
		// Baseline: the pool stays unsplit. One row carries it, named shared.
		out["shared"] = pool
		return out, nil

	case MethodEqual:
		share := pool / float64(len(targets))
		for _, t := range targets {
			out[t.Namespace] = share
		}
		return out, nil

	case MethodProportional, MethodWeighted:
		total := 0.0
		for _, t := range targets {
			if t.Weight < 0 {
				return nil, fmt.Errorf("negative weight for namespace %s: %f", t.Namespace, t.Weight)
			}
			total += t.Weight
		}
		if total <= 0 {
			return nil, fmt.Errorf("total weight is %f; proportional and weighted methods need a positive total", total)
		}
		for _, t := range targets {
			out[t.Namespace] = pool * t.Weight / total
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unknown split method %q; valid methods: %v", method, ValidMethods)
	}
}
