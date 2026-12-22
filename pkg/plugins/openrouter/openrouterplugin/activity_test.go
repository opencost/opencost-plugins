package openrouterplugin

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/opencost/opencost/core/pkg/model/pb"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
)

const testDate = "2026-12-01"

var testDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// recorder keeps the requests a test server received.
type recorder struct {
	mu       sync.Mutex
	requests []*http.Request
	times    []time.Time
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

// newTestClient serves handler, passing it the number of the request, from 1.
func newTestClient(t *testing.T, handler func(w http.ResponseWriter, n int)) (*Client, *recorder) {
	t.Helper()
	rec := &recorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.requests = append(rec.requests, r.Clone(context.Background()))
		rec.times = append(rec.times, time.Now())
		n := len(rec.requests)
		rec.mu.Unlock()
		handler(w, n)
	}))
	t.Cleanup(server.Close)

	return &Client{
		BaseURL:       server.URL + "/api/v1",
		ManagementKey: "test-key",
		HTTPClient:    server.Client(),
		Limiter:       rate.NewLimiter(rate.Inf, 0),
		RetryWait:     time.Millisecond,
	}, rec
}

func reply(status int, body string) func(http.ResponseWriter, int) {
	return func(w http.ResponseWriter, _ int) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// exampleRow is the example in the API reference, plus workspace_id.
func exampleRow() map[string]any {
	return map[string]any{
		"byok_usage_inference": 0.012,
		"cached_tokens":        10,
		"completion_tokens":    125,
		"date":                 testDate,
		"endpoint_id":          "550e8400-e29b-41d4-a716-446655440000",
		"model":                "openai/gpt-4.1",
		"model_permaslug":      "openai/gpt-4.1-2025-04-14",
		"prompt_tokens":        50,
		"provider_name":        "OpenAI",
		"reasoning_tokens":     25,
		"requests":             5,
		"usage":                0.015,
		"workspace_id":         "workspace-1",
	}
}

func exampleItem() ActivityItem {
	return ActivityItem{
		WorkspaceID:      "workspace-1",
		ProviderName:     "OpenAI",
		EndpointID:       "550e8400-e29b-41d4-a716-446655440000",
		Model:            "openai/gpt-4.1",
		ModelPermaslug:   "openai/gpt-4.1-2025-04-14",
		Usage:            0.015,
		BYOKUsage:        0.012,
		PromptTokens:     50,
		CompletionTokens: 125,
	}
}

func rowsBody(t *testing.T, rows ...map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"data": rows})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func editedRow(edit func(map[string]any)) map[string]any {
	row := maps.Clone(exampleRow())
	edit(row)
	return row
}

func set(key string, value any) func(map[string]any) {
	return func(row map[string]any) { row[key] = value }
}

func remove(keys ...string) func(map[string]any) {
	return func(row map[string]any) {
		for _, key := range keys {
			delete(row, key)
		}
	}
}

func TestNewClient(t *testing.T) {
	c := NewClient("test-key")

	if c.BaseURL != "https://openrouter.ai/api/v1" {
		t.Errorf("BaseURL = %q", c.BaseURL)
	}
	if c.ManagementKey != "test-key" {
		t.Errorf("ManagementKey = %q", c.ManagementKey)
	}
	if c.HTTPClient.Timeout != 10*time.Second {
		t.Errorf("Timeout = %s", c.HTTPClient.Timeout)
	}
	if c.Limiter.Limit() != 1 || c.Limiter.Burst() != 5 {
		t.Errorf("Limiter = %v per second, burst %d", c.Limiter.Limit(), c.Limiter.Burst())
	}
	if c.RetryWait != 2*time.Second {
		t.Errorf("RetryWait = %s", c.RetryWait)
	}
}

func TestGetActivityRequest(t *testing.T) {
	c, rec := newTestClient(t, reply(http.StatusOK, `{"data":[]}`))

	if _, err := c.GetActivity(context.Background(), testDay); err != nil {
		t.Fatal(err)
	}

	req := rec.requests[0]
	if req.Method != http.MethodGet || req.URL.Path != "/api/v1/activity" {
		t.Errorf("request = %s %s", req.Method, req.URL.Path)
	}
	if got := req.URL.Query().Get("date"); got != testDate {
		t.Errorf("date = %q", got)
	}
	if got := req.URL.Query().Get("group_by"); got != "workspace" {
		t.Errorf("group_by = %q", got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer test-key" {
		t.Errorf("Authorization = %q", got)
	}
}

func TestGetActivityRows(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []ActivityItem
	}{
		{name: "every field", body: rowsBody(t, exampleRow()), want: []ActivityItem{exampleItem()}},
		{name: "no usage that day", body: `{"data":[]}`},
		{name: "unused field requests changed type", body: rowsBody(t, editedRow(set("requests", "5"))), want: []ActivityItem{exampleItem()}},
		{name: "unused field cached_tokens changed type", body: rowsBody(t, editedRow(set("cached_tokens", 1.5))), want: []ActivityItem{exampleItem()}},
		{name: "unused field reasoning_tokens changed type", body: rowsBody(t, editedRow(set("reasoning_tokens", "x"))), want: []ActivityItem{exampleItem()}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newTestClient(t, reply(http.StatusOK, tt.body))

			items, err := c.GetActivity(context.Background(), testDay)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != len(tt.want) {
				t.Fatalf("got %d items, want %d", len(items), len(tt.want))
			}
			for i := range items {
				if items[i] != tt.want[i] {
					t.Errorf("item = %+v, want %+v", items[i], tt.want[i])
				}
			}
		})
	}
}

func TestGetActivityBadBody(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "data missing", body: `{}`},
		{name: "data null", body: `{"data":null}`},
		{name: "data not an array", body: `{"data":{}}`},
		{name: "invalid JSON", body: `<html>`},
		{name: "wrong row date", body: rowsBody(t, editedRow(set("date", "2026-11-30")))},
		{name: "row date missing", body: rowsBody(t, editedRow(remove("date")))},
		{name: "usage missing", body: rowsBody(t, editedRow(remove("usage")))},
		{name: "usage null", body: rowsBody(t, editedRow(set("usage", nil)))},
		{name: "usage negative", body: rowsBody(t, editedRow(set("usage", -0.5)))},
		{name: "usage a string", body: rowsBody(t, editedRow(set("usage", "0.5")))},
		{name: "fractional token count", body: rowsBody(t, editedRow(set("prompt_tokens", 1.5)))},
		{name: "one bad row among good ones", body: rowsBody(t, exampleRow(), editedRow(remove("usage")))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newTestClient(t, reply(http.StatusOK, tt.body))

			items, err := c.GetActivity(context.Background(), testDay)

			if err == nil || !strings.Contains(err.Error(), testDate) {
				t.Errorf("err = %v, want an error naming the day", err)
			}
			if items != nil {
				t.Errorf("items = %+v, want none", items)
			}
			if rec.count() != 1 {
				t.Errorf("requests = %d, want 1", rec.count())
			}
		})
	}
}

func TestParseRowsFallbacks(t *testing.T) {
	tests := []struct {
		name string
		edit func(map[string]any)
		want func(*ActivityItem)
	}{
		{"workspace_id missing", remove("workspace_id"), func(i *ActivityItem) { i.WorkspaceID = Unknown }},
		{"workspace_id null", set("workspace_id", nil), func(i *ActivityItem) { i.WorkspaceID = Unknown }},
		{"workspace_id empty", set("workspace_id", ""), func(i *ActivityItem) { i.WorkspaceID = Unknown }},
		{"provider_name empty", set("provider_name", ""), func(i *ActivityItem) { i.ProviderName = Unknown }},
		{"endpoint_id empty", set("endpoint_id", ""), func(i *ActivityItem) { i.EndpointID = Unknown }},
		{"model_permaslug empty", set("model_permaslug", ""), func(i *ActivityItem) { i.ModelPermaslug = Unknown }},
		{"model empty", set("model", ""), func(i *ActivityItem) { i.Model = i.ModelPermaslug }},
		{"model and permaslug empty", func(row map[string]any) { row["model"], row["model_permaslug"] = "", "" }, func(i *ActivityItem) { i.Model, i.ModelPermaslug = Unknown, Unknown }},
		{"prompt_tokens missing", remove("prompt_tokens"), func(i *ActivityItem) { i.PromptTokens = 0 }},
		{"prompt_tokens null", set("prompt_tokens", nil), func(i *ActivityItem) { i.PromptTokens = 0 }},
		{"completion_tokens missing", remove("completion_tokens"), func(i *ActivityItem) { i.CompletionTokens = 0 }},
		{"completion_tokens null", set("completion_tokens", nil), func(i *ActivityItem) { i.CompletionTokens = 0 }},
		{"byok missing", remove("byok_usage_inference"), func(i *ActivityItem) { i.BYOKUsage = 0 }},
		{"byok null", set("byok_usage_inference", nil), func(i *ActivityItem) { i.BYOKUsage = 0 }},
		{
			"several in one row",
			remove("workspace_id", "provider_name", "prompt_tokens"),
			func(i *ActivityItem) { i.WorkspaceID, i.ProviderName, i.PromptTokens = Unknown, Unknown, 0 },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A complete row, and one with real zeros, must not be counted.
			zeros := editedRow(func(row map[string]any) {
				row["usage"], row["byok_usage_inference"], row["prompt_tokens"], row["completion_tokens"] = 0, 0, 0, 0
			})
			rows, err := decodeRows([]byte(rowsBody(t, editedRow(tt.edit), exampleRow(), zeros)))
			if err != nil {
				t.Fatal(err)
			}

			items, incomplete, err := parseRows(testDay, rows)
			if err != nil {
				t.Fatal(err)
			}
			want := exampleItem()
			tt.want(&want)
			if items[0] != want {
				t.Errorf("item = %+v, want %+v", items[0], want)
			}
			if incomplete != 1 {
				t.Errorf("incomplete = %d, want 1", incomplete)
			}
		})
	}
}

func TestErrorsHoldNoValues(t *testing.T) {
	check := func(t *testing.T, err error, field string) {
		t.Helper()
		if err == nil {
			t.Fatal("expected an error")
		}
		msg := err.Error()
		if !strings.Contains(msg, testDate) || !strings.Contains(msg, field) {
			t.Errorf("error %q should name the day and %q", msg, field)
		}
		if strings.Contains(msg, "987") {
			t.Errorf("error %q holds the value", msg)
		}
	}

	t.Run("negative usage", func(t *testing.T) {
		usage := -987.654
		_, _, err := parseRows(testDay, []activityRow{{Date: testDate, Usage: &usage}})
		check(t, err, "usage")
	})

	t.Run("fractional token count", func(t *testing.T) {
		c, _ := newTestClient(t, reply(http.StatusOK, rowsBody(t, editedRow(set("completion_tokens", 987.654)))))
		_, err := c.GetActivity(context.Background(), testDay)
		check(t, err, "completion_tokens")
	})
}

func TestGetActivityRetries(t *testing.T) {
	hangUp := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	cutShort := func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte(`{"data":[`))
	}

	tests := []struct {
		name  string
		first func(http.ResponseWriter)
	}{
		{"500", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }},
		{"429", func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) }},
		{"connection closed", hangUp},
		{"body cut short", cutShort},
	}

	for _, tt := range tests {
		t.Run(tt.name+" then 200", func(t *testing.T) {
			c, rec := newTestClient(t, func(w http.ResponseWriter, n int) {
				if n == 1 {
					tt.first(w)
					return
				}
				_, _ = w.Write([]byte(rowsBody(t, exampleRow())))
			})

			items, err := c.GetActivity(context.Background(), testDay)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || rec.count() != 2 {
				t.Errorf("items = %d, requests = %d, want 1 and 2", len(items), rec.count())
			}
		})
	}
}

func TestGetActivityGivesUp(t *testing.T) {
	c, rec := newTestClient(t, reply(http.StatusInternalServerError, ""))
	c.RetryWait = 20 * time.Millisecond

	_, err := c.GetActivity(context.Background(), testDay)

	var status *StatusError
	if !errors.As(err, &status) || status.Code != http.StatusInternalServerError {
		t.Errorf("err = %v, want a 500 StatusError", err)
	}
	if rec.count() != 3 {
		t.Fatalf("requests = %d, want 3", rec.count())
	}
	if gap := rec.times[1].Sub(rec.times[0]); gap < c.RetryWait {
		t.Errorf("first gap = %s, want at least %s", gap, c.RetryWait)
	}
	if gap := rec.times[2].Sub(rec.times[1]); gap < 2*c.RetryWait {
		t.Errorf("second gap = %s, want at least %s", gap, 2*c.RetryWait)
	}
}

func TestGetActivityLimiter(t *testing.T) {
	tests := []struct {
		name     string
		spent    bool
		requests int
	}{
		{name: "no tokens left", spent: true, requests: 0},
		{name: "a retry needs its own token", spent: false, requests: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newTestClient(t, reply(http.StatusInternalServerError, ""))
			c.Limiter = rate.NewLimiter(rate.Every(time.Hour), 1)
			if tt.spent {
				c.Limiter.Allow()
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			if _, err := c.GetActivity(ctx, testDay); err == nil {
				t.Error("expected an error")
			}
			if rec.count() != tt.requests {
				t.Errorf("requests = %d, want %d", rec.count(), tt.requests)
			}
		})
	}
}

func TestGetActivityNoRetry(t *testing.T) {
	codes := []int{
		http.StatusCreated, http.StatusNotModified, http.StatusBadRequest,
		http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
	}
	for _, code := range codes {
		t.Run(http.StatusText(code), func(t *testing.T) {
			c, rec := newTestClient(t, reply(code, ""))

			_, err := c.GetActivity(context.Background(), testDay)

			var status *StatusError
			if !errors.As(err, &status) || status.Code != code {
				t.Errorf("err = %v, want StatusError %d", err, code)
			}
			if rec.count() != 1 {
				t.Errorf("requests = %d, want 1", rec.count())
			}
		})
	}

	t.Run("403 with its body cut short", func(t *testing.T) {
		c, rec := newTestClient(t, func(w http.ResponseWriter, _ int) {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusForbidden)
		})

		_, err := c.GetActivity(context.Background(), testDay)

		var status *StatusError
		if !errors.As(err, &status) || rec.count() != 1 {
			t.Errorf("err = %v, requests = %d, want a StatusError and 1", err, rec.count())
		}
	})
}

func TestForbiddenError(t *testing.T) {
	body := `{"error":{"code":403,"message":"Only management keys can perform this operation"}}`
	c, _ := newTestClient(t, reply(http.StatusForbidden, body))

	_, err := c.GetActivity(context.Background(), testDay)

	var status *StatusError
	if !errors.As(err, &status) {
		t.Fatalf("err = %v, want a StatusError", err)
	}
	if status.Message != "Only management keys can perform this operation" {
		t.Errorf("Message = %q", status.Message)
	}
	for _, want := range []string{status.Message, "a management key with activity:read access is required"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestContextCancelledDuringWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, rec := newTestClient(t, func(w http.ResponseWriter, _ int) {
		w.WriteHeader(http.StatusInternalServerError)
		time.AfterFunc(20*time.Millisecond, cancel)
	})
	c.RetryWait = time.Hour

	start := time.Now()
	_, err := c.GetActivity(ctx, testDay)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("returned after %s", elapsed)
	}
	if rec.count() != 1 {
		t.Errorf("requests = %d, want 1", rec.count())
	}
}

func TestErrorsHoldNoSecrets(t *testing.T) {
	status, _ := newTestClient(t, reply(http.StatusUnauthorized,
		`{"error":{"code":401,"message":"No auth"},"user_id":"user_abc123"}`))

	transport, _ := newTestClient(t, reply(http.StatusOK, ""))
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	transport.BaseURL = closed.URL

	for name, c := range map[string]*Client{"status error": status, "transport error": transport} {
		t.Run(name, func(t *testing.T) {
			_, err := c.GetActivity(context.Background(), testDay)
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, secret := range []string{"test-key", "user_abc123", "user_id"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q holds %q", err, secret)
				}
			}
		})
	}
}

func TestLongMessageIsCutByRunes(t *testing.T) {
	body := `{"error":{"code":400,"message":"` + strings.Repeat("é€", 300) + `"}}`
	c, _ := newTestClient(t, reply(http.StatusBadRequest, body))

	_, err := c.GetActivity(context.Background(), testDay)

	var status *StatusError
	if !errors.As(err, &status) {
		t.Fatalf("err = %v, want a StatusError", err)
	}
	if got := utf8.RuneCountInString(status.Message); got != 200 {
		t.Errorf("message has %d runes, want 200", got)
	}
	if !utf8.ValidString(err.Error()) {
		t.Error("error is not valid UTF-8")
	}
	if _, err := proto.Marshal(&pb.CustomCostResponse{Errors: []string{err.Error()}}); err != nil {
		t.Errorf("protobuf refused the error: %v", err)
	}
}
