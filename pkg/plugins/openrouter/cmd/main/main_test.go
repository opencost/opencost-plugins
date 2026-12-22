package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	openrouterplugin "github.com/opencost/opencost-plugins/pkg/plugins/openrouter/openrouterplugin"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	testNow = time.Date(2026, 12, 15, 13, 30, 0, 0, time.UTC)
	today   = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
)

// daysAgo is midnight UTC, n days before the fixed today.
func daysAgo(n int) time.Time {
	return today.AddDate(0, 0, -n)
}

// recorder keeps the days a test server was asked for.
type recorder struct {
	mu    sync.Mutex
	dates []string
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.dates)
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, date string)

func newTestSource(t *testing.T, handler handlerFunc) (*OpenRouterCostSource, *recorder) {
	t.Helper()
	rec := &recorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		rec.mu.Lock()
		rec.dates = append(rec.dates, date)
		rec.mu.Unlock()
		handler(w, r, date)
	}))
	t.Cleanup(server.Close)

	return &OpenRouterCostSource{
		client: &openrouterplugin.Client{
			BaseURL:       server.URL,
			ManagementKey: "test-key",
			HTTPClient:    server.Client(),
			Limiter:       rate.NewLimiter(rate.Inf, 0),
			RetryWait:     time.Millisecond,
		},
		now:         func() time.Time { return testNow },
		callTimeout: time.Minute,
	}, rec
}

func writeRow(w http.ResponseWriter, date string) {
	_, _ = fmt.Fprintf(w, `{"data":[{"date":%q,"workspace_id":"w","provider_name":"p","endpoint_id":"e",
		"model":"m","model_permaslug":"ms","usage":0.25,"byok_usage_inference":9.5,
		"prompt_tokens":50,"completion_tokens":125,"cached_tokens":1000,"reasoning_tokens":2000,"requests":3}]}`, date)
}

func oneRow(w http.ResponseWriter, _ *http.Request, date string) { writeRow(w, date) }

func noRows(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = fmt.Fprint(w, `{"data":[]}`) }

func status(code int) handlerFunc {
	return func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(code) }
}

// drop closes the connection without answering.
func drop(http.ResponseWriter, *http.Request, string) { panic(http.ErrAbortHandler) }

// failOn answers code for one day and a row for every other.
func failOn(day time.Time, code int) handlerFunc {
	return func(w http.ResponseWriter, _ *http.Request, date string) {
		if date == day.Format(time.DateOnly) {
			w.WriteHeader(code)
			return
		}
		writeRow(w, date)
	}
}

func request(start, end time.Time, resolution time.Duration) *pb.CustomCostRequest {
	return &pb.CustomCostRequest{
		Start:      timestamppb.New(start),
		End:        timestamppb.New(end),
		Resolution: durationpb.New(resolution),
	}
}

func daily(start, end time.Time) *pb.CustomCostRequest {
	return request(start, end, oneDay)
}

// checkStarts asserts which days have a response, in order.
func checkStarts(t *testing.T, results []*pb.CustomCostResponse, want ...time.Time) {
	t.Helper()
	if len(results) != len(want) {
		t.Fatalf("got %d responses, want %d", len(results), len(want))
	}
	for i, resp := range results {
		if !resp.Start.AsTime().Equal(want[i]) || !resp.End.AsTime().Equal(want[i].Add(oneDay)) {
			t.Errorf("response %d covers %s to %s, want the day %s", i, resp.Start.AsTime(), resp.End.AsTime(), want[i])
		}
	}
}

func TestNewCostSource(t *testing.T) {
	source := newCostSource("test-key")

	if source.callTimeout != 5*time.Minute {
		t.Errorf("callTimeout = %s", source.callTimeout)
	}
	if since := time.Since(source.now()); since < 0 || since > time.Minute {
		t.Errorf("now is off by %s", since)
	}
	if source.client.ManagementKey != "test-key" {
		t.Errorf("ManagementKey = %q", source.client.ManagementKey)
	}
}

func TestOneDay(t *testing.T) {
	source, _ := newTestSource(t, oneRow)

	results := source.GetCustomCosts(daily(daysAgo(2), daysAgo(1)))

	checkStarts(t, results, daysAgo(2))
	resp := results[0]
	if resp.Domain != "openrouter" || resp.CostSource != "AI" || resp.Currency != "USD" || resp.Version != "v1" {
		t.Errorf("response = %v", resp)
	}
	if len(resp.Errors) != 0 || len(resp.Costs) != 1 {
		t.Fatalf("errors = %v, costs = %d", resp.Errors, len(resp.Costs))
	}
	cost := resp.Costs[0]
	// Cached and reasoning tokens and BYOK spend stay out.
	if cost.BilledCost != 0.25 || cost.ListCost != 0 || cost.UsageQuantity != 175 {
		t.Errorf("billed = %v, list = %v, quantity = %v", cost.BilledCost, cost.ListCost, cost.UsageQuantity)
	}
}

func TestWindows(t *testing.T) {
	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		want  []time.Time
	}{
		{
			name:  "seven days",
			start: daysAgo(7), end: today,
			want: []time.Time{daysAgo(7), daysAgo(6), daysAgo(5), daysAgo(4), daysAgo(3), daysAgo(2), daysAgo(1)},
		},
		{name: "today and a future day", start: today, end: daysAgo(-2)},
		{name: "yesterday plus today", start: daysAgo(1), end: daysAgo(-1), want: []time.Time{daysAgo(1)}},
		{name: "older than the history", start: daysAgo(31), end: daysAgo(30)},
		{name: "reaches past the history", start: daysAgo(40), end: daysAgo(29), want: []time.Time{daysAgo(30)}},
		{name: "ends mid-day", start: daysAgo(3), end: daysAgo(1).Add(13 * time.Hour), want: []time.Time{daysAgo(3), daysAgo(2)}},
		{name: "starts after midnight", start: daysAgo(3).Add(time.Second), end: daysAgo(1), want: []time.Time{daysAgo(2)}},
		{name: "end before start", start: daysAgo(1), end: daysAgo(3)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, rec := newTestSource(t, oneRow)

			results := source.GetCustomCosts(daily(tt.start, tt.end))

			checkStarts(t, results, tt.want...)
			if rec.count() != len(tt.want) {
				t.Errorf("requests = %d, want %d", rec.count(), len(tt.want))
			}
		})
	}
}

func TestIgnoredRequests(t *testing.T) {
	week := func(edit func(*pb.CustomCostRequest)) *pb.CustomCostRequest {
		req := daily(daysAgo(7), today)
		edit(req)
		return req
	}
	tests := []struct {
		name string
		req  *pb.CustomCostRequest
	}{
		{"hourly", request(daysAgo(7), today, time.Hour)},
		{"zero resolution", request(daysAgo(7), today, 0)},
		{"48h resolution", request(daysAgo(7), today, 48*time.Hour)},
		{"no start", week(func(r *pb.CustomCostRequest) { r.Start = nil })},
		{"no end", week(func(r *pb.CustomCostRequest) { r.End = nil })},
		{"no resolution", week(func(r *pb.CustomCostRequest) { r.Resolution = nil })},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, rec := newTestSource(t, oneRow)

			results := source.GetCustomCosts(tt.req)

			if results == nil || len(results) != 0 {
				t.Errorf("results = %v, want an empty slice", results)
			}
			if rec.count() != 0 {
				t.Errorf("requests = %d, want none", rec.count())
			}
		})
	}
}

func TestOldestAndOtherDays(t *testing.T) {
	const ok, omitted, failed = "ok", "omitted", "failed"
	tests := []struct {
		name    string
		day     time.Time
		handler handlerFunc
		want    string
	}{
		{"oldest with rows", daysAgo(30), oneRow, ok},
		{"oldest with no rows", daysAgo(30), noRows, omitted},
		{"oldest with 400", daysAgo(30), status(http.StatusBadRequest), omitted},
		{"oldest with 404", daysAgo(30), status(http.StatusNotFound), omitted},
		{"oldest with 500", daysAgo(30), status(http.StatusInternalServerError), failed},
		{"oldest with a dropped connection", daysAgo(30), drop, failed},
		{"other day with no rows", daysAgo(29), noRows, ok},
		{"other day with 400", daysAgo(29), status(http.StatusBadRequest), failed},
		{"other day with 404", daysAgo(29), status(http.StatusNotFound), failed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, _ := newTestSource(t, tt.handler)

			results := source.GetCustomCosts(daily(tt.day, tt.day.Add(oneDay)))

			if tt.want == omitted {
				checkStarts(t, results)
				return
			}
			checkStarts(t, results, tt.day)
			if (len(results[0].Errors) == 1) != (tt.want == failed) {
				t.Errorf("errors = %v, want %s", results[0].Errors, tt.want)
			}
			if tt.want == failed && len(results[0].Costs) != 0 {
				t.Errorf("costs = %v, want none", results[0].Costs)
			}
		})
	}
}

func TestOldestDayLeftOutDoesNotStopTheCall(t *testing.T) {
	source, _ := newTestSource(t, failOn(daysAgo(30), http.StatusNotFound))

	checkStarts(t, source.GetCustomCosts(daily(daysAgo(30), daysAgo(28))), daysAgo(29))
}

func TestMidnightDuringACall(t *testing.T) {
	source, _ := newTestSource(t, oneRow)
	calls := 0
	source.now = func() time.Time {
		calls++
		if calls == 1 {
			return daysAgo(-1).Add(-time.Millisecond)
		}
		return daysAgo(-1).Add(time.Millisecond)
	}

	checkStarts(t, source.GetCustomCosts(daily(daysAgo(2), daysAgo(-2))), daysAgo(2), daysAgo(1))
}

func TestEmptyDay(t *testing.T) {
	source, _ := newTestSource(t, noRows)

	results := source.GetCustomCosts(daily(daysAgo(2), daysAgo(1)))

	checkStarts(t, results, daysAgo(2))
	if len(results[0].Costs) != 0 || len(results[0].Errors) != 0 {
		t.Errorf("costs = %v, errors = %v, want neither", results[0].Costs, results[0].Errors)
	}
}

func TestFailedDayLeavesTheOthers(t *testing.T) {
	source, _ := newTestSource(t, failOn(daysAgo(2), http.StatusInternalServerError))

	results := source.GetCustomCosts(daily(daysAgo(3), today))

	checkStarts(t, results, daysAgo(3), daysAgo(2), daysAgo(1))
	for i, resp := range results {
		wantErrors, wantCosts := 0, 1
		if i == 1 {
			wantErrors, wantCosts = 1, 0
		}
		if len(resp.Errors) != wantErrors || len(resp.Costs) != wantCosts {
			t.Errorf("day %d: errors = %v, costs = %d", i, resp.Errors, len(resp.Costs))
		}
		if resp.Domain != "openrouter" {
			t.Errorf("day %d: domain = %q", i, resp.Domain)
		}
	}
}

func TestRejectedKeyStopsTheCall(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			source, rec := newTestSource(t, status(code))

			results := source.GetCustomCosts(daily(daysAgo(7), today))

			checkStarts(t, results, daysAgo(7))
			if len(results[0].Errors) != 1 || rec.count() != 1 {
				t.Errorf("errors = %v, requests = %d", results[0].Errors, rec.count())
			}
		})
	}
}

func TestCallTimeout(t *testing.T) {
	// The first day answers; the second never does.
	source, _ := newTestSource(t, func(w http.ResponseWriter, r *http.Request, date string) {
		if date != daysAgo(7).Format(time.DateOnly) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		writeRow(w, date)
	})
	source.callTimeout = 200 * time.Millisecond

	start := time.Now()
	results := source.GetCustomCosts(daily(daysAgo(7), today))

	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("returned after %s", elapsed)
	}
	if len(results) != 7 {
		t.Fatalf("got %d responses, want 7", len(results))
	}
	for i, resp := range results {
		if (len(resp.Errors) == 0) != (i == 0) {
			t.Errorf("day %d: errors = %v", i, resp.Errors)
		}
	}
}

func TestConcurrentCalls(t *testing.T) {
	source, _ := newTestSource(t, oneRow)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got := len(source.GetCustomCosts(daily(daysAgo(7), today))); got != 7 {
				t.Errorf("got %d responses, want 7", got)
			}
		})
	}
	wg.Wait()
}

func testItem() openrouterplugin.ActivityItem {
	return openrouterplugin.ActivityItem{
		WorkspaceID:      "workspace-1",
		ProviderName:     "Mistral",
		EndpointID:       "endpoint-1",
		Model:            "mistralai/mistral-large",
		ModelPermaslug:   "mistralai/mistral-large-2026",
		Usage:            1.5,
		BYOKUsage:        0.5,
		PromptTokens:     100,
		CompletionTokens: 20,
	}
}

func TestBuildCostsFields(t *testing.T) {
	costs, _ := buildCosts(daysAgo(1), []openrouterplugin.ActivityItem{testItem()})

	want := &pb.CustomCost{
		Id:             "openrouter|2026-12-14|workspace-1|endpoint-1|Mistral|mistralai/mistral-large|mistralai/mistral-large-2026",
		AccountName:    "workspace-1",
		ResourceType:   "AI Model",
		ResourceName:   "mistralai/mistral-large",
		ProviderId:     "Mistral/mistralai/mistral-large-2026",
		Description:    "OpenRouter usage via Mistral",
		ChargeCategory: "Usage",
		BilledCost:     1.5,
		UsageQuantity:  120,
		UsageUnit:      "tokens",
		ExtendedAttributes: &pb.CustomCostExtendedAttributes{
			Provider:     proto.String("OpenRouter"),
			Publisher:    proto.String("Mistral"),
			SubAccountId: proto.String("workspace-1"),
			SkuId:        proto.String("mistralai/mistral-large-2026"),
		},
	}
	if len(costs) != 1 || !proto.Equal(costs[0], want) {
		t.Errorf("costs = %v, want %v", costs, want)
	}
}

func TestBuildCostsZeroAndBYOK(t *testing.T) {
	item := func(usage, byok float64) openrouterplugin.ActivityItem {
		i := testItem()
		i.Usage, i.BYOKUsage = usage, byok
		return i
	}
	tests := []struct {
		name  string
		items []openrouterplugin.ActivityItem
		costs int
		byok  float64
	}{
		{"usage only", []openrouterplugin.ActivityItem{item(2, 0)}, 1, 0},
		{"usage and BYOK", []openrouterplugin.ActivityItem{item(2, 3)}, 1, 3},
		{"BYOK only", []openrouterplugin.ActivityItem{item(0, 3)}, 0, 3},
		{"neither", []openrouterplugin.ActivityItem{item(0, 0)}, 0, 0},
		{"BYOK over all rows", []openrouterplugin.ActivityItem{item(2, 0.25), item(0, 0.5)}, 1, 0.75},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			costs, byok := buildCosts(daysAgo(1), tt.items)

			if len(costs) != tt.costs || byok != tt.byok {
				t.Fatalf("costs = %d, byok = %v, want %d and %v", len(costs), byok, tt.costs, tt.byok)
			}
			for _, cost := range costs {
				if cost.BilledCost != 2 || cost.ListCost != 0 {
					t.Errorf("billed = %v, list = %v", cost.BilledCost, cost.ListCost)
				}
			}
		})
	}
}

func TestBYOKOnlyDay(t *testing.T) {
	source, _ := newTestSource(t, func(w http.ResponseWriter, _ *http.Request, date string) {
		_, _ = fmt.Fprintf(w, `{"data":[{"date":%q,"usage":0,"byok_usage_inference":4}]}`, date)
	})

	results := source.GetCustomCosts(daily(daysAgo(2), daysAgo(1)))

	checkStarts(t, results, daysAgo(2))
	if len(results[0].Costs) != 0 || len(results[0].Errors) != 0 {
		t.Errorf("costs = %v, errors = %v, want neither", results[0].Costs, results[0].Errors)
	}
}

func TestBuildCostsIDs(t *testing.T) {
	id := func(edit func(*openrouterplugin.ActivityItem)) string {
		item := testItem()
		edit(&item)
		costs, _ := buildCosts(daysAgo(1), []openrouterplugin.ActivityItem{item})
		return costs[0].Id
	}
	base := id(func(*openrouterplugin.ActivityItem) {})
	if again := id(func(*openrouterplugin.ActivityItem) {}); again != base {
		t.Errorf("ID changed between calls: %q and %q", base, again)
	}

	edits := map[string]func(*openrouterplugin.ActivityItem){
		"model":     func(i *openrouterplugin.ActivityItem) { i.Model = "other" },
		"workspace": func(i *openrouterplugin.ActivityItem) { i.WorkspaceID = "other" },
		"endpoint":  func(i *openrouterplugin.ActivityItem) { i.EndpointID = "other" },
		"provider":  func(i *openrouterplugin.ActivityItem) { i.ProviderName = "other" },
		"permaslug": func(i *openrouterplugin.ActivityItem) { i.ModelPermaslug = "other" },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			if got := id(edit); got == base {
				t.Errorf("ID %q did not change", got)
			}
		})
	}
}

func TestBuildCostsNumbers(t *testing.T) {
	large := testItem()
	large.PromptTokens, large.CompletionTokens = math.MaxInt32, math.MaxInt32
	tiny := testItem()
	tiny.Usage = 0.0000012

	costs, _ := buildCosts(daysAgo(1), []openrouterplugin.ActivityItem{large, tiny})

	if len(costs) != 2 {
		t.Fatalf("got %d costs, want 2", len(costs))
	}
	if want := float32(2 * int64(math.MaxInt32)); costs[0].UsageQuantity != want {
		t.Errorf("quantity = %v, want %v", costs[0].UsageQuantity, want)
	}
	if costs[1].BilledCost != float32(0.0000012) || costs[1].BilledCost == 0 {
		t.Errorf("billed = %v", costs[1].BilledCost)
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "openrouter_config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGetOpenRouterConfig(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    openrouterplugin.OpenRouterConfig
		wantErr bool
	}{
		{
			name:    "valid",
			content: `{"openrouter_management_key":"test-key","log_level":"debug"}`,
			want:    openrouterplugin.OpenRouterConfig{ManagementKey: "test-key", LogLevel: "debug"},
		},
		{
			name:    "default log level",
			content: `{"openrouter_management_key":"test-key"}`,
			want:    openrouterplugin.OpenRouterConfig{ManagementKey: "test-key", LogLevel: "info"},
		},
		{
			name:    "key trimmed",
			content: `{"openrouter_management_key":" test-key\n"}`,
			want:    openrouterplugin.OpenRouterConfig{ManagementKey: "test-key", LogLevel: "info"},
		},
		{name: "invalid JSON", content: `{`, wantErr: true},
		{name: "empty key", content: `{"openrouter_management_key":""}`, wantErr: true},
		{name: "blank key", content: `{"openrouter_management_key":"  "}`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := getOpenRouterConfig(writeConfig(t, tt.content))

			if tt.wantErr {
				if err == nil {
					t.Errorf("config = %+v, want an error", config)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if *config != tt.want {
				t.Errorf("config = %+v, want %+v", *config, tt.want)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		if _, err := getOpenRouterConfig(filepath.Join(t.TempDir(), "none.json")); err == nil {
			t.Error("expected an error")
		}
	})
}

// TestBinary starts the built plugin the way OpenCost does.
func TestBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "openrouter.ocplugin")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	start := func(t *testing.T, config string) (plugin.ClientProtocol, error) {
		t.Helper()
		client := plugin.NewClient(&plugin.ClientConfig{
			HandshakeConfig: plugin.HandshakeConfig{
				ProtocolVersion:  1,
				MagicCookieKey:   "PLUGIN_NAME",
				MagicCookieValue: "openrouter",
			},
			Plugins:          map[string]plugin.Plugin{"CustomCostSource": &ocplugin.CustomCostPlugin{}},
			Cmd:              exec.Command(binary, writeConfig(t, config)),
			Logger:           hclog.NewNullLogger(),
			AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		})
		t.Cleanup(client.Kill)
		return client.Client()
	}

	t.Run("serves", func(t *testing.T) {
		rpcClient, err := start(t, `{"openrouter_management_key":"test-key"}`)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := rpcClient.Dispense("CustomCostSource")
		if err != nil {
			t.Fatal(err)
		}

		// An hourly request needs no network. A failed call would return an error entry.
		results := raw.(ocplugin.CustomCostSource).GetCustomCosts(request(daysAgo(2), daysAgo(1), time.Hour))

		if len(results) != 0 {
			t.Errorf("results = %v, want none", results)
		}
	})

	badConfigs := map[string]string{
		"no key":            `{}`,
		"invalid log level": `{"openrouter_management_key":"test-key","log_level":"loud"}`,
	}
	for name, config := range badConfigs {
		t.Run(name, func(t *testing.T) {
			if _, err := start(t, config); err == nil {
				t.Error("the plugin started")
			}
		})
	}
}

// slowestTransport records the slowest round trip, body included.
type slowestTransport struct {
	mu      sync.Mutex
	slowest time.Duration
}

func (s *slowestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.slowest = max(s.slowest, time.Since(start))
	}()

	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// tally adds a name to the distinct set, or counts the row as unknown.
func tally(names map[string]bool, unknown *int, name string) {
	if name == openrouterplugin.Unknown {
		*unknown++
		return
	}
	names[name] = true
}

// TestLiveActivity calls the real API. It prints your daily spend.
func TestLiveActivity(t *testing.T) {
	key := os.Getenv("OPENROUTER_MANAGEMENT_KEY")
	if key == "" {
		t.Skip("set OPENROUTER_MANAGEMENT_KEY to run against the live API")
	}
	// The plugin logs BYOK amounts at info.
	if err := log.SetLogLevel("warn"); err != nil {
		t.Errorf("setting the log level: %v", err)
	}

	source := newCostSource(key)
	transport := &slowestTransport{}
	source.client.HTTPClient.Transport = transport
	day := time.Now().UTC().Truncate(oneDay)

	results := source.GetCustomCosts(daily(day.AddDate(0, 0, -7), day))
	if len(results) != 7 {
		t.Errorf("the plugin returned %d responses, want 7", len(results))
	}
	for _, resp := range results {
		for _, message := range resp.Errors {
			t.Errorf("the plugin: %s", message)
		}
	}

	var total struct {
		billed, byok float64
		rows, both   int
		tokens       int64
	}
	var unknownWorkspaces, unknownModels, unknownProviders int
	workspaces, models, providers := map[string]bool{}, map[string]bool{}, map[string]bool{}
	oldestAnswer := "an error"

	fmt.Println("date        billed USD     BYOK USD       rows  tokens")
	for n := historyDays; n >= 1; n-- {
		date := day.AddDate(0, 0, -n)
		items, err := source.client.GetActivity(context.Background(), date)

		code := statusCode(err)
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Fatalf("the key was rejected: %v", err)
		}
		if n == historyDays && (code == http.StatusBadRequest || code == http.StatusNotFound) {
			oldestAnswer = fmt.Sprint(code)
			continue
		}
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		if n == historyDays {
			oldestAnswer = "empty"
			if len(items) > 0 {
				oldestAnswer = fmt.Sprintf("%d rows", len(items))
			}
		}

		costs, byok := buildCosts(date, items)
		var billed float64
		seen := map[string]bool{}
		repeats := 0
		for _, cost := range costs {
			billed += float64(cost.BilledCost)
			if seen[cost.Id] {
				repeats++
			}
			seen[cost.Id] = true
		}
		if repeats > 0 {
			t.Errorf("%s: %d repeated IDs", date.Format(time.DateOnly), repeats)
		}

		var tokens int64
		for _, item := range items {
			tokens += item.PromptTokens + item.CompletionTokens
			if item.Usage > 0 && item.BYOKUsage > 0 {
				total.both++
			}
			tally(workspaces, &unknownWorkspaces, item.WorkspaceID)
			tally(models, &unknownModels, item.Model)
			tally(providers, &unknownProviders, item.ProviderName)
		}

		fmt.Printf("%s  %-13.6f  %-13.6f  %-4d  %d\n", date.Format(time.DateOnly), billed, byok, len(items), tokens)
		total.billed += billed
		total.byok += byok
		total.rows += len(items)
		total.tokens += tokens
	}
	fmt.Printf("total       %-13.6f  %-13.6f  %-4d  %d\n", total.billed, total.byok, total.rows, total.tokens)

	// The lines above show the account's spend. The lines below hold only counts,
	// a status and a timing, so they can go into a bug report.
	fmt.Println("--- safe to share ---")
	fmt.Printf("today-%d returned: %s\n", historyDays, oldestAnswer)
	fmt.Printf("slowest round trip: %s\n", transport.slowest.Round(time.Millisecond))
	fmt.Printf("rows with both usage and BYOK: %d\n", total.both)
	fmt.Printf("distinct workspaces, models, providers: %d, %d, %d\n", len(workspaces), len(models), len(providers))
	fmt.Printf("rows with an unknown workspace, model, provider: %d, %d, %d\n", unknownWorkspaces, unknownModels, unknownProviders)
}
