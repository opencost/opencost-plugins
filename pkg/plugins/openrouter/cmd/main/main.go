package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/hashicorp/go-plugin"
	commonconfig "github.com/opencost/opencost-plugins/pkg/common/config"
	openrouterplugin "github.com/opencost/opencost-plugins/pkg/plugins/openrouter/openrouterplugin"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var handshakeConfig = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "PLUGIN_NAME",
	MagicCookieValue: "openrouter",
}

const (
	oneDay      = 24 * time.Hour
	historyDays = 30 // completed UTC days the activity API keeps
	callTimeout = 5 * time.Minute
	unknown     = "unknown" // stands in for a name the API left out
)

type OpenRouterCostSource struct {
	client      *openrouterplugin.Client
	now         func() time.Time
	callTimeout time.Duration
}

func newCostSource(managementKey string, opts ...openrouter.SDKOption) *OpenRouterCostSource {
	return &OpenRouterCostSource{
		client:      openrouterplugin.NewClient(managementKey, opts...),
		now:         time.Now,
		callTimeout: callTimeout,
	}
}

// GetCustomCosts returns one response per completed day. A day it leaves out or
// reports an error for keeps whatever OpenCost has already stored.
func (s *OpenRouterCostSource) GetCustomCosts(req *pb.CustomCostRequest) []*pb.CustomCostResponse {
	results := []*pb.CustomCostResponse{}

	// Checked first: OpenCost also asks for hourly costs, every hour.
	if resolution := req.GetResolution().AsDuration(); resolution != oneDay {
		log.Debugf("openrouter plugin only supports daily resolution, not %s", resolution)
		return results
	}
	// A nil timestamp would read as 1970.
	if req.GetStart() == nil || req.GetEnd() == nil {
		log.Debugf("openrouter request has no start or end")
		return results
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.callTimeout)
	defer cancel()

	today := s.now().UTC().Truncate(oneDay)
	oldest := today.AddDate(0, 0, -historyDays)
	days := eligibleDays(req.GetStart().AsTime(), req.GetEnd().AsTime(), oldest, today)
	if len(days) == 0 {
		log.Debugf("openrouter request has no completed day in the last %d", historyDays)
	}

	for _, day := range days {
		items, err := s.client.GetActivity(ctx, day)
		if day.Equal(oldest) && outsideHistory(items, err) {
			log.Debugf("openrouter has nothing for %s, leaving it out", day.Format(time.DateOnly))
			continue
		}
		results = append(results, buildResponse(day, items, err))

		// A rejected key fails every other day the same way.
		if code := statusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
			break
		}
	}
	return results
}

// eligibleDays returns the whole UTC days inside [start, end) and [oldest, today).
func eligibleDays(start, end, oldest, today time.Time) []time.Time {
	first := start.UTC().Truncate(oneDay)
	if first.Before(start) {
		first = first.Add(oneDay)
	}
	if first.Before(oldest) {
		first = oldest
	}

	var days []time.Time
	for day := first; day.Before(today) && !day.Add(oneDay).After(end); day = day.Add(oneDay) {
		days = append(days, day)
	}
	return days
}

// outsideHistory matches the ways the API may answer for the oldest day, which can
// be just outside what it keeps. An empty response would erase that stored day.
func outsideHistory(items []components.ActivityItem, err error) bool {
	if err == nil {
		return len(items) == 0
	}
	code := statusCode(err)
	return code == http.StatusBadRequest || code == http.StatusNotFound
}

// statusCode is 0 if err is not from an HTTP status.
func statusCode(err error) int {
	var status *openrouterplugin.StatusError
	if errors.As(err, &status) {
		return status.Code
	}
	return 0
}

func buildResponse(day time.Time, items []components.ActivityItem, err error) *pb.CustomCostResponse {
	resp := &pb.CustomCostResponse{
		CostSource: "AI",
		Domain:     "openrouter",
		Version:    "v1",
		Currency:   "USD",
		Start:      timestamppb.New(day),
		End:        timestamppb.New(day.Add(oneDay)),
	}
	if err != nil {
		resp.Errors = []string{fmt.Sprintf("error getting openrouter activity for %v", err)}
		return resp
	}

	costs, byokUSD := buildCosts(day, items)
	if byokUSD > 0 {
		log.Infof("openrouter %s: %.6f USD of BYOK spend is excluded, the upstream provider bills it", day.Format(time.DateOnly), byokUSD)
	}
	resp.Costs = costs
	return resp
}

// named fills in the names the API left out.
func named(item components.ActivityItem) components.ActivityItem {
	workspace := unknown
	if id := item.WorkspaceID; id != nil && *id != "" {
		workspace = *id
	}
	item.WorkspaceID = &workspace
	item.ProviderName = cmp.Or(item.ProviderName, unknown)
	item.EndpointID = cmp.Or(item.EndpointID, unknown)
	// The model first, while an empty permaslug is still empty.
	item.Model = cmp.Or(item.Model, item.ModelPermaslug, unknown)
	item.ModelPermaslug = cmp.Or(item.ModelPermaslug, unknown)
	return item
}

// buildCosts maps one day's rows. byokUSD covers every row, including those that give no cost.
func buildCosts(day time.Time, items []components.ActivityItem) (costs []*pb.CustomCost, byokUSD float64) {
	date := day.Format(time.DateOnly)
	provider := "OpenRouter"

	for _, item := range items {
		byokUSD += item.BYOKUsageInference
		// OpenCost leaves zero-cost rows out of every query.
		if item.Usage <= 0 {
			continue
		}
		item = named(item)

		costs = append(costs, &pb.CustomCost{
			// Rows are unique per date, model and endpoint, and split by workspace.
			Id: strings.Join([]string{"openrouter", date, *item.WorkspaceID, item.EndpointID,
				item.ProviderName, item.Model, item.ModelPermaslug}, "|"),
			AccountName:    *item.WorkspaceID,
			ResourceType:   "AI Model",
			ResourceName:   item.Model,
			ProviderId:     item.ProviderName + "/" + item.ModelPermaslug,
			Description:    "OpenRouter usage via " + item.ProviderName,
			ChargeCategory: "Usage",
			BilledCost:     float32(item.Usage),
			UsageQuantity:  float32(item.PromptTokens + item.CompletionTokens),
			UsageUnit:      "tokens",
			ExtendedAttributes: &pb.CustomCostExtendedAttributes{
				Provider:     &provider,
				Publisher:    &item.ProviderName,
				SubAccountId: item.WorkspaceID,
				SkuId:        &item.ModelPermaslug,
			},
		})
	}
	return costs, byokUSD
}

func main() {
	configFile, err := commonconfig.GetConfigFilePath()
	if err != nil {
		log.Fatalf("error opening config file: %v", err)
	}

	config, err := getOpenRouterConfig(configFile)
	if err != nil {
		log.Fatalf("error building OpenRouter config: %v", err)
	}
	if err := log.SetLogLevel(config.LogLevel); err != nil {
		log.Fatalf("error setting log level: %v", err)
	}

	var pluginMap = map[string]plugin.Plugin{
		"CustomCostSource": &ocplugin.CustomCostPlugin{Impl: newCostSource(config.ManagementKey)},
	}

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: handshakeConfig,
		Plugins:         pluginMap,
		GRPCServer:      plugin.DefaultGRPCServer,
	})
}

func getOpenRouterConfig(configFilePath string) (*openrouterplugin.OpenRouterConfig, error) {
	var result openrouterplugin.OpenRouterConfig
	bytes, err := os.ReadFile(configFilePath)
	if err != nil {
		return nil, fmt.Errorf("error reading config file for openrouter config @ %s: %w", configFilePath, err)
	}
	if err := json.Unmarshal(bytes, &result); err != nil {
		return nil, fmt.Errorf("error unmarshaling json into openrouter config: %w", err)
	}

	result.ManagementKey = strings.TrimSpace(result.ManagementKey)
	if result.ManagementKey == "" {
		return nil, fmt.Errorf("openrouter_management_key is empty in %s", configFilePath)
	}
	if result.LogLevel == "" {
		result.LogLevel = "info"
	}

	return &result, nil
}
