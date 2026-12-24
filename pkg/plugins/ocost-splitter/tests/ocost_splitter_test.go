package ocostsplitter_test

import (
	"testing"

	ocostsplitterplugin "github.com/opencost/opencost-plugins/pkg/plugins/ocost-splitter/ocostsplitterplugin"
	"github.com/opencost/opencost/core/pkg/model/pb"
)

func TestParseAllocations(t *testing.T) {
	resp := &pb.CustomCostResponse{
		Costs: []*pb.CustomCost{
			{
				Id:             "alloc-1",
				ResourceName:   "pod-1",
				Zone:           "cluster-1",
				BilledCost:     100.0,
				UsageQuantity:  4.0,
				Labels:         map[string]string{"namespace": "default", "pod": "pod-1", "container": "app"},
				ProviderId:     "provider-1",
				ChargeCategory: "compute",
				ResourceType:   "pod",
				UsageUnit:      "cpu",
				ListCost:       120.0,
				ListUnitPrice:  30.0,
			},
			{
				Id:             "alloc-2",
				ResourceName:   "pod-2",
				Zone:           "cluster-1",
				BilledCost:     200.0,
				UsageQuantity:  8.0,
				Labels:         map[string]string{"namespace": "default", "pod": "pod-2", "container": "app"},
				ProviderId:     "provider-2",
				ChargeCategory: "compute",
				ResourceType:   "pod",
				UsageUnit:      "cpu",
				ListCost:       240.0,
				ListUnitPrice:  30.0,
			},
		},
	}

	allocations, err := ocostsplitterplugin.ParseAllocations(resp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(allocations) != 2 {
		t.Fatalf("expected 2 allocations, got %d", len(allocations))
	}

	if allocations[0].Name != "pod-1" {
		t.Errorf("expected first allocation name pod-1, got %s", allocations[0].Name)
	}
	if allocations[0].Cost != 100.0 {
		t.Errorf("expected cost 100.0, got %f", allocations[0].Cost)
	}
	if allocations[0].Namespace != "default" {
		t.Errorf("expected namespace default, got %s", allocations[0].Namespace)
	}
	if allocations[1].Name != "pod-2" {
		t.Errorf("expected second allocation name pod-2, got %s", allocations[1].Name)
	}
	if allocations[1].Cost != 200.0 {
		t.Errorf("expected cost 200.0, got %f", allocations[1].Cost)
	}
}

func TestParseAllocationsNilResponse(t *testing.T) {
	_, err := ocostsplitterplugin.ParseAllocations(nil)
	if err == nil {
		t.Error("expected error for nil response")
	}
}

func TestParseAllocationsEmpty(t *testing.T) {
	resp := &pb.CustomCostResponse{Costs: []*pb.CustomCost{}}
	allocations, err := ocostsplitterplugin.ParseAllocations(resp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(allocations) != 0 {
		t.Errorf("expected 0 allocations, got %d", len(allocations))
	}
}

func TestBuildRows(t *testing.T) {
	allocations := []ocostsplitterplugin.Allocation{
		{
			Name:       "pod-1",
			Cost:       100.0,
			SharedCost: 50.0,
			Namespace:  "default",
			Pod:        "pod-1",
		},
		{
			Name:       "pod-2",
			Cost:       200.0,
			SharedCost: 100.0,
			Namespace:  "default",
			Pod:        "pod-2",
		},
	}

	rows := ocostsplitterplugin.BuildRows(allocations)
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}

	// Should be sorted by total cost descending (pod-2: 300 > pod-1: 150)
	if rows[0].Allocation != "pod-2" {
		t.Errorf("expected first row to be pod-2, got %s", rows[0].Allocation)
	}
	if rows[0].TotalCost != 300.0 {
		t.Errorf("expected total cost 300.0, got %f", rows[0].TotalCost)
	}
	if rows[1].Allocation != "pod-1" {
		t.Errorf("expected second row to be pod-1, got %s", rows[1].Allocation)
	}
	if rows[1].TotalCost != 150.0 {
		t.Errorf("expected total cost 150.0, got %f", rows[1].TotalCost)
	}
}

func TestBuildRowsEmpty(t *testing.T) {
	rows := ocostsplitterplugin.BuildRows([]ocostsplitterplugin.Allocation{})
	if len(rows) != 0 {
		t.Errorf("expected 0 rows, got %d", len(rows))
	}
}

func TestValidateRow(t *testing.T) {
	// Valid row
	validRow := ocostsplitterplugin.Row{Allocation: "pod-1", Cost: 100.0, SharedCost: 50.0}
	if err := ocostsplitterplugin.ValidateRow(validRow); err != nil {
		t.Errorf("expected no error for valid row, got %v", err)
	}

	// Negative cost
	negCostRow := ocostsplitterplugin.Row{Allocation: "pod-1", Cost: -1.0}
	if err := ocostsplitterplugin.ValidateRow(negCostRow); err == nil {
		t.Error("expected error for negative cost")
	}

	// Negative shared cost
	negSharedRow := ocostsplitterplugin.Row{Allocation: "pod-1", SharedCost: -1.0}
	if err := ocostsplitterplugin.ValidateRow(negSharedRow); err == nil {
		t.Error("expected error for negative shared cost")
	}

	// Empty allocation name
	emptyNameRow := ocostsplitterplugin.Row{Cost: 100.0}
	if err := ocostsplitterplugin.ValidateRow(emptyNameRow); err == nil {
		t.Error("expected error for empty allocation name")
	}
}

func TestSplitter(t *testing.T) {
	config := &ocostsplitterplugin.OcostSplitterConfig{
		SplitRatio: 0.5,
	}
	splitter := ocostsplitterplugin.NewSplitter(config)

	allocations := []ocostsplitterplugin.Allocation{
		{Name: "pod-1", Cost: 100.0},
		{Name: "pod-2", Cost: 200.0},
	}

	result, err := splitter.Split(allocations, 300.0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.TotalPool != 300.0 {
		t.Errorf("expected total pool 300.0, got %f", result.TotalPool)
	}

	// pod-1 should get 1/3 of split amount (100/300 * 150 = 50)
	// pod-2 should get 2/3 of split amount (200/300 * 150 = 100)
	if allocations[0].SharedCost != 50.0 {
		t.Errorf("expected pod-1 shared cost 50.0, got %f", allocations[0].SharedCost)
	}
	if allocations[1].SharedCost != 100.0 {
		t.Errorf("expected pod-2 shared cost 100.0, got %f", allocations[1].SharedCost)
	}

	if result.TotalSplit != 150.0 {
		t.Errorf("expected total split 150.0, got %f", result.TotalSplit)
	}

	if !splitter.IsHealthy() {
		t.Error("expected splitter to be healthy")
	}
}

func TestSplitterZeroPool(t *testing.T) {
	config := &ocostsplitterplugin.OcostSplitterConfig{SplitRatio: 0.5}
	splitter := ocostsplitterplugin.NewSplitter(config)

	allocations := []ocostsplitterplugin.Allocation{
		{Name: "pod-1", Cost: 100.0},
	}

	result, err := splitter.Split(allocations, 0.0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.TotalPool != 0.0 {
		t.Errorf("expected total pool 0.0, got %f", result.TotalPool)
	}
	if result.TotalSplit != 0.0 {
		t.Errorf("expected total split 0.0, got %f", result.TotalSplit)
	}
	if allocations[0].SharedCost != 0.0 {
		t.Errorf("expected shared cost 0.0, got %f", allocations[0].SharedCost)
	}
}

func TestSplitterEmptyAllocations(t *testing.T) {
	config := &ocostsplitterplugin.OcostSplitterConfig{SplitRatio: 0.5}
	splitter := ocostsplitterplugin.NewSplitter(config)

	result, err := splitter.Split([]ocostsplitterplugin.Allocation{}, 100.0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.TotalPool != 100.0 {
		t.Errorf("expected total pool 100.0, got %f", result.TotalPool)
	}
	if result.TotalSplit != 0.0 {
		t.Errorf("expected total split 0.0, got %f", result.TotalSplit)
	}
}

func TestSplitterNilConfig(t *testing.T) {
	splitter := ocostsplitterplugin.NewSplitter(nil)
	if !splitter.IsHealthy() {
		t.Error("expected splitter with nil config to start healthy")
	}

	_, err := splitter.Split([]ocostsplitterplugin.Allocation{}, 100.0)
	if err == nil {
		t.Error("expected error when splitter config is nil")
	}
}

func TestFilterByKey(t *testing.T) {
	allocations := []ocostsplitterplugin.Allocation{
		{Name: "pod-1", Namespace: "default"},
		{Name: "pod-2", Namespace: "kube-system"},
		{Name: "pod-3"},
	}

	filtered := ocostsplitterplugin.FilterByKey(allocations, "namespace")
	if len(filtered) != 2 {
		t.Errorf("expected 2 allocations with namespace, got %d", len(filtered))
	}

	// Filter by non-existent label
	filtered = ocostsplitterplugin.FilterByKey(allocations, "nonexistent")
	if len(filtered) != 0 {
		t.Errorf("expected 0 allocations with nonexistent label, got %d", len(filtered))
	}
}

func TestFilterByPrefix(t *testing.T) {
	rows := []ocostsplitterplugin.Row{
		{Allocation: "pod-1", TotalCost: 100.0},
		{Allocation: "pod-2", TotalCost: 200.0},
		{Allocation: "service-1", TotalCost: 50.0},
	}

	filtered := ocostsplitterplugin.FilterByPrefix(rows, "pod")
	if len(filtered) != 2 {
		t.Errorf("expected 2 rows with prefix 'pod', got %d", len(filtered))
	}

	filtered = ocostsplitterplugin.FilterByPrefix(rows, "nonexistent")
	if len(filtered) != 0 {
		t.Errorf("expected 0 rows with prefix 'nonexistent', got %d", len(filtered))
	}
}

func TestAggregateByNamespace(t *testing.T) {
	rows := []ocostsplitterplugin.Row{
		{Allocation: "pod-1", Namespace: "default", TotalCost: 100.0},
		{Allocation: "pod-2", Namespace: "default", TotalCost: 200.0},
		{Allocation: "pod-3", Namespace: "kube-system", TotalCost: 50.0},
		{Allocation: "pod-4", TotalCost: 75.0}, // unattributed
	}

	agg := ocostsplitterplugin.AggregateByNamespace(rows)
	if agg["default"] != 300.0 {
		t.Errorf("expected default namespace total 300.0, got %f", agg["default"])
	}
	if agg["kube-system"] != 50.0 {
		t.Errorf("expected kube-system total 50.0, got %f", agg["kube-system"])
	}
	if agg["unattributed"] != 75.0 {
		t.Errorf("expected unattributed total 75.0, got %f", agg["unattributed"])
	}
}

func TestSplitterHealthCheck(t *testing.T) {
	config := &ocostsplitterplugin.OcostSplitterConfig{
		SplitRatio: 1.5, // invalid: > 1
	}
	splitter := ocostsplitterplugin.NewSplitter(config)

	splitter.CheckHealth()
	if splitter.IsHealthy() {
		t.Error("expected splitter to be unhealthy with invalid split ratio")
	}

	if splitter.LastError() == nil {
		t.Error("expected last error to be set")
	}

	// Fix the config
	config.SplitRatio = 0.5
	splitter.CheckHealth()
	if !splitter.IsHealthy() {
		t.Error("expected splitter to be healthy after fixing config")
	}
}

func TestAllocationLabel(t *testing.T) {
	alloc := &ocostsplitterplugin.Allocation{
		Namespace: "default",
		Pod:       "pod-1",
		Container: "app",
	}

	if alloc.Label("namespace") != "default" {
		t.Errorf("expected namespace label 'default', got %s", alloc.Label("namespace"))
	}
	if alloc.Label("pod") != "pod-1" {
		t.Errorf("expected pod label 'pod-1', got %s", alloc.Label("pod"))
	}
	if alloc.Label("container") != "app" {
		t.Errorf("expected container label 'app', got %s", alloc.Label("container"))
	}
	if alloc.Label("nonexistent") != "" {
		t.Errorf("expected empty for nonexistent label, got %s", alloc.Label("nonexistent"))
	}
}

func TestAllocationMarshalJSON(t *testing.T) {
	alloc := ocostsplitterplugin.Allocation{
		ID:         "alloc-1",
		Name:       "pod-1",
		Cost:       100.0,
		SharedCost: 50.0,
		Namespace:  "default",
	}

	data, err := alloc.MarshalJSON()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if string(data) == "" {
		t.Error("expected non-empty JSON")
	}

	// Verify key fields are present
	if !contains(string(data), `"name":"pod-1"`) {
		t.Errorf("expected name field in JSON")
	}
	if !contains(string(data), `"cost":100`) {
		t.Errorf("expected cost field in JSON")
	}
	if !contains(string(data), `"shared_cost":50`) {
		t.Errorf("expected shared_cost field in JSON")
	}
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
