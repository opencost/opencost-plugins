package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/hashicorp/go-plugin"
	commonconfig "github.com/opencost/opencost-plugins/pkg/common/config"
	ocostsplitterplugin "github.com/opencost/opencost-plugins/pkg/plugins/ocost-splitter/ocostsplitterplugin"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"github.com/opencost/opencost/core/pkg/opencost"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// handshakeConfigs are used to just do a basic handshake between
// a plugin and host. If the handshake fails, a user friendly error is shown.
// This prevents users from executing bad plugins or executing a plugin
// directory. It is a UX feature, not a security feature.
var handshakeConfig = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "PLUGIN_NAME",
	MagicCookieValue: "ocost-splitter",
}

// Implementation of CustomCostSource
type OcostSplitterCostSource struct {
	splitter *ocostsplitterplugin.Splitter
	config   *ocostsplitterplugin.OcostSplitterConfig
	ctx      context.Context
}

func (o *OcostSplitterCostSource) GetCustomCosts(req *pb.CustomCostRequest) []*pb.CustomCostResponse {
	results := []*pb.CustomCostResponse{}

	if req == nil {
		errResp := pb.CustomCostResponse{
			Errors: []string{"request is nil"},
		}
		results = append(results, &errResp)
		return results
	}

	targets, err := opencost.GetWindows(req.Start.AsTime(), req.End.AsTime(), req.Resolution.AsDuration())
	if err != nil {
		log.Errorf("error getting windows: %v", err)
		errResp := pb.CustomCostResponse{
			Errors: []string{fmt.Sprintf("error getting windows: %v", err)},
		}
		results = append(results, &errResp)
		return results
	}

	for _, target := range targets {
		// skip future windows
		if target.Start().After(time.Now().UTC()) {
			log.Debugf("skipping future window %v", target)
			continue
		}

		log.Debugf("processing ocost-splitter window %v", target)
		result := o.processWindow(target)
		results = append(results, &result)
	}

	return results
}

func (o *OcostSplitterCostSource) processWindow(window opencost.Window) pb.CustomCostResponse {
	ccResp := pb.CustomCostResponse{
		Metadata:   map[string]string{"api_client_version": "v1"},
		CostSource: "cost_splitting",
		Domain:     "ocost-splitter",
		Version:    "v1",
		Currency:   "USD",
		Start:      timestamppb.New(*window.Start()),
		End:        timestamppb.New(*window.End()),
		Errors:     []string{},
		Costs:      []*pb.CustomCost{},
	}

	return ccResp
}

func main() {
	configFile, err := commonconfig.GetConfigFilePath()
	if err != nil {
		log.Fatalf("error opening config file: %v", err)
	}

	config, err := getOcostSplitterConfig(configFile)
	if err != nil {
		log.Fatalf("error building ocost-splitter config: %v", err)
	}

	log.SetLogLevel(config.LogLevel)

	splitter := ocostsplitterplugin.NewSplitter(config)

	splitter.Start(context.Background())
	defer splitter.Stop()

	costSrc := &OcostSplitterCostSource{
		splitter: splitter,
		config:   config,
		ctx:      context.Background(),
	}

	// pluginMap is the map of plugins we can dispense.
	var pluginMap = map[string]plugin.Plugin{
		"CustomCostSource": &ocplugin.CustomCostPlugin{Impl: costSrc},
	}

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: handshakeConfig,
		Plugins:         pluginMap,
		GRPCServer:      plugin.DefaultGRPCServer,
	})
}

func getOcostSplitterConfig(configFilePath string) (*ocostsplitterplugin.OcostSplitterConfig, error) {
	var result ocostsplitterplugin.OcostSplitterConfig
	bytes, err := os.ReadFile(configFilePath)
	if err != nil {
		return nil, fmt.Errorf("error reading config file for ocost-splitter config @ %s: %v", configFilePath, err)
	}

	if err := json.Unmarshal(bytes, &result); err != nil {
		return nil, fmt.Errorf("error marshaling json into ocost-splitter config %v", err)
	}

	if result.LogLevel == "" {
		result.LogLevel = "info"
	}
	if result.SplitRatio == 0 {
		result.SplitRatio = 0.5
	}

	return &result, nil
}
