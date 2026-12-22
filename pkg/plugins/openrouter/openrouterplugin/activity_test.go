package openrouterplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/retry"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
)

const (
	testDate = "2026-12-01"
	jsonType = "application/json"
)

var testDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func okResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {jsonType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// retries waits wait milliseconds between attempts and gives up after limit.
func retries(wait, limit int) openrouter.SDKOption {
	return openrouter.WithRetryConfig(retry.Config{
		Strategy:              "backoff",
		RetryConnectionErrors: true,
		Backoff:               &retry.BackoffStrategy{InitialInterval: wait, MaxInterval: wait, Exponent: 1, MaxElapsedTime: limit},
	})
}

func testClient(opts ...openrouter.SDKOption) *Client {
	c := NewClient("test-key", append([]openrouter.SDKOption{retries(5, 200)}, opts...)...)
	c.Limiter = rate.NewLimiter(rate.Inf, 0)
	return c
}

// newTestClient serves handler, passing it the number of the request, from 1.
func newTestClient(t *testing.T, handler func(w http.ResponseWriter, n int32), opts ...openrouter.SDKOption) (*Client, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handler(w, requests.Add(1))
	}))
	t.Cleanup(server.Close)

	return testClient(append([]openrouter.SDKOption{openrouter.WithServerURL(server.URL)}, opts...)...), requests
}

func reply(status int, contentType, body string) func(http.ResponseWriter, int32) {
	return func(w http.ResponseWriter, _ int32) {
		w.Header().Set("Content-Type", contentType)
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

func rowsBody(t *testing.T, rows ...map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"data": rows})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// edited is the example row with one field changed.
func edited(key string, value any) map[string]any {
	row := exampleRow()
	row[key] = value
	return row
}

func without(key string) map[string]any {
	row := exampleRow()
	delete(row, key)
	return row
}

func checkNoSecrets(t *testing.T, err error) {
	t.Helper()
	for _, secret := range []string{"test-key", "user_abc123", "user_id", "98765"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q holds %q", err, secret)
		}
	}
}

func TestNewClient(t *testing.T) {
	var requests atomic.Int32
	// The default HTTP client stays in use, so its timeout and checks are covered too.
	t.Cleanup(func() { defaultHTTPClient.Transport = nil })
	defaultHTTPClient.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		const url = "https://openrouter.ai/api/v1/activity?date=2026-12-01&group_by=workspace"
		if req.Method != http.MethodGet || req.URL.String() != url {
			t.Errorf("request = %s %s", req.Method, req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 10*time.Second {
			t.Errorf("deadline = %s, set: %t, want 10s at most", deadline, ok)
		}
		if requests.Add(1) == 1 {
			return nil, errors.New("try again")
		}
		return okResponse(`{"data":[]}`), nil
	})
	c := NewClient("test-key")

	if c.Limiter.Limit() != 1 || c.Limiter.Burst() != 5 {
		t.Errorf("Limiter = %v per second, burst %d", c.Limiter.Limit(), c.Limiter.Burst())
	}
	if defaultHTTPClient.Timeout != 10*time.Second {
		t.Errorf("Timeout = %s", defaultHTTPClient.Timeout)
	}
	want := retry.BackoffStrategy{InitialInterval: 2000, MaxInterval: 10000, Exponent: 1, MaxElapsedTime: 15000}
	if *defaultRetries.Backoff != want || defaultRetries.Strategy != "backoff" || !defaultRetries.RetryConnectionErrors {
		t.Errorf("retries = %+v, backoff %+v", defaultRetries, *defaultRetries.Backoff)
	}

	// Concurrent from the first use, so the race detector covers the server name.
	// One call also waits for a retry: 2s, give or take a quarter. The SDK's own
	// wait would be 0.5s.
	start := time.Now()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := c.GetActivity(context.Background(), testDay); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 1500*time.Millisecond || requests.Load() != 3 {
		t.Errorf("retried after %s, %d requests", elapsed, requests.Load())
	}
}

func TestGetActivityRows(t *testing.T) {
	workspace := "workspace-1"
	full := components.ActivityItem{
		BYOKUsageInference: 0.012,
		CachedTokens:       10,
		CompletionTokens:   125,
		Date:               testDate,
		EndpointID:         "550e8400-e29b-41d4-a716-446655440000",
		Model:              "openai/gpt-4.1",
		ModelPermaslug:     "openai/gpt-4.1-2025-04-14",
		PromptTokens:       50,
		ProviderName:       "OpenAI",
		ReasoningTokens:    25,
		Requests:           5,
		Usage:              0.015,
		WorkspaceID:        &workspace,
	}
	bare := components.ActivityItem{Date: testDate, Usage: 0.5}

	tests := []struct {
		name string
		body string
		want []components.ActivityItem
	}{
		{"every field", rowsBody(t, exampleRow()), []components.ActivityItem{full}},
		{"no usage that day", `{"data":[]}`, []components.ActivityItem{}},
		{"no names, tokens or BYOK", `{"data":[{"date":"2026-12-01","usage":0.5}]}`, []components.ActivityItem{bare}},
		{
			"null tokens and BYOK",
			`{"data":[{"date":"2026-12-01","usage":0.5,"prompt_tokens":null,"completion_tokens":null,"byok_usage_inference":null}]}`,
			[]components.ActivityItem{bare},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newTestClient(t, reply(http.StatusOK, jsonType, tt.body))

			items, err := c.GetActivity(context.Background(), testDay)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(items, tt.want) {
				t.Errorf("items = %+v, want %+v", items, tt.want)
			}
		})
	}
}

func TestGetActivityBadReply(t *testing.T) {
	const noData, noUsage, wrongType = `no "data" array`, `no "usage"`, "unexpected JSON type"
	capitalised := without("usage")
	capitalised["Usage"] = 0.5

	tests := []struct {
		name        string
		contentType string
		body        string
		want        string
	}{
		{"data missing", jsonType, `{}`, noData},
		{"data null", jsonType, `{"data":null}`, noData},
		{"body null", jsonType, `null`, noData},
		{"data not an array", jsonType, `{"data":{}}`, wrongType},
		{"invalid JSON", jsonType, `<html>user_abc123</html>`, "invalid character"},
		{"not JSON", "text/html", `<html>user_abc123 98765.4321</html>`, "not JSON"},
		{"wrong row date", jsonType, rowsBody(t, edited("date", "2026-11-30")), `another day in "date"`},
		{"row date missing", jsonType, rowsBody(t, without("date")), `another day in "date"`},
		{"row null", jsonType, `{"data":[null]}`, noUsage},
		{"usage missing", jsonType, rowsBody(t, without("usage")), noUsage},
		{"usage null", jsonType, rowsBody(t, edited("usage", nil)), noUsage},
		{"usage renamed by case", jsonType, rowsBody(t, capitalised), noUsage},
		{"another key that differs by case", jsonType, `{"data":[{"date":"2026-12-01"}],"Data":[]}`, noUsage},
		{"one bad row among good ones", jsonType, rowsBody(t, exampleRow(), without("usage")), noUsage},
		{"usage negative", jsonType, rowsBody(t, edited("usage", -98765.4321)), `negative "usage"`},
		{"usage a string", jsonType, rowsBody(t, edited("usage", "98765.4321")), wrongType},
		{"fractional token count", jsonType, rowsBody(t, edited("completion_tokens", 98765.4321)), wrongType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, requests := newTestClient(t, reply(http.StatusOK, tt.contentType, tt.body))

			items, err := c.GetActivity(context.Background(), testDay)

			if err == nil || !strings.HasPrefix(err.Error(), testDate+": ") || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q for %s", err, tt.want, testDate)
			}
			checkNoSecrets(t, err)
			if items != nil || requests.Load() != 1 {
				t.Errorf("items = %+v, requests = %d, want none and 1", items, requests.Load())
			}
		})
	}
}

func TestGetActivityRetries(t *testing.T) {
	tests := []struct {
		name  string
		first func(http.ResponseWriter)
	}{
		{"500", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }},
		{"429", func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) }},
		{"connection closed", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }},
		{"body cut short", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(`{"data":[`))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name+" then 200", func(t *testing.T) {
			c, requests := newTestClient(t, func(w http.ResponseWriter, n int32) {
				if n == 1 {
					tt.first(w)
					return
				}
				reply(http.StatusOK, jsonType, rowsBody(t, exampleRow()))(w, n)
			})

			items, err := c.GetActivity(context.Background(), testDay)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || requests.Load() != 2 {
				t.Errorf("items = %d, requests = %d, want 1 and 2", len(items), requests.Load())
			}
		})
	}
}

func TestGetActivityRefusedConnection(t *testing.T) {
	for name, failures := range map[string]int32{"once": 1, "every time": 1000} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			transport := transportFunc(func(*http.Request) (*http.Response, error) {
				if requests.Add(1) <= failures {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
				}
				return okResponse(`{"data":[]}`), nil
			})
			c := testClient(openrouter.WithClient(httpClient{&http.Client{Transport: transport}}))

			_, err := c.GetActivity(context.Background(), testDay)

			if requests.Load() < 2 {
				t.Errorf("requests = %d, want a retry", requests.Load())
			}
			if failures == 1 {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatalf("err = %v, want a refused connection", err)
			}
			checkNoSecrets(t, err)
		})
	}
}

func TestGetActivityStatus(t *testing.T) {
	const leak = `user_abc123 test-key 98765.4321`
	shapes := []struct {
		name        string
		contentType string
		body        string
		cut         bool
	}{
		{"error body", jsonType, `{"error":{"code":1,"message":"denied"},"user_id":"user_abc123","openrouter_metadata":{"x":"` + leak + `"}}`, false},
		{"other JSON", jsonType, `{"error":"` + leak + `"}`, false},
		{"not JSON", "text/html", `<html>` + leak + `</html>`, false},
		{"cut short", jsonType, `{"error":{"message":"` + leak, true},
	}
	// The statuses whose message the SDK decodes.
	typed := []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusInternalServerError,
	}
	codes := append([]int{http.StatusCreated, http.StatusNotModified, http.StatusTooManyRequests, http.StatusBadGateway}, typed...)

	for _, code := range codes {
		for _, shape := range shapes {
			t.Run(fmt.Sprintf("%d %s", code, shape.name), func(t *testing.T) {
				c, requests := newTestClient(t, func(w http.ResponseWriter, n int32) {
					if shape.cut {
						w.Header().Set("Content-Length", "1000")
					}
					reply(code, shape.contentType, shape.body)(w, n)
				})

				start := time.Now()
				_, err := c.GetActivity(context.Background(), testDay)

				var status *StatusError
				if !errors.As(err, &status) || status.Code != code {
					t.Fatalf("err = %v, want StatusError %d", err, code)
				}
				message := ""
				if shape.name == "error body" && slices.Contains(typed, code) {
					message = "denied"
				}
				if status.Message != message {
					t.Errorf("Message = %q, want %q", status.Message, message)
				}
				hint := strings.Contains(err.Error(), "a management key with activity:read access is required")
				if hint != (code == http.StatusForbidden) {
					t.Errorf("error %q: management key hint = %t", err, hint)
				}
				checkNoSecrets(t, err)

				passing := code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
				if (requests.Load() > 1) != passing {
					t.Errorf("requests = %d, retried should be %t", requests.Load(), passing)
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Errorf("returned after %s", elapsed)
				}
			})
		}
	}
}

func TestGetActivityNoTokenLeft(t *testing.T) {
	c, requests := newTestClient(t, reply(http.StatusOK, jsonType, `{"data":[]}`))
	c.Limiter = rate.NewLimiter(rate.Every(time.Hour), 1)
	c.Limiter.Allow()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if _, err := c.GetActivity(ctx, testDay); err == nil {
		t.Error("expected an error")
	}
	if requests.Load() != 0 {
		t.Errorf("requests = %d, want none", requests.Load())
	}
}

func TestContextCancelledDuringWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const hour = 3_600_000
	c, requests := newTestClient(t, func(w http.ResponseWriter, _ int32) {
		w.WriteHeader(http.StatusInternalServerError)
		time.AfterFunc(20*time.Millisecond, cancel)
	}, retries(hour, 2*hour))

	start := time.Now()
	_, err := c.GetActivity(ctx, testDay)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second || requests.Load() != 1 {
		t.Errorf("returned after %s, %d requests", elapsed, requests.Load())
	}
}

func TestLongMessageIsCutByRunes(t *testing.T) {
	body := `{"error":{"code":400,"message":"` + strings.Repeat("é€", 300) + `"}}`
	c, _ := newTestClient(t, reply(http.StatusBadRequest, jsonType, body))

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
