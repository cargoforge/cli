// Package api is a small client for CargoForge's REST API
// (https://docs.cargoforge.dev/automate/api/).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/version"
)

// Client calls the API as one signed-in user (or anonymously, for login).
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Working, if set, is called as each request starts; what it returns is
	// called when the request is done.
	Working func() func()
	// LoginHint is what a refused key (HTTP 401) tells the user to do. ""
	// means run `cargoforge login`, which a CI job can't do, so a client
	// for a CI job says what that job can do instead.
	LoginHint string
}

// New returns a client for baseURL; token may be "".
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 60 * time.Second, Transport: Transport, CheckRedirect: checkRedirect},
	}
}

// UserAgent names the CLI in the activity log ("which client did this").
func UserAgent() string {
	return fmt.Sprintf("cargoforge-cli/%s (%s/%s)", version.Version, runtime.GOOS, runtime.GOARCH)
}

// Error is a non-2xx response: Status, and the API's message and code.
type Error struct {
	Status  int
	Message string
	Code    string
}

func (e *Error) Error() string {
	return e.Message
}

// IsCode reports whether err is an API error with this code.
func IsCode(err error, code string) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// IsStatus reports whether err is an API error with this HTTP status.
func IsStatus(err error, status int) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Status == status
}

func decodeError(resp *http.Response, hint string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	apiErr := &Error{Status: resp.StatusCode}
	var parsed struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(body, &parsed) == nil && len(parsed.Detail) > 0 {
		var text string
		var structured struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		}
		var validation []struct {
			Msg string        `json:"msg"`
			Loc []interface{} `json:"loc"`
		}
		switch {
		case json.Unmarshal(parsed.Detail, &text) == nil:
			apiErr.Message = text
		case json.Unmarshal(parsed.Detail, &structured) == nil && structured.Message != "":
			apiErr.Message, apiErr.Code = structured.Message, structured.Code
		case json.Unmarshal(parsed.Detail, &validation) == nil && len(validation) > 0:
			apiErr.Message = validation[0].Msg
		}
	}
	// probe is what a message holds when it already gives the hint.
	probe := hint
	if hint == "" {
		if apiErr.Message == "" && resp.StatusCode == http.StatusUnauthorized {
			apiErr.Message = "not signed in, or the sign-in expired: run `cargoforge login`"
		}
		hint, probe = "run `cargoforge login`", "login"
	}
	if apiErr.Message == "" {
		apiErr.Message = fmt.Sprintf("the API answered %s", resp.Status)
	}
	if resp.StatusCode == http.StatusUnauthorized && !strings.Contains(apiErr.Message, probe) {
		apiErr.Message += " (" + hint + ")"
	}
	return apiErr
}

// Do sends method path with body as JSON (nil for none) and decodes the
// response into out (nil to ignore it). headers may be nil.
func (c *Client) Do(ctx context.Context, method, path string, body, out any, headers map[string]string) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	if err := CheckURL(c.BaseURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", UserAgent())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c.Working != nil {
		defer c.Working()()
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't reach %s: %w", c.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeError(resp, c.LoginHint)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Get is Do for a GET.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.Do(ctx, http.MethodGet, path, nil, out, nil)
}

// Post is Do for a POST.
func (c *Client) Post(ctx context.Context, path string, body, out any) error {
	return c.Do(ctx, http.MethodPost, path, body, out, nil)
}

// Stream opens a GET whose body the caller reads (server-sent events). It
// has no overall timeout: the caller's context ends it.
func (c *Client) Stream(ctx context.Context, path string) (*http.Response, error) {
	if err := CheckURL(c.BaseURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent())
	req.Header.Set("Accept", "text/event-stream")
	// The key, as Do sends it: /activity/export and a deployment's /sbom
	// need it. /log-streams signs in with its own token in the query and
	// ignores this; Go drops it on a redirect to another host.
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := (&http.Client{Transport: Transport, CheckRedirect: checkRedirect}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach %s: %w", c.BaseURL, err)
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, decodeError(resp, c.LoginHint)
	}
	return resp, nil
}

// WebSocketURL turns an API path into a ws(s):// URL.
func (c *Client) WebSocketURL(path string) (string, error) {
	if err := CheckURL(c.BaseURL); err != nil {
		return "", err
	}
	u, err := url.Parse(c.BaseURL + path)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	return u.String(), nil
}

// Escape is url.PathEscape, for ids and names in paths.
func Escape(s string) string { return url.PathEscape(s) }
