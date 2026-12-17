package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hashicorp/go-plugin"
	commonconfig "github.com/opencost/opencost-plugins/pkg/common/config"
	fastlyplugin "github.com/opencost/opencost-plugins/pkg/plugins/fastly/fastlyplugin"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"github.com/opencost/opencost/core/pkg/opencost"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
)

const fastlyAPIBaseURL = "https://api.fastly.com"

var handshakeConfig = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "PLUGIN_NAME",
	MagicCookieValue: "fastly",
}

type FastlyCostSource struct {
	client      *http.Client
	rateLimiter *rate.Limiter
	config      *fastlyplugin.FastlyConfig
}

func (d *FastlyCostSource) GetCustomCosts(req *pb.CustomCostRequest) []*pb.CustomCostResponse {
	results := []*pb.CustomCostResponse{}

	targets, err := opencost.GetWindows(req.Start.AsTime(), req.End.AsTime(), req.Resolution.AsDuration())
	if err != nil {
		log.Errorf("error getting windows: %v", err)
		errResp := pb.CustomCostResponse{
			Errors: []string{fmt.Sprintf("error getting windows: %v", err)},
		}
		results = append(results, &errResp)
		return results
	}

	// Fastly billing is monthly, so we only support monthly resolution
	if req.Resolution.AsDuration() != 24*30*time.Hour && req.Resolution.AsDuration() != 720*time.Hour {
		log.Infof("fastly plugin only supports monthly resolution, got %v", req.Resolution.AsDuration())
		return results
	}

	for _, target := range targets {
		if target.Start().After(time.Now().UTC()) {
			log.Debugf("skipping future window %v", target)
			continue
		}

		log.Debugf("fetching Fastly costs for window %v", target)
		result := d.getFastlyCostsForWindow(target)
		results = append(results, result)
	}

	return results
}

func main() {
	configFile, err := commonconfig.GetConfigFilePath()
	if err != nil {
		log.Fatalf("error opening config file: %v", err)
	}

	fastlyConfig, err := getFastlyConfig(configFile)
	if err != nil {
		log.Fatalf("error building Fastly config: %v", err)
	}
	log.SetLogLevel(fastlyConfig.LogLevel)

	// Fastly API allows 1000 requests per hour, be conservative
	rateLimiter := rate.NewLimiter(rate.Every(3600/1000*time.Second), 10)

	fastlyCostSrc := FastlyCostSource{
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
		rateLimiter: rateLimiter,
		config:      fastlyConfig,
	}

	var pluginMap = map[string]plugin.Plugin{
		"CustomCostSource": &ocplugin.CustomCostPlugin{Impl: &fastlyCostSrc},
	}

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: handshakeConfig,
		Plugins:         pluginMap,
		GRPCServer:      plugin.DefaultGRPCServer,
	})
}

func boilerplateFastlyCustomCost(win opencost.Window) pb.CustomCostResponse {
	return pb.CustomCostResponse{
		Metadata:   map[string]string{"api_client_version": "v1"},
		CostSource: "CDN",
		Domain:     "fastly",
		Version:    "v1",
		Currency:   "USD",
		Start:      timestamppb.New(*win.Start()),
		End:        timestamppb.New(*win.End()),
		Errors:     []string{},
		Costs:      []*pb.CustomCost{},
	}
}

func (d *FastlyCostSource) getFastlyCostsForWindow(window opencost.Window) *pb.CustomCostResponse {
	ccResp := boilerplateFastlyCustomCost(window)

	// Fetch invoices for the window's month
	invoices, err := d.getInvoicesForMonth(window.Start().UTC())
	if err != nil {
		ccResp.Errors = append(ccResp.Errors, fmt.Sprintf("error getting Fastly invoices: %v", err))
		return &ccResp
	}

	if len(invoices) == 0 {
		log.Debugf("no invoices found for window %v", window)
		return &ccResp
	}

	customCosts := d.buildCustomCosts(invoices, window)
	ccResp.Costs = customCosts

	return &ccResp
}

func (d *FastlyCostSource) getInvoicesForMonth(monthStart time.Time) ([]fastlyplugin.Invoice, error) {
	// Fastly invoices are monthly. Fetch all invoices and filter by month.
	// The API returns paginated results.
	var allInvoices []fastlyplugin.Invoice
	page := 1
	perPage := 100

	for {
		invoices, err := d.fetchInvoicesPage(page, perPage)
		if err != nil {
			return nil, err
		}

		if len(invoices.Data) == 0 {
			break
		}

		for _, inv := range invoices.Data {
			invDate := inv.InvoiceDate.UTC()
			// Check if invoice falls in the target month
			if invDate.Year() == monthStart.Year() && invDate.Month() == monthStart.Month() {
				allInvoices = append(allInvoices, inv)
			}
		}

		// If we've gone past the target month, we can stop
		if len(invoices.Data) > 0 {
			lastInvDate := invoices.Data[len(invoices.Data)-1].InvoiceDate.UTC()
			if lastInvDate.Year() < monthStart.Year() || (lastInvDate.Year() == monthStart.Year() && lastInvDate.Month() < monthStart.Month()) {
				break
			}
		}

		if invoices.Links.Next == "" {
			break
		}
		page++
	}

	return allInvoices, nil
}

func (d *FastlyCostSource) fetchInvoicesPage(page, perPage int) (*fastlyplugin.InvoicesResponse, error) {
	if err := d.rateLimiter.Wait(context.Background()); err != nil {
		return nil, fmt.Errorf("rate limiter error: %w", err)
	}

	params := url.Values{}
	params.Set("page[number]", strconv.Itoa(page))
	params.Set("page[size]", strconv.Itoa(perPage))

	reqURL := fmt.Sprintf("%s/account/billing/invoices?%s", fastlyAPIBaseURL, params.Encode())

	req, err := http.NewRequestWithContext(context.Background(), "GET", reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Fastly-Key", d.config.APIToken)

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, string(body))
	}

	var invoicesResp fastlyplugin.InvoicesResponse
	if err := json.Unmarshal(body, &invoicesResp); err != nil {
		return nil, fmt.Errorf("unmarshaling response: %w", err)
	}

	return &invoicesResp, nil
}

func (d *FastlyCostSource) buildCustomCosts(invoices []fastlyplugin.Invoice, window opencost.Window) []*pb.CustomCost {
	var customCosts []*pb.CustomCost

	for _, inv := range invoices {
		for _, item := range inv.LineItems {
			if item.Amount == 0 {
				continue
			}

			serviceID := item.ServiceID
			if serviceID == "" {
				serviceID = "unknown"
			}

			extendedAttrs := pb.CustomCostExtendedAttributes{
				SubAccountId: strPtr(serviceID),
			}

			cc := pb.CustomCost{
				BilledCost:         float32(item.Amount),
				ChargeCategory:     "Usage",
				Description:        fmt.Sprintf("Fastly %s", item.Description),
				ResourceName:       item.Description,
				ResourceType:       "CDN Service",
				Id:                 fmt.Sprintf("%s-%s", inv.ID, item.Description),
				ProviderId:         fmt.Sprintf("fastly/%s/%s", serviceID, item.Description),
				UsageQuantity:      float32(item.Quantity),
				UsageUnit:          "units",
				ExtendedAttributes: &extendedAttrs,
			}

			customCosts = append(customCosts, &cc)
		}
	}

	return customCosts
}

func strPtr(s string) *string {
	return &s
}

func getFastlyConfig(configFile string) (*fastlyplugin.FastlyConfig, error) {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	var config fastlyplugin.FastlyConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("unmarshaling config: %w", err)
	}

	if config.APIToken == "" {
		return nil, fmt.Errorf("fastly_api_token is required in config")
	}

	if config.LogLevel == "" {
		config.LogLevel = "info"
	}

	return &config, nil
}
