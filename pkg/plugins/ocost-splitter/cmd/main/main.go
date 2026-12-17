package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonconfig "github.com/opencost/opencost-plugins/pkg/common/config"
	ocostsplitterplugin "github.com/opencost/opencost-plugins/pkg/plugins/ocost-splitter/ocostsplitterplugin"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"github.com/opencost/opencost/core/pkg/opencost"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
)

// handshakeConfig is used to do a basic handshake between the plugin and
// the OpenCost host. A failure here produces a friendly error instead of
// a silent hang.
var handshakeConfig = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "PLUGIN_NAME",
	MagicCookieValue: "ocost-splitter",
}

// OcostSplitterSource implements the CustomCostSource interface.
// It reads the shared/unattributed pool from the OpenCost allocation API,
// splits it across the namespaces that ran work in the window using one of
// four written methods, and returns FOCUS rows OpenCost can ingest.
type OcostSplitterSource struct {
	Config ocostsplitterplugin.Config
	Client *http.Client
}

// NewOcostSplitterSource builds the source from a parsed config with
// family defaults applied. It fails on a config it can never honour: an unknown
// split method or log level is a typo, and surfacing it once here beats an
// error on every window the host asks for.
func NewOcostSplitterSource(cfg ocostsplitterplugin.Config) (*OcostSplitterSource, error) {
	if cfg.OpencostAPIAddress == "" {
		cfg.OpencostAPIAddress = "http://opencost.opencost:9003"
	}
	if cfg.SplitMethod == "" {
		cfg.SplitMethod = ocostsplitterplugin.MethodProportional
	}
	if len(cfg.SharedNamespaces) == 0 {
		cfg.SharedNamespaces = ocostsplitterplugin.DefaultSharedNamespaces
	}
	if cfg.Currency == "" {
		cfg.Currency = "USD"
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid ocost-splitter config: %w", err)
	}
	if err := log.SetLogLevel(cfg.LogLevel); err != nil {
		return nil, fmt.Errorf("invalid ocost-splitter config: %w", err)
	}
	return &OcostSplitterSource{
		Config: cfg,
		Client: &http.Client{Timeout: 60 * time.Second},
	}, nil
}

// GetCustomCosts implements the CustomCostSource interface. OpenCost calls
// this with a window and resolution; the plugin returns FOCUS rows with the
// shared pool split per namespace.
func (s *OcostSplitterSource) GetCustomCosts(req *pb.CustomCostRequest) []*pb.CustomCostResponse {
	results := []*pb.CustomCostResponse{}

	targets, err := opencost.GetWindows(req.Start.AsTime(), req.End.AsTime(), req.Resolution.AsDuration())
	if err != nil {
		log.Errorf("error getting windows: %v", err)
		results = append(results, errorResponse(err, s.Config.Currency))
		return results
	}

	for _, w := range targets {
		if w.Start().After(time.Now().UTC()) {
			log.Debugf("skipping future window %v", w)
			continue
		}
		results = append(results, s.getSplitCostsForWindow(w))
	}
	return results
}

func (s *OcostSplitterSource) getSplitCostsForWindow(w opencost.Window) *pb.CustomCostResponse {
	ccResp := boilerplateResponse(w, s.Config.Currency)

	rows, err := ocostsplitterplugin.FetchAllocations(
		s.Config.OpencostAPIAddress, *w.Start(), *w.End(), s.Client)
	if err != nil {
		log.Errorf("error fetching allocations: %v", err)
		ccResp.Errors = append(ccResp.Errors, err.Error())
		return &ccResp
	}

	// Split the pool: shared namespaces' totalCost becomes the pool, the
	// remaining namespaces are the targets, and proportional weight is each
	// namespace's own total cost. That logic lives in the plugin package so a
	// test can drive the whole path, response shape included.
	pool, targets, sources, err := ocostsplitterplugin.ComputeSplit(s.Config, rows)
	if err != nil {
		ccResp.Errors = append(ccResp.Errors, err.Error())
		return &ccResp
	}

	method := s.Config.SplitMethod
	if method == ocostsplitterplugin.MethodWeighted {
		for _, tgt := range targets {
			if tgt.Weight == 0 {
				log.Warnf("namespace %s has no entry in %s; it will carry no share of the shared pool",
					tgt.Namespace, s.Config.WeightsFile)
			}
		}
	}

	if pool <= 0 {
		log.Debugf("no shared pool for window %v; nothing to split", w)
		return &ccResp
	}
	if len(targets) == 0 {
		ccResp.Errors = append(ccResp.Errors,
			"no attributed namespaces found; cannot split the shared pool")
		return &ccResp
	}

	allocs, err := ocostsplitterplugin.SplitShared(pool, targets, method)
	if err != nil {
		ccResp.Errors = append(ccResp.Errors, err.Error())
		return &ccResp
	}

	rowsOut := ocostsplitterplugin.BuildRows(
		*w.Start(), *w.End(), s.Config.Currency, method, sources, allocs)

	for _, row := range rowsOut {
		ccResp.Costs = append(ccResp.Costs, &pb.CustomCost{
			Zone:           "",
			AccountName:    "cluster",
			ChargeCategory: "usage",
			Description:    row.Description,
			ResourceName:   row.Namespace,
			ResourceType:   "kubernetes-namespace",
			Id:             row.ID,
			ProviderId:     fmt.Sprintf("ocost-splitter/%s", row.Namespace),
			Labels:         row.Labels,
			BilledCost:     float32(row.BilledCost),
		})
	}

	log.Debugf("split %f across %d namespaces using %s", pool, len(allocs), method)
	return &ccResp
}

// boilerplateResponse builds the response envelope. currency is the configured
// billing currency and belongs on the envelope as well as in the description:
// a EUR deployment whose amounts are labelled USD is a silent reporting error.
func boilerplateResponse(w opencost.Window, currency string) pb.CustomCostResponse {
	return pb.CustomCostResponse{
		Metadata:   ocostsplitterplugin.ReAttributionMetadata(),
		CostSource: "finops",
		Domain:     "ocost-splitter",
		Version:    "v1",
		Currency:   currency,
		Start:      timestamppb.New(*w.Start()),
		End:        timestamppb.New(*w.End()),
		Errors:     []string{},
		Costs:      []*pb.CustomCost{},
	}
}

func errorResponse(err error, currency string) *pb.CustomCostResponse {
	return &pb.CustomCostResponse{
		CostSource: "finops",
		Domain:     "ocost-splitter",
		Version:    "v1",
		Currency:   currency,
		Errors:     []string{err.Error()},
		Costs:      []*pb.CustomCost{},
	}
}

func main() {
	configFile, err := commonconfig.GetConfigFilePath()
	if err != nil {
		log.Fatalf("error opening config file: %v", err)
	}

	cfgBytes, err := os.ReadFile(configFile)
	if err != nil {
		log.Fatalf("error reading config file: %v", err)
	}

	var cfg ocostsplitterplugin.Config
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		log.Fatalf("error parsing config: %v", err)
	}

	source, err := NewOcostSplitterSource(cfg)
	if err != nil {
		log.Fatalf("error building plugin source: %v", err)
	}

	var pluginMap = map[string]plugin.Plugin{
		"CustomCostSource": &ocplugin.CustomCostPlugin{Impl: source},
	}

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: handshakeConfig,
		Plugins:         pluginMap,
		GRPCServer:      plugin.DefaultGRPCServer,
	})
}
