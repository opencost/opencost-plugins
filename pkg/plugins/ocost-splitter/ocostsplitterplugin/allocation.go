package ocostsplitter

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/opencost/opencost/core/pkg/model/pb"
)

// Allocation represents a parsed OpenCost allocation with cost fields
type Allocation struct {
	ID          string
	Name        string
	Cluster     string
	Namespace   string
	Controller  string
	Pod         string
	Container   string
	Node        string
	Service     string
	Deployment  string
	DaemonSet   string
	ReplicaSet  string
	StatefulSet string
	Job         string
	Cost        float64
	CPU         float64
	GPU         float64
	RAM         float64
	PVC         float64
	Network     float64
	SharedCost  float64
}

// ParseAllocations parses a CustomCostResponse into a slice of Allocation structs
func ParseAllocations(resp *pb.CustomCostResponse) ([]Allocation, error) {
	if resp == nil {
		return nil, fmt.Errorf("response is nil")
	}

	allocations := make([]Allocation, 0, len(resp.Costs))

	for _, cost := range resp.Costs {
		if cost == nil {
			continue
		}

		alloc := Allocation{
			ID:          cost.Id,
			Name:        cost.ResourceName,
			Cluster:     cost.Zone,
			Namespace:   cost.Labels["namespace"],
			Controller:  cost.Labels["controller"],
			Pod:         cost.Labels["pod"],
			Container:   cost.Labels["container"],
			Node:        cost.Labels["node"],
			Service:     cost.Labels["service"],
			Deployment:  cost.Labels["deployment"],
			DaemonSet:   cost.Labels["daemonset"],
			ReplicaSet:  cost.Labels["replicaset"],
			StatefulSet: cost.Labels["statefulset"],
			Job:         cost.Labels["job"],
			Cost:        float64(cost.BilledCost),
			CPU:         float64(cost.UsageQuantity),
		}

		allocations = append(allocations, alloc)
	}

	sort.Slice(allocations, func(i, j int) bool {
		return allocations[i].Name < allocations[j].Name
	})

	return allocations, nil
}

// FilterByKey returns allocations that have a non-empty value for the given label key
func FilterByKey(allocations []Allocation, key string) []Allocation {
	result := make([]Allocation, 0)
	for _, alloc := range allocations {
		if alloc.Label(key) != "" {
			result = append(result, alloc)
		}
	}
	return result
}

// Label returns the label value for the given key
func (a *Allocation) Label(key string) string {
	switch strings.ToLower(key) {
	case "namespace":
		return a.Namespace
	case "controller":
		return a.Controller
	case "pod":
		return a.Pod
	case "container":
		return a.Container
	case "node":
		return a.Node
	case "service":
		return a.Service
	case "deployment":
		return a.Deployment
	case "daemonset":
		return a.DaemonSet
	case "replicaset":
		return a.ReplicaSet
	case "statefulset":
		return a.StatefulSet
	case "job":
		return a.Job
	default:
		return ""
	}
}

// MarshalJSON implements custom JSON marshaling for Allocation
func (a Allocation) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID          string  `json:"id"`
		Name        string  `json:"name"`
		Cluster     string  `json:"cluster"`
		Namespace   string  `json:"namespace"`
		Controller  string  `json:"controller"`
		Pod         string  `json:"pod"`
		Container   string  `json:"container"`
		Node        string  `json:"node"`
		Service     string  `json:"service"`
		Deployment  string  `json:"deployment"`
		DaemonSet   string  `json:"daemonset"`
		ReplicaSet  string  `json:"replicaset"`
		StatefulSet string  `json:"statefulset"`
		Job         string  `json:"job"`
		Cost        float64 `json:"cost"`
		CPU         float64 `json:"cpu"`
		GPU         float64 `json:"gpu"`
		RAM         float64 `json:"ram"`
		PVC         float64 `json:"pvc"`
		Network     float64 `json:"network"`
		SharedCost  float64 `json:"shared_cost"`
	}{
		ID:          a.ID,
		Name:        a.Name,
		Cluster:     a.Cluster,
		Namespace:   a.Namespace,
		Controller:  a.Controller,
		Pod:         a.Pod,
		Container:   a.Container,
		Node:        a.Node,
		Service:     a.Service,
		Deployment:  a.Deployment,
		DaemonSet:   a.DaemonSet,
		ReplicaSet:  a.ReplicaSet,
		StatefulSet: a.StatefulSet,
		Job:         a.Job,
		Cost:        a.Cost,
		CPU:         a.CPU,
		GPU:         a.GPU,
		RAM:         a.RAM,
		PVC:         a.PVC,
		Network:     a.Network,
		SharedCost:  a.SharedCost,
	})
}
