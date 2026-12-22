package openrouterplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
	"github.com/OpenRouterTeam/go-sdk/models/sdkerrors"
	"github.com/OpenRouterTeam/go-sdk/retry"
	"golang.org/x/time/rate"
)

const maxMessageRunes = 200

// The waits are short because OpenCost calls its plugins one after another, with
// no deadline: about five quick failures over 20s, or two attempts if requests hang.
var (
	defaultHTTPClient = httpClient{&http.Client{Timeout: 10 * time.Second}}
	defaultRetries    = retry.Config{
		Strategy:              "backoff",
		RetryConnectionErrors: true,
		Backoff: &retry.BackoffStrategy{ // milliseconds
			InitialInterval: 2000, MaxInterval: 10000, Exponent: 1, MaxElapsedTime: 15000,
		},
	}
)

// Client reads the OpenRouter activity API.
type Client struct {
	Limiter *rate.Limiter
	sdk     *openrouter.OpenRouter
}

// NewClient returns a Client for openrouter.ai. opts override its settings.
func NewClient(managementKey string, opts ...openrouter.SDKOption) *Client {
	defaults := []openrouter.SDKOption{
		// Left unset, the SDK fills it in during each call: a data race between calls.
		openrouter.WithServer(openrouter.ServerProduction),
		openrouter.WithSecurity(managementKey),
		openrouter.WithClient(defaultHTTPClient),
		openrouter.WithRetryConfig(defaultRetries),
	}
	return &Client{
		Limiter: rate.NewLimiter(1, 5),
		sdk:     openrouter.New(append(defaults, opts...)...),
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

// GetActivity returns the rows of one UTC day, split by workspace. It returns
// an error rather than part of a day or a day it cannot trust.
func (c *Client) GetActivity(ctx context.Context, day time.Time) ([]components.ActivityItem, error) {
	date := day.Format(time.DateOnly)

	rows, err := c.fetch(ctx, date)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", date, err)
	}
	return rows, nil
}

func (c *Client) fetch(ctx context.Context, date string) ([]components.ActivityItem, error) {
	if err := c.Limiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("waiting for the rate limiter: %w", err)
	}
	groupBy := operations.GroupByWorkspace
	resp, err := c.sdk.Analytics.GetUserActivity(ctx, &date, nil, nil, &groupBy, nil)
	if err != nil {
		return nil, cleanError(err)
	}

	// An empty array is a day without usage; no array at all is a changed API.
	if resp.Data == nil {
		return nil, errors.New(`response has no "data" array`)
	}
	for _, row := range resp.Data {
		switch {
		case !strings.HasPrefix(row.Date, date):
			return nil, errors.New(`a row has another day in "date"`)
		case row.Usage < 0:
			return nil, errors.New(`a row has a negative "usage"`)
		}
	}
	return resp.Data, nil
}

// httpClient checks replies before the SDK sees them: the SDK does not retry a
// 429 or a body cut short, and it reads a row without "usage" as $0.
type httpClient struct{ *http.Client }

func (c httpClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.Client.Do(req)
	if err != nil {
		// The SDK would not retry every transport error, a refused connection for one.
		var transport *url.Error
		if errors.As(err, &transport) {
			transport.Err = temporary{transport.Err}
		}
		return nil, err
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, retryable(req, &StatusError{Code: resp.StatusCode})
	case resp.StatusCode != http.StatusOK:
		// The status counts even if the body was cut short: a 403 must not be retried.
		return resp, nil
	case err != nil:
		return nil, retryable(req, fmt.Errorf("reading response: %w", err))
	}

	// Maps match names exactly, as the SDK does; a struct would also take "Data" or
	// "Usage". JSON that does not fit is left to the SDK, which rejects it.
	var payload map[string]json.RawMessage
	var rows []map[string]*json.RawMessage
	noUsage := func(row map[string]*json.RawMessage) bool { return row["usage"] == nil }
	if json.Unmarshal(body, &payload) == nil && json.Unmarshal(payload["data"], &rows) == nil &&
		slices.ContainsFunc(rows, noUsage) {
		return nil, errors.New(`a row has no "usage"`)
	}
	return resp, nil
}

// temporary marks an error the SDK should retry. It looks for a url.Error that
// says it is Temporary.
type temporary struct{ error }

func (temporary) Temporary() bool { return true }

func (t temporary) Unwrap() error { return t.error }

func retryable(req *http.Request, err error) error {
	return &url.Error{Op: "Get", URL: req.URL.String(), Err: temporary{err}}
}

// cleanError keeps only the status and the API's message. SDK errors quote the
// whole reply, which can name the user, and decode errors can quote an amount.
func cleanError(err error) error {
	var (
		badRequest   *sdkerrors.BadRequestResponseError
		unauthorized *sdkerrors.UnauthorizedResponseError
		forbidden    *sdkerrors.ForbiddenResponseError
		notFound     *sdkerrors.NotFoundResponseError
		internal     *sdkerrors.InternalServerResponseError
		other        *sdkerrors.APIError
		invalid      *sdkerrors.ResponseValidationError
		wrongType    *json.UnmarshalTypeError
	)
	switch {
	case errors.As(err, &badRequest):
		return newStatusError(http.StatusBadRequest, badRequest.Error_.Message)
	case errors.As(err, &unauthorized):
		return newStatusError(http.StatusUnauthorized, unauthorized.Error_.Message)
	case errors.As(err, &forbidden):
		return newStatusError(http.StatusForbidden, forbidden.Error_.Message)
	case errors.As(err, &notFound):
		return newStatusError(http.StatusNotFound, notFound.Error_.Message)
	case errors.As(err, &internal):
		return newStatusError(http.StatusInternalServerError, internal.Error_.Message)
	case errors.As(err, &other) && other.StatusCode == http.StatusOK:
		return errors.New("the reply is not JSON")
	case errors.As(err, &other):
		return newStatusError(other.StatusCode, "")
	// Before wrongType: an error body of another shape wraps one too.
	case errors.As(err, &invalid):
		return newStatusError(invalid.StatusCode, "")
	case errors.As(err, &wrongType):
		return errors.New("a field has an unexpected JSON type")
	}
	return err
}

func newStatusError(code int, message string) *StatusError {
	// Cut by runes: protobuf rejects a whole reply over half a character.
	if runes := []rune(message); len(runes) > maxMessageRunes {
		message = string(runes[:maxMessageRunes])
	}
	return &StatusError{Code: code, Message: message}
}
