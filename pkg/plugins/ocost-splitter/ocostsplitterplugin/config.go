package ocostsplitter

type OcostSplitterConfig struct {
	SplitRatio    float64 `json:"split_ratio"`
	PoolCostKey   string  `json:"pool_cost_key"`
	TargetCostKey string  `json:"target_cost_key"`
	LogLevel      string  `json:"log_level"`
}
