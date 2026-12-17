package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/opencost/opencost-plugins/pkg/plugins/ocost-splitter/ocostsplitterplugin"
)

// fixedWindow is the window every stub request reports, so assertions on
// counts are stable.
var fixedWindowStart = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
var fixedWindowEnd = time.Date(2026, 12, 10, 0, 10, 0, 0, time.UTC)

// stubEstate is the estate every stub serves: three shared-infra namespaces
// carrying the shared pool, three attributed namespaces with unequal costs, and
// OpenCost's two reserved entries that are not namespaces at all.
//
// The shape matters as much as the numbers. /allocation returns data as a list
// of maps keyed by allocation name (AllocationSet.MarshalJSON marshals a
// map[string]*Allocation), one map per set. An earlier stub returned a flat
// list of objects each carrying a name field, which is not the shape the API
// produces, so the parsing was never exercised and the pool was always zero
// against a real OpenCost.
func stubEstate() map[string]interface{} {
	return map[string]interface{}{
		"code": 200,
		"data": []map[string]interface{}{
			{
				"kube-system":     map[string]interface{}{"totalCost": 100.0, "sharedCost": 100.0},
				"monitoring":      map[string]interface{}{"totalCost": 60.0, "sharedCost": 60.0},
				"ingress-nginx":   map[string]interface{}{"totalCost": 40.0, "sharedCost": 40.0},
				"team-alpha":      map[string]interface{}{"totalCost": 300.0},
				"team-beta":       map[string]interface{}{"totalCost": 200.0},
				"team-gamma":      map[string]interface{}{"totalCost": 100.0},
				"__idle__":        map[string]interface{}{"totalCost": 75.0},
				"__unallocated__": map[string]interface{}{"totalCost": 12.0},
			},
		},
	}
}

// stubOpenCost serves the estate and records the query it was asked with.
func stubOpenCost(t *testing.T, body interface{}, seen *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = append(*seen, r.URL.RawQuery)
		}
		if !strings.Contains(r.URL.Path, "/allocation") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("stub encode: %v", err)
		}
	}))
}

func makeConfig(api string, method string) ocostsplitterplugin.Config {
	return ocostsplitterplugin.Config{
		OpencostAPIAddress: api,
		SplitMethod:        method,
		SharedNamespaces:   []string{"kube-system", "monitoring", "ingress-nginx"},
		Currency:           "USD",
	}
}

// TestFetchAllocationsParsesRealResponseShape is the regression test for the
// defect that review caught. It drives FetchAllocations against the shape a
// real OpenCost returns and checks that rows actually have namespaces and
// costs, rather than decoding to zero-valued rows.
func TestFetchAllocationsParsesRealResponseShape(t *testing.T) {
	var queries []string
	srv := stubOpenCost(t, stubEstate(), &queries)
	defer srv.Close()

	rows, err := ocostsplitterplugin.FetchAllocations(srv.URL, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err != nil {
		t.Fatalf("FetchAllocations: %v", err)
	}

	want := map[string]float64{
		"kube-system":   100,
		"monitoring":    60,
		"ingress-nginx": 40,
		"team-alpha":    300,
		"team-beta":     200,
		"team-gamma":    100,
	}
	if len(rows) != len(want) {
		t.Fatalf("expected %d rows, got %d: %+v", len(want), len(rows), rows)
	}
	for _, row := range rows {
		cost, ok := want[row.Namespace]
		if !ok {
			t.Fatalf("unexpected namespace %q in rows", row.Namespace)
		}
		if row.TotalCost != cost {
			t.Fatalf("namespace %s: expected totalCost %v, got %v", row.Namespace, cost, row.TotalCost)
		}
	}

	// The query must ask for the namespace aggregate accumulated into one set.
	if len(queries) != 1 {
		t.Fatalf("expected one stub request, got %d", len(queries))
	}
	q := queries[0]
	for _, want := range []string{"aggregate=namespace", "accumulate=true"} {
		if !strings.Contains(q, want) {
			t.Fatalf("stub query %q is missing %s", q, want)
		}
	}
}

// TestFetchAllocationsDropsReservedEntries: __idle__ and __unallocated__ are
// not namespaces. If they survive as rows they become split targets and a team
// gets billed for capacity that belongs to nobody.
func TestFetchAllocationsDropsReservedEntries(t *testing.T) {
	srv := stubOpenCost(t, stubEstate(), nil)
	defer srv.Close()

	rows, err := ocostsplitterplugin.FetchAllocations(srv.URL, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err != nil {
		t.Fatalf("FetchAllocations: %v", err)
	}
	for _, row := range rows {
		if strings.HasPrefix(row.Namespace, "__") {
			t.Fatalf("reserved entry %q survived into rows: %+v", row.Namespace, rows)
		}
	}
}

// TestFetchAllocationsDropsPrefixedReservedEntries: idle capacity is often named
// "<namespace>/__idle__" and a namespace's unallocated share appears as
// "<namespace>/__unallocated__". Those are not namespaces either, and a prefix
// check would wave them through as split targets.
func TestFetchAllocationsDropsPrefixedReservedEntries(t *testing.T) {
	body := map[string]interface{}{
		"code": 200,
		"data": []map[string]interface{}{
			{
				"kube-system":                map[string]interface{}{"totalCost": 100.0},
				"team-alpha":                 map[string]interface{}{"totalCost": 300.0},
				"kube-system/__idle__":       map[string]interface{}{"totalCost": 25.0},
				"team-alpha/__unallocated__": map[string]interface{}{"totalCost": 40.0},
			},
		},
	}
	srv := stubOpenCost(t, body, nil)
	defer srv.Close()

	rows, err := ocostsplitterplugin.FetchAllocations(srv.URL, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err != nil {
		t.Fatalf("FetchAllocations: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected only kube-system and team-alpha, got %+v", rows)
	}
	for _, row := range rows {
		if strings.Contains(row.Namespace, "__idle__") || strings.Contains(row.Namespace, "__unallocated__") {
			t.Fatalf("reserved entry %q survived into rows", row.Namespace)
		}
	}
}

// TestFetchAllocationsRejectsFlatList: a flat list of rows carrying a name
// field is not what /allocation returns. It must fail loudly, because the
// previous parser silently returned empty rows on this shape.
func TestFetchAllocationsRejectsFlatList(t *testing.T) {
	flat := map[string]interface{}{
		"code": 200,
		"data": []interface{}{
			map[string]interface{}{"name": "kube-system", "totalCost": 100.0},
			map[string]interface{}{"name": "team-alpha", "totalCost": 300.0},
		},
	}
	srv := stubOpenCost(t, flat, nil)
	defer srv.Close()

	_, err := ocostsplitterplugin.FetchAllocations(srv.URL, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err == nil {
		t.Fatal("expected an error when the response is a flat list, got rows with no error")
	}
}

// TestEndToEndSplitAgainstRealShape drives the whole path the plugin uses at
// runtime: parse a real-shaped response, derive the pool and the targets, split
// the pool, build the rows. Every stage sees the same data a live OpenCost
// would return.
func TestEndToEndSplitAgainstRealShape(t *testing.T) {
	srv := stubOpenCost(t, stubEstate(), nil)
	defer srv.Close()

	cfg := makeConfig(srv.URL, ocostsplitterplugin.MethodProportional)
	rows, err := ocostsplitterplugin.FetchAllocations(cfg.OpencostAPIAddress, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err != nil {
		t.Fatalf("FetchAllocations: %v", err)
	}

	// Shared pool = 100 + 60 + 40 = 200.
	// Attributed total = 300 + 200 + 100 = 600.
	// Proportional shares: alpha 100, beta 66.67, gamma 33.33.
	pool, targets, sources, err := ocostsplitterplugin.ComputeSplit(cfg, rows)
	if err != nil {
		t.Fatalf("ComputeSplit: %v", err)
	}
	if pool != 200.0 {
		t.Fatalf("expected shared pool 200, got %v", pool)
	}
	if len(sources) != 3 {
		t.Fatalf("expected 3 shared sources, got %v", sources)
	}
	if len(targets) != 3 {
		t.Fatalf("expected 3 targets, got %d: %+v", len(targets), targets)
	}

	allocs, err := ocostsplitterplugin.SplitShared(pool, targets, cfg.SplitMethod)
	if err != nil {
		t.Fatalf("SplitShared: %v", err)
	}
	for ns, want := range map[string]float64{"team-alpha": 100.0, "team-beta": 66.6667, "team-gamma": 33.3333} {
		if diff := allocs[ns] - want; diff > 0.01 || diff < -0.01 {
			t.Fatalf("expected %s ~%.2f, got %f", ns, want, allocs[ns])
		}
	}

	rowsOut := ocostsplitterplugin.BuildRows(fixedWindowStart, fixedWindowEnd,
		cfg.Currency, cfg.SplitMethod, sources, allocs)
	if len(rowsOut) != len(allocs) {
		t.Fatalf("expected one row per namespace (%d), got %d", len(allocs), len(rowsOut))
	}
	for _, row := range rowsOut {
		if strings.HasPrefix(row.Namespace, "__") {
			t.Fatalf("reserved entry %q received a row", row.Namespace)
		}
		if row.BilledCost != allocs[row.Namespace] {
			t.Fatalf("row %s billed %f, split was %f", row.Namespace, row.BilledCost, allocs[row.Namespace])
		}
	}

	total := 0.0
	for _, row := range rowsOut {
		total += row.BilledCost
	}
	if diff := total - pool; diff > 0.01 || diff < -0.01 {
		t.Fatalf("rows sum to %f, expected the pool %f", total, pool)
	}
}

// TestComputeSplitWeightedMethod: the weighted method replaces each target's
// weight with the agreed weight, and a namespace absent from the file carries
// no share rather than being dropped silently.
func TestComputeSplitWeightedMethod(t *testing.T) {
	srv := stubOpenCost(t, stubEstate(), nil)
	defer srv.Close()

	dir := t.TempDir()
	weightsFile := dir + "/weights.csv"
	if err := writeWeights(weightsFile, "namespace,weight\nteam-alpha,5\nteam-beta,3\n"); err != nil {
		t.Fatal(err)
	}

	cfg := makeConfig(srv.URL, ocostsplitterplugin.MethodWeighted)
	cfg.WeightsFile = weightsFile
	rows, err := ocostsplitterplugin.FetchAllocations(cfg.OpencostAPIAddress, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err != nil {
		t.Fatalf("FetchAllocations: %v", err)
	}

	_, targets, _, err := ocostsplitterplugin.ComputeSplit(cfg, rows)
	if err != nil {
		t.Fatalf("ComputeSplit: %v", err)
	}
	got := map[string]float64{}
	for _, tgt := range targets {
		got[tgt.Namespace] = tgt.Weight
	}
	want := map[string]float64{"team-alpha": 5, "team-beta": 3, "team-gamma": 0}
	for ns, w := range want {
		if got[ns] != w {
			t.Fatalf("namespace %s: expected weight %v, got %v", ns, w, got[ns])
		}
	}
}

// TestComputeSplitMissingWeightsFile: the error must reach the caller, not turn
// into a zero-weight split.
func TestComputeSplitMissingWeightsFile(t *testing.T) {
	srv := stubOpenCost(t, stubEstate(), nil)
	defer srv.Close()

	cfg := makeConfig(srv.URL, ocostsplitterplugin.MethodWeighted)
	cfg.WeightsFile = t.TempDir() + "/does-not-exist.csv"
	rows, err := ocostsplitterplugin.FetchAllocations(cfg.OpencostAPIAddress, fixedWindowStart, fixedWindowEnd, srv.Client())
	if err != nil {
		t.Fatalf("FetchAllocations: %v", err)
	}
	if _, _, _, err := ocostsplitterplugin.ComputeSplit(cfg, rows); err == nil {
		t.Fatal("expected an error for a missing weights file")
	}
}

// TestComputeSplitEmptyPool: a window with no shared cost must not produce a
// split, and must not error either.
func TestComputeSplitEmptyPool(t *testing.T) {
	cfg := makeConfig("", ocostsplitterplugin.MethodProportional)
	rows := []ocostsplitterplugin.AllocationRow{{Namespace: "team-alpha", TotalCost: 10}}
	pool, targets, _, err := ocostsplitterplugin.ComputeSplit(cfg, rows)
	if err != nil {
		t.Fatalf("ComputeSplit: %v", err)
	}
	if pool != 0 {
		t.Fatalf("expected pool 0, got %v", pool)
	}
	if len(targets) != 1 {
		t.Fatalf("expected team-alpha as a target, got %+v", targets)
	}
}

// TestConfigValidateRejectsUnknownMethod: a typo in split_method is a config
// error, and it should be caught once at startup rather than on every window.
func TestConfigValidateRejectsUnknownMethod(t *testing.T) {
	cfg := makeConfig("", "proporshunal")
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected Validate to reject an unknown split method")
	}
	cfg.SplitMethod = ocostsplitterplugin.MethodNone
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected none to validate, got %v", err)
	}
	cfg.LogLevel = "loud"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected Validate to reject an unknown log level")
	}
	cfg.LogLevel = "debug"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected debug to validate, got %v", err)
	}
}

// TestBuildRowsIDsAreStable: the same window, namespace and method must always
// produce the same id so re-running a window is idempotent, and a different
// window must produce a different one.
func TestBuildRowsIDsAreStable(t *testing.T) {
	sources := map[string]float64{"kube-system": 100}
	allocs := map[string]float64{"team-alpha": 100}
	first := ocostsplitterplugin.BuildRows(fixedWindowStart, fixedWindowEnd, "USD",
		ocostsplitterplugin.MethodProportional, sources, allocs)
	second := ocostsplitterplugin.BuildRows(fixedWindowStart, fixedWindowEnd, "USD",
		ocostsplitterplugin.MethodProportional, sources, allocs)
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("expected one row each, got %d and %d", len(first), len(second))
	}
	if first[0].ID != second[0].ID {
		t.Fatalf("id is not deterministic: %s then %s", first[0].ID, second[0].ID)
	}
	later := fixedWindowStart.Add(time.Hour)
	diff := ocostsplitterplugin.BuildRows(later, fixedWindowEnd, "USD",
		ocostsplitterplugin.MethodProportional, sources, allocs)
	if diff[0].ID == first[0].ID {
		t.Fatal("id did not change when the window changed")
	}
}

func TestProportionalSplit(t *testing.T) {
	allocs, err := ocostsplitterplugin.SplitShared(200, []ocostsplitterplugin.Target{
		{Namespace: "team-alpha", Weight: 300},
		{Namespace: "team-beta", Weight: 200},
		{Namespace: "team-gamma", Weight: 100},
	}, ocostsplitterplugin.MethodProportional)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if diff := allocs["team-alpha"] - 100.0; diff > 0.01 || diff < -0.01 {
		t.Fatalf("expected team-alpha ~100, got %f", allocs["team-alpha"])
	}
	if diff := allocs["team-beta"] - 66.67; diff > 0.01 || diff < -0.01 {
		t.Fatalf("expected team-beta ~66.67, got %f", allocs["team-beta"])
	}
	if diff := allocs["team-gamma"] - 33.33; diff > 0.01 || diff < -0.01 {
		t.Fatalf("expected team-gamma ~33.33, got %f", allocs["team-gamma"])
	}
}

func TestEqualSplit(t *testing.T) {
	allocs, err := ocostsplitterplugin.SplitShared(200, []ocostsplitterplugin.Target{
		{Namespace: "team-alpha", Weight: 300},
		{Namespace: "team-beta", Weight: 200},
		{Namespace: "team-gamma", Weight: 100},
	}, ocostsplitterplugin.MethodEqual)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if diff := allocs["team-alpha"] - 66.67; diff > 0.01 || diff < -0.01 {
		t.Fatalf("expected ~66.67 each, got %f", allocs["team-alpha"])
	}
}

func TestWeightedSplit(t *testing.T) {
	dir := t.TempDir()
	weightsFile := dir + "/weights.csv"
	if err := writeWeights(weightsFile, "namespace,weight\nteam-alpha,5\nteam-beta,3\nteam-gamma,2\n"); err != nil {
		t.Fatal(err)
	}
	weights, err := ocostsplitterplugin.LoadWeights(weightsFile)
	if err != nil {
		t.Fatal(err)
	}
	targets := []ocostsplitterplugin.Target{
		{Namespace: "team-alpha", Weight: weights["team-alpha"]},
		{Namespace: "team-beta", Weight: weights["team-beta"]},
		{Namespace: "team-gamma", Weight: weights["team-gamma"]},
	}
	allocs, err := ocostsplitterplugin.SplitShared(200, targets, ocostsplitterplugin.MethodWeighted)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if diff := allocs["team-alpha"] - 100.0; diff > 0.01 || diff < -0.01 {
		t.Fatalf("expected team-alpha 100 (5/10 of 200), got %f", allocs["team-alpha"])
	}
}

func writeWeights(path, content string) error {
	return os.WriteFile(path, []byte(content), 0644)
}

func TestNoSplitBaseline(t *testing.T) {
	allocs, err := ocostsplitterplugin.SplitShared(200, []ocostsplitterplugin.Target{
		{Namespace: "team-alpha", Weight: 300},
	}, ocostsplitterplugin.MethodNone)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if allocs["shared"] != 200 {
		t.Fatalf("expected unsplit pool of 200 on shared, got %f", allocs["shared"])
	}
}

func TestNegativePoolRejected(t *testing.T) {
	_, err := ocostsplitterplugin.SplitShared(-1, []ocostsplitterplugin.Target{
		{Namespace: "a", Weight: 1},
	}, ocostsplitterplugin.MethodEqual)
	if err == nil {
		t.Fatal("negative pool should be rejected")
	}
}

func TestZeroWeightTotalRejected(t *testing.T) {
	_, err := ocostsplitterplugin.SplitShared(200, []ocostsplitterplugin.Target{
		{Namespace: "a", Weight: 0},
	}, ocostsplitterplugin.MethodProportional)
	if err == nil {
		t.Fatal("zero total weight should be rejected for proportional")
	}
}

func TestUnknownMethodRejected(t *testing.T) {
	_, err := ocostsplitterplugin.SplitShared(200, []ocostsplitterplugin.Target{
		{Namespace: "a", Weight: 1},
	}, "mood-based")
	if err == nil {
		t.Fatal("unknown method should be rejected")
	}
}

func TestEmptyTargetsRejected(t *testing.T) {
	_, err := ocostsplitterplugin.SplitShared(200, nil, ocostsplitterplugin.MethodEqual)
	if err == nil {
		t.Fatal("empty targets should be rejected")
	}
}

// TestReAttributionMetadataWarnsAgainstDoubleCounting: the rows restate the
// shared pool, they do not add spend. A consumer that sums them with allocation
// totals bills the pool twice, so the warning has to be in the machine-readable
// envelope as well as in the docs.
func TestReAttributionMetadataWarnsAgainstDoubleCounting(t *testing.T) {
	md := ocostsplitterplugin.ReAttributionMetadata()
	if md["cost_view"] != "re-attribution" {
		t.Fatalf("expected cost_view re-attribution, got %q", md["cost_view"])
	}
	if md["sum_with_allocation"] != "false" {
		t.Fatalf("expected sum_with_allocation false, got %q", md["sum_with_allocation"])
	}
	if md["split_rule"] == "" {
		t.Fatal("expected the split_rule marker to be present")
	}
}

// TestSharedAndTargetNeverOverlap: a namespace listed both as shared and as a
// real namespace would have its cost counted twice, once in the pool and once
// as a target.
func TestSharedAndTargetNeverOverlap(t *testing.T) {
	cfg := makeConfig("", ocostsplitterplugin.MethodProportional)
	rows := []ocostsplitterplugin.AllocationRow{
		{Namespace: "kube-system", TotalCost: 100},
		{Namespace: "team-alpha", TotalCost: 300},
	}
	pool, targets, sources, err := ocostsplitterplugin.ComputeSplit(cfg, rows)
	if err != nil {
		t.Fatalf("ComputeSplit: %v", err)
	}
	for _, tgt := range targets {
		if _, shared := sources[tgt.Namespace]; shared {
			t.Fatalf("namespace %s is both a target and a shared source", tgt.Namespace)
		}
	}
	if pool != 100 {
		t.Fatalf("expected pool 100, got %v", pool)
	}
	if len(targets) != 1 || targets[0].Namespace != "team-alpha" {
		t.Fatalf("expected only team-alpha as a target, got %+v", targets)
	}
}

var _ = fmt.Sprintf // keep fmt available for future failure detail
