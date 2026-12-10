package ocostsplitterplugin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// AllocationRow is one namespace's allocation entry from the OpenCost API.
// Namespace is not decoded from JSON: it arrives as the map key, so it is
// filled in during flattening.
type AllocationRow struct {
	Namespace  string  `json:"-"`
	TotalCost  float64 `json:"totalCost"`
	SharedCost float64 `json:"sharedCost"`
}

// allocationResponse mirrors AllocationSetRange.MarshalJSON. Data is one map
// per set in the window, each keyed by allocation name. It is not a flat list
// of rows carrying a name field: an earlier version of this parser assumed
// that shape, so every row decoded empty and the shared pool was always zero
// against a real OpenCost while tests passed on the wrong stub.
type allocationResponse struct {
	Code int                        `json:"code"`
	Data []map[string]AllocationRow `json:"data"`
}

// FetchAllocations queries the OpenCost allocation API for one window,
// aggregated by namespace. Window is formatted as "start,end" in RFC3339,
// per the OpenCost allocation API contract. accumulate=true asks for a single
// set covering the window rather than one per step.
func FetchAllocations(apiAddress string, start, end time.Time, client *http.Client) ([]AllocationRow, error) {
	window := fmt.Sprintf("%s,%s",
		start.UTC().Format(time.RFC3339),
		end.UTC().Format(time.RFC3339))
	url := fmt.Sprintf("%s/allocation?window=%s&aggregate=namespace&accumulate=true",
		trimSlash(apiAddress), window)

	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("opencost allocation API request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<24))
	if err != nil {
		return nil, fmt.Errorf("read allocation response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("opencost allocation API returned HTTP %d: %s",
			resp.StatusCode, truncate(string(body), 200))
	}

	var parsed allocationResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode allocation response: %w", err)
	}
	if parsed.Code != 0 && parsed.Code != 200 {
		return nil, fmt.Errorf("opencost allocation API returned code %d", parsed.Code)
	}
	return flattenAllocations(parsed.Data), nil
}

// flattenAllocations turns the per-set maps into one row per allocation name,
// in a stable order so the same response always produces the same rows. Costs
// are summed across sets: with accumulate=true there is one set, and if a
// future OpenCost returns several, the window total is still what the split
// needs.
//
// OpenCost's reserved entries are dropped here. They are not namespaces:
// __idle__ is capacity nobody bought, and __unallocated__ is cost that could
// not be attributed to a namespace. Treating either as a target would hand it
// a share of the shared pool that a team then gets billed for.
func flattenAllocations(sets []map[string]AllocationRow) []AllocationRow {
	totals := map[string]float64{}
	shared := map[string]float64{}
	for _, set := range sets {
		for name, row := range set {
			if isReservedAllocation(name) {
				continue
			}
			totals[name] += row.TotalCost
			shared[name] += row.SharedCost
		}
	}

	names := make([]string, 0, len(totals))
	for name := range totals {
		names = append(names, name)
	}
	sort.Strings(names)

	rows := make([]AllocationRow, 0, len(names))
	for _, name := range names {
		rows = append(rows, AllocationRow{
			Namespace:  name,
			TotalCost:  totals[name],
			SharedCost: shared[name],
		})
	}
	return rows
}

// isReservedAllocation reports whether an allocation name is one of OpenCost's
// reserved entries rather than a real namespace.
//
// This matches core's own test in Allocation.IsIdle and Allocation.IsUnallocated,
// which is a Contains rather than a prefix check: idle allocations are named
// "<namespace>/__idle__" when a namespace owns the idle capacity, and
// __unallocated__ appears both on its own and as a namespace's unallocated
// sub-allocation. A prefix check would let those through as targets.
func isReservedAllocation(name string) bool {
	return strings.Contains(name, "__idle__") || strings.Contains(name, "__unallocated__")
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
