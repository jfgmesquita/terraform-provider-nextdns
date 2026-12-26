// Package nextdns is a small client for the NextDNS API (https://nextdns.github.io/api/).
package nextdns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the address of the NextDNS API.
const DefaultBaseURL = "https://api.nextdns.io"

// Client sends authenticated requests to the NextDNS API.
type Client struct {
	BaseURL    string
	apiKey     string
	httpClient *http.Client

	// NextDNS fails with HTTP 500 when it receives several changes to the
	// same profile at once, so changes to a profile are sent one at a time,
	// using one lock per profile ID.
	mu           sync.Mutex
	profileLocks map[string]chan struct{}

	// NextDNS answers HTTP 429 after about 300 requests a minute, without
	// saying when to try again. These are the waits before each new try;
	// together they last longer than one minute.
	rateLimitWaits []time.Duration
}

// NewClient returns a client that authenticates with the given API key.
func NewClient(apiKey string) *Client {
	return &Client{
		BaseURL: DefaultBaseURL,
		apiKey:  apiKey,
		httpClient: &http.Client{
			// NextDNS can take close to a minute to answer some requests.
			Timeout:       2 * time.Minute,
			CheckRedirect: checkRedirect,
		},
		rateLimitWaits: []time.Duration{
			5 * time.Second, 10 * time.Second, 20 * time.Second,
			30 * time.Second, 30 * time.Second, 30 * time.Second,
		},
	}
}

// checkRedirect only follows redirects to the same host. Go sends X-Api-Key
// again when it follows a redirect, so this keeps the key from leaking.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("refusing redirect to %s: it would send the API key to another host", req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// ErrorDetail is one entry of the "errors" list in a NextDNS response.
type ErrorDetail struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Source struct {
		Parameter string `json:"parameter"`
		Pointer   string `json:"pointer"`
	} `json:"source"`
}

// APIError is returned when NextDNS reports an error.
type APIError struct {
	StatusCode int
	Errors     []ErrorDetail
	// Body holds the raw response when it did not contain a list of errors.
	Body string
}

func (e *APIError) Error() string {
	if len(e.Errors) == 0 {
		return fmt.Sprintf("NextDNS API error (HTTP %d): %s", e.StatusCode, e.Body)
	}

	messages := make([]string, 0, len(e.Errors))
	for _, d := range e.Errors {
		msg := d.Code
		if d.Detail != "" {
			msg += ": " + d.Detail
		}
		if d.Source.Parameter != "" {
			msg += " (parameter: " + d.Source.Parameter + ")"
		}
		if d.Source.Pointer != "" {
			msg += " (at " + d.Source.Pointer + ")"
		}
		messages = append(messages, msg)
	}

	return fmt.Sprintf("NextDNS API error (HTTP %d): %s", e.StatusCode, strings.Join(messages, "; "))
}

// ListItem is one entry of a list of IDs, such as blocked TLDs or blocklists.
type ListItem struct {
	ID string `json:"id"`
}

// response is the envelope NextDNS wraps every answer in.
type response struct {
	Data   json.RawMessage `json:"data"`
	Errors []ErrorDetail   `json:"errors"`
}

// Do sends a request to path (for example "/profiles") and decodes the
// response's "data" field into out. body and out may be nil.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	if method != http.MethodGet {
		if id := profileIDFromPath(path); id != "" {
			// The lock is a channel with room for one value, so waiting for it
			// can stop when the context is cancelled.
			lock := c.profileLock(id)
			select {
			case lock <- struct{}{}:
				defer func() { <-lock }()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}
		payload = b
	}

	// When NextDNS rate limits the API key, wait and try again. A change
	// keeps its profile's lock while it waits.
	status, raw, err := c.send(ctx, method, path, payload)
	for _, wait := range c.rateLimitWaits {
		if status != http.StatusTooManyRequests {
			break
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		status, raw, err = c.send(ctx, method, path, payload)
	}
	if err != nil {
		return err
	}

	// Always try to read the body, whatever the status code: NextDNS sends
	// useful errors with 4xx and 5xx, and sometimes with HTTP 200 too.
	var parsed response
	parseErr := json.Unmarshal(raw, &parsed)

	if len(parsed.Errors) > 0 {
		return &APIError{StatusCode: status, Errors: parsed.Errors}
	}
	if status >= 400 {
		return &APIError{StatusCode: status, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if parseErr != nil {
		return fmt.Errorf("%s %s: decoding response: %w", method, path, parseErr)
	}
	if err := json.Unmarshal(parsed.Data, out); err != nil {
		return fmt.Errorf("%s %s: decoding response data: %w", method, path, err)
	}

	return nil
}

// send sends one request and returns the status code and body of the answer.
// If the body cannot be read, it still returns the status code.
func (c *Client) send(ctx context.Context, method, path string, payload []byte) (int, []byte, error) {
	var reqBody io.Reader
	if payload != nil {
		reqBody = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reqBody)
	if err != nil {
		return 0, nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, nil, fmt.Errorf("%s %s: reading response: %w", method, path, err)
	}
	return res.StatusCode, raw, nil
}

// profileLock returns the lock for changes to the given profile.
func (c *Client) profileLock(id string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.profileLocks == nil {
		c.profileLocks = map[string]chan struct{}{}
	}
	lock, ok := c.profileLocks[id]
	if !ok {
		lock = make(chan struct{}, 1)
		c.profileLocks[id] = lock
	}
	return lock
}

// profileIDFromPath returns the profile ID in a path like "/profiles/abc123/security",
// or "" if the path is not about one profile.
func profileIDFromPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/profiles/")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}
