package openrouterplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/opencost/opencost/core/pkg/log"
	"golang.org/x/time/rate"
)

const (
	maxAttempts     = 3
	maxMessageRunes = 200
)

// Client reads the OpenRouter activity API.
type Client struct {
	BaseURL       string
	ManagementKey string
	HTTPClient    *http.Client
	Limiter       *rate.Limiter
	RetryWait     time.Duration // doubles after every retry
}

// NewClient returns a Client for openrouter.ai. The waits are short because
// OpenCost calls its plugins one after another, with no deadline.
func NewClient(managementKey string) *Client {
	return &Client{
		BaseURL:       "https://openrouter.ai/api/v1",
		ManagementKey: managementKey,
		HTTPClient:    &http.Client{Timeout: 10 * time.Second},
		Limiter:       rate.NewLimiter(1, 5),
		RetryWait:     2 * time.Second,
	}
}

// StatusError is a reply with a status other than 200.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("openrouter returned status %d", e.Code)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if e.Code == http.StatusForbidden {
		msg += " (a management key with activity:read access is required)"
	}
	return msg
}

// Unknown stands in for a name the API left out.
const Unknown = "unknown"

// ActivityItem is one checked row, with the fallbacks applied.
type ActivityItem struct {
	WorkspaceID, ProviderName, EndpointID string
	Model, ModelPermaslug                 string
	Usage, BYOKUsage                      float64 // USD
	PromptTokens, CompletionTokens        int64
}

// activityRow is the wire format. The pointers tell a missing number from a zero.
type activityRow struct {
	Date             string   `json:"date"`
	WorkspaceID      string   `json:"workspace_id"`
	ProviderName     string   `json:"provider_name"`
	EndpointID       string   `json:"endpoint_id"`
	Model            string   `json:"model"`
	ModelPermaslug   string   `json:"model_permaslug"`
	Usage            *float64 `json:"usage"`
	BYOKUsage        *float64 `json:"byok_usage_inference"`
	PromptTokens     *int64   `json:"prompt_tokens"`
	CompletionTokens *int64   `json:"completion_tokens"`
}

// GetActivity returns the rows of one UTC day, split by workspace. It returns
// an error rather than part of a day or a day it cannot trust.
func (c *Client) GetActivity(ctx context.Context, day time.Time) ([]ActivityItem, error) {
	date := day.Format(time.DateOnly)

	body, err := c.get(ctx, date)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", date, err)
	}
	rows, err := decodeRows(body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", date, err)
	}
	items, incomplete, err := parseRows(day, rows)
	if err != nil {
		return nil, err
	}
	if incomplete > 0 {
		log.Warnf("openrouter %s: %d of %d rows lack a name, token count or BYOK value", date, incomplete, len(items))
	}
	return items, nil
}

// get requests one day, retrying failures that may pass on their own.
func (c *Client) get(ctx context.Context, date string) ([]byte, error) {
	url := c.BaseURL + "/activity?date=" + date + "&group_by=workspace"
	wait := c.RetryWait

	for attempt := 1; ; attempt++ {
		if err := c.Limiter.Wait(ctx); err != nil {
			return nil, fmt.Errorf("waiting for the rate limiter: %w", err)
		}
		body, err := c.send(ctx, url)
		if err == nil || attempt == maxAttempts || !retryable(err) {
			return body, err
		}
		log.Warnf("openrouter %s: %v, retrying in %s", date, err, wait)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting to retry after %v: %w", err, ctx.Err())
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func (c *Client) send(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.ManagementKey)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	// The status counts even if the body was cut short: a 403 must not be retried.
	if resp.StatusCode != http.StatusOK {
		return nil, newStatusError(resp.StatusCode, body)
	}
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	return body, nil
}

// retryable accepts transport errors, 429 and 5xx.
func retryable(err error) bool {
	var status *StatusError
	if !errors.As(err, &status) {
		return true
	}
	return status.Code == http.StatusTooManyRequests || status.Code >= http.StatusInternalServerError
}

// newStatusError keeps only the API's message. The rest of the body can name the user.
func newStatusError(code int, body []byte) *StatusError {
	var payload struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload) // without a message, the code has to do

	// Cut by runes: protobuf rejects a whole reply over half a character.
	message := []rune(payload.Error.Message)
	if len(message) > maxMessageRunes {
		message = message[:maxMessageRunes]
	}
	return &StatusError{Code: code, Message: string(message)}
}

func decodeRows(body []byte) ([]activityRow, error) {
	var payload struct {
		Data []activityRow `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		// The decoder's own message can quote an amount, so name only the field.
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return nil, fmt.Errorf("unexpected JSON type in field %q", typeErr.Field)
		}
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	// An empty array is a day without usage; no array at all is a changed API.
	if payload.Data == nil {
		return nil, errors.New(`response has no "data" array`)
	}
	return payload.Data, nil
}

// parseRows checks one day's rows and applies the fallbacks. incomplete counts the
// rows that needed at least one.
func parseRows(day time.Time, rows []activityRow) (items []ActivityItem, incomplete int, err error) {
	date := day.Format(time.DateOnly)
	items = make([]ActivityItem, 0, len(rows))

	for _, row := range rows {
		switch {
		case !strings.HasPrefix(row.Date, date):
			return nil, 0, fmt.Errorf(`%s: a row has another day in "date"`, date)
		case row.Usage == nil:
			return nil, 0, fmt.Errorf(`%s: a row has no "usage"`, date)
		case *row.Usage < 0:
			return nil, 0, fmt.Errorf(`%s: a row has a negative "usage"`, date)
		}

		item, complete := row.item()
		if !complete {
			incomplete++
		}
		items = append(items, item)
	}
	return items, incomplete, nil
}

// item applies the fallbacks. complete is false if the row needed any of them.
// The caller has checked that Usage is set.
func (r activityRow) item() (item ActivityItem, complete bool) {
	complete = true
	name := func(value, fallback string) string {
		if value == "" {
			complete = false
			return fallback
		}
		return value
	}

	permaslug := name(r.ModelPermaslug, Unknown)
	item = ActivityItem{
		WorkspaceID:      name(r.WorkspaceID, Unknown),
		ProviderName:     name(r.ProviderName, Unknown),
		EndpointID:       name(r.EndpointID, Unknown),
		Model:            name(r.Model, permaslug),
		ModelPermaslug:   permaslug,
		Usage:            *r.Usage,
		BYOKUsage:        orZero(r.BYOKUsage, &complete),
		PromptTokens:     orZero(r.PromptTokens, &complete),
		CompletionTokens: orZero(r.CompletionTokens, &complete),
	}
	return item, complete
}

func orZero[T float64 | int64](value *T, complete *bool) T {
	if value == nil {
		*complete = false
		return 0
	}
	return *value
}
