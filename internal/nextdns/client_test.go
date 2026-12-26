package nextdns

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient returns a client that talks to a fake NextDNS server, which
// answers every request with the given status code and body.
func newTestClient(t *testing.T, status int, body string, check func(r *http.Request)) *Client {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	client := NewClient("test-key")
	client.BaseURL = server.URL
	return client
}

func TestDoSendsRequest(t *testing.T) {
	client := newTestClient(t, http.StatusOK, `{"data":{}}`, func(r *http.Request) {
		if got := r.Header.Get("X-Api-Key"); got != "test-key" {
			t.Errorf("X-Api-Key = %q, want %q", got, "test-key")
		}
		if r.Method != http.MethodPatch || r.URL.Path != "/profiles/abc123" {
			t.Errorf("request = %s %s, want PATCH /profiles/abc123", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"name":"Home"}` {
			t.Errorf("body = %s", body)
		}
	})

	err := client.Do(t.Context(), http.MethodPatch, "/profiles/abc123", map[string]string{"name": "Home"}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDoDecodesData(t *testing.T) {
	client := newTestClient(t, http.StatusOK, `{"data":{"id":"abc123","name":"Home"}}`, nil)

	var profile struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := client.Do(t.Context(), http.MethodGet, "/profiles/abc123", nil, &profile); err != nil {
		t.Fatal(err)
	}
	if profile.ID != "abc123" || profile.Name != "Home" {
		t.Errorf("profile = %+v", profile)
	}
}

func TestDoNoContent(t *testing.T) {
	client := newTestClient(t, http.StatusNoContent, "", nil)

	var out struct{}
	if err := client.Do(t.Context(), http.MethodDelete, "/profiles/abc123", nil, &out); err != nil {
		t.Fatal(err)
	}
}

func TestDoErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantMsg string
	}{
		{
			// Issues #1 and #2: a 5xx body must be parsed, never discarded.
			name:    "server error with errors list",
			status:  http.StatusInternalServerError,
			body:    `{"errors":[{"code":"internalServerError"}]}`,
			wantMsg: "NextDNS API error (HTTP 500): internalServerError",
		},
		{
			name:    "server error without JSON",
			status:  http.StatusBadGateway,
			body:    "Bad Gateway\n",
			wantMsg: "NextDNS API error (HTTP 502): Bad Gateway",
		},
		{
			name:    "client error with detail and parameter",
			status:  http.StatusBadRequest,
			body:    `{"errors":[{"code":"invalid","detail":"Invalid TLD","source":{"parameter":"id"}}]}`,
			wantMsg: "NextDNS API error (HTTP 400): invalid: Invalid TLD (parameter: id)",
		},
		{
			// Response recorded from the real API.
			name:    "client error with pointer",
			status:  http.StatusBadRequest,
			body:    `{"errors":[{"code":"enum","source":{"pointer":"/logs/retention"},"detail":"` + "`/logs/retention`" + ` must be equal to one of the allowed values."}]}`,
			wantMsg: "NextDNS API error (HTTP 400): enum: `/logs/retention` must be equal to one of the allowed values. (at /logs/retention)",
		},
		{
			// NextDNS sometimes reports errors with HTTP 200.
			name:    "errors with HTTP 200",
			status:  http.StatusOK,
			body:    `{"errors":[{"code":"duplicate"}]}`,
			wantMsg: "NextDNS API error (HTTP 200): duplicate",
		},
		{
			name:    "several errors",
			status:  http.StatusBadRequest,
			body:    `{"errors":[{"code":"invalid"},{"code":"required"}]}`,
			wantMsg: "NextDNS API error (HTTP 400): invalid; required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t, tt.status, tt.body, nil)

			err := client.Do(t.Context(), http.MethodGet, "/profiles", nil, nil)

			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error = %v, want *APIError", err)
			}
			if apiErr.StatusCode != tt.status {
				t.Errorf("StatusCode = %d, want %d", apiErr.StatusCode, tt.status)
			}
			if err.Error() != tt.wantMsg {
				t.Errorf("message = %q, want %q", err.Error(), tt.wantMsg)
			}
		})
	}
}

func TestDoRefusesRedirectToAnotherHost(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("other host received a request (X-Api-Key = %q)", r.Header.Get("X-Api-Key"))
	}))
	t.Cleanup(other.Close)

	redirecting := httptest.NewServer(http.RedirectHandler(other.URL+"/profiles", http.StatusFound))
	t.Cleanup(redirecting.Close)

	client := NewClient("test-key")
	client.BaseURL = redirecting.URL

	err := client.Do(t.Context(), http.MethodGet, "/profiles", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "refusing redirect") {
		t.Fatalf("error = %v, want a refused redirect", err)
	}
}

func TestDoFollowsRedirectOnSameHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"name":"Home"}}`)
	}))
	t.Cleanup(server.Close)

	client := NewClient("test-key")
	client.BaseURL = server.URL

	var out struct {
		Name string `json:"name"`
	}
	if err := client.Do(t.Context(), http.MethodGet, "/old", nil, &out); err != nil {
		t.Fatal(err)
	}
	if out.Name != "Home" {
		t.Errorf("name = %q, want %q", out.Name, "Home")
	}
}

func TestDoSendsChangesToOneProfileOneAtATime(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	client := NewClient("test-key")
	client.BaseURL = server.URL

	var wg sync.WaitGroup
	for _, section := range []string{"security", "privacy", "settings", "denylist", "allowlist"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := client.Do(t.Context(), http.MethodPatch, "/profiles/abc123/"+section, map[string]bool{}, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if got := maxInFlight.Load(); got != 1 {
		t.Errorf("NextDNS received %d changes to the same profile at once, want 1", got)
	}
}

func TestProfileIDFromPath(t *testing.T) {
	tests := map[string]string{
		"/profiles":                          "",
		"/profiles/abc123":                   "abc123",
		"/profiles/abc123/security":          "abc123",
		"/profiles/abc123/rewrites/r910xzju": "abc123",
		"/privacy/blocklists":                "",
	}
	for path, want := range tests {
		if got := profileIDFromPath(path); got != want {
			t.Errorf("profileIDFromPath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestDoStopsWaitingWhenCancelled(t *testing.T) {
	// The server reports each request it receives, then holds it until the
	// test ends.
	reached := make(chan string, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached <- r.URL.Path
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	client := NewClient("test-key")
	client.BaseURL = server.URL

	// A first change reaches the server and holds the profile's lock.
	go func() {
		_ = client.Do(context.Background(), http.MethodPatch, "/profiles/abc123/security", map[string]bool{}, nil)
	}()
	<-reached

	// A second change to the same profile waits for the lock, and must return
	// as soon as its context is cancelled, without reaching the server.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := client.Do(ctx, http.MethodPatch, "/profiles/abc123/privacy", map[string]bool{}, nil)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Do returned after %s, want right after the cancellation", elapsed)
	}
	select {
	case path := <-reached:
		t.Errorf("%s reached the server while waiting for the profile lock", path)
	default:
	}
}

// rateLimitBody is what NextDNS answers with HTTP 429.
const rateLimitBody = `{"errors":[{"code":"rateLimit"}]}`

// newRateLimitedClient returns a client whose fake server answers the first
// limited requests with HTTP 429, then HTTP 204. It counts the requests and
// checks that each one carries the whole body.
func newRateLimitedClient(t *testing.T, limited int32) (*Client, *atomic.Int32) {
	t.Helper()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"name":"Office"}` {
			t.Errorf("body = %q, want the whole body on every try", body)
		}
		if requests.Add(1) <= limited {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, rateLimitBody)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	client := NewClient("test-key")
	client.BaseURL = server.URL
	return client, &requests
}

func TestDoRetriesWhenRateLimited(t *testing.T) {
	client, requests := newRateLimitedClient(t, 2)
	client.rateLimitWaits = []time.Duration{0, 0, 0}

	err := client.Do(t.Context(), http.MethodPatch, "/profiles/abc123", map[string]string{"name": "Office"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
}

func TestDoGivesUpWhenStillRateLimited(t *testing.T) {
	client, requests := newRateLimitedClient(t, 100)
	client.rateLimitWaits = []time.Duration{0, 0}

	err := client.Do(t.Context(), http.MethodPatch, "/profiles/abc123", map[string]string{"name": "Office"}, nil)

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("error = %v, want the HTTP 429 error", err)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3 (one try and two retries)", got)
	}
}

func TestDoStopsRetryingWhenCancelled(t *testing.T) {
	client, requests := newRateLimitedClient(t, 100)
	client.rateLimitWaits = []time.Duration{time.Hour}

	// The first request takes a few milliseconds, so the deadline falls
	// during the one-hour wait.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := client.Do(ctx, http.MethodPatch, "/profiles/abc123", map[string]string{"name": "Office"}, nil)

	// Only the wait returns the context's error as it is; a cancelled request
	// would wrap it with the method and path.
	if err != context.DeadlineExceeded {
		t.Errorf("error = %v, want context.DeadlineExceeded from the wait", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Do returned after %s, want right after the cancellation", elapsed)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}
