package sonarqube

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A 301, 302 or 303 makes net/http resend a write as a body-less GET, whose 200
// would be reported as success.
func TestRedirectDoesNotDropAWrite(t *testing.T) {
	for _, tc := range []struct {
		method   string
		status   int
		followed bool
	}{
		{http.MethodPost, http.StatusMovedPermanently, false},
		{http.MethodPost, http.StatusFound, false},
		{http.MethodPatch, http.StatusSeeOther, false},
		{http.MethodDelete, http.StatusFound, false},
		{http.MethodPost, http.StatusTemporaryRedirect, true},
		{http.MethodPost, http.StatusPermanentRedirect, true},
		{http.MethodGet, http.StatusFound, true},
	} {
		var arrived string
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/old" {
				http.Redirect(w, r, "/new", tc.status)
				return
			}
			b, _ := io.ReadAll(r.Body)
			arrived = r.Method + " " + string(b)
		})
		r := &Request{Method: tc.method, Path: "/old"}
		want := tc.method + " "
		if tc.method == http.MethodPost {
			r.RawBody, want = []byte("a=1"), want+"a=1"
		}
		_, err := c.Do(context.Background(), r, nil)
		switch {
		case tc.followed && (err != nil || arrived != want):
			t.Errorf("%s %d: err=%v arrived=%q, want %q", tc.method, tc.status, err, arrived, want)
		case !tc.followed && (StatusCode(err) != tc.status || arrived != ""):
			t.Errorf("%s %d: err=%v arrived=%q, want the %d and no second request", tc.method, tc.status, err, arrived, tc.status)
		}
	}
}

func TestRedirectKeepsTheCallersPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer srv.Close()
	ctx := context.Background()
	get := &Request{Method: http.MethodGet, Path: "/x"}

	c, _ := NewClient(srv.URL, WithRetryPolicy(RetryPolicy{}))
	if _, err := c.Do(ctx, get, nil); err == nil || !strings.Contains(err.Error(), "10 redirects") {
		t.Errorf("redirect loop: %v", err)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c, _ = NewClient(srv.URL, WithHTTPClient(hc))
	if _, err := c.Do(ctx, get, nil); StatusCode(err) != http.StatusFound {
		t.Errorf("caller's CheckRedirect ignored: %v", err)
	}
	if c.httpClient == hc {
		t.Error("caller's http.Client was not copied")
	}
}

func TestBaseURLErrorsHideCredentials(t *testing.T) {
	for _, u := range []string{
		"ftp://admin:s3cret@host",
		"admin:s3cret@host",
		"http://admin:s3cret@bad host",
		"http://admin:s3/cret@host:x",
	} {
		_, err := NewClient(u)
		if err == nil || strings.Contains(err.Error(), "s3") || strings.Contains(err.Error(), "cret") {
			t.Errorf("NewClient(%q) = %v", u, err)
		}
	}
	// Without credentials the cause is still reported.
	if _, err := NewClient("http://bad host"); err == nil || !strings.Contains(err.Error(), "invalid character") {
		t.Errorf("err = %v", err)
	}
}

func TestDotPathParameterIsRefused(t *testing.T) {
	c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("request sent to %s", r.URL.Path) })
	for _, id := range []string{".", ".."} {
		_, err := c.Do(context.Background(), &Request{Method: http.MethodDelete, Path: "/api/users/{id}", PathParams: map[string]string{"id": id}}, nil)
		if err == nil {
			t.Errorf("id %q accepted", id)
		}
	}
}

func TestPollPolicyAlwaysWaits(t *testing.T) {
	d := DefaultPollPolicy
	for in, want := range map[PollPolicy]PollPolicy{
		{}:                                     d,
		{Initial: -time.Second, Max: -1}:       d,
		{Initial: time.Millisecond}:            {Initial: time.Millisecond, Max: d.Max},
		{Max: time.Minute}:                     {Initial: d.Initial, Max: time.Minute},
		{Initial: time.Minute}:                 {Initial: time.Minute, Max: time.Minute},
		{Initial: time.Second, Max: 1}:         {Initial: time.Second, Max: time.Second},
		{Initial: 2, Max: 8 * time.Nanosecond}: {Initial: 2, Max: 8},
	} {
		if got := in.withDefaults(); got != want {
			t.Errorf("%+v became %+v, want %+v", in, got, want)
		}
	}
	// The zero policy used to spin: now it sleeps after the first check.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	checks := 0
	_ = PollPolicy{}.poll(ctx, func() (bool, error) { checks++; return false, nil })
	if checks != 1 {
		t.Errorf("%d checks in 20ms", checks)
	}
}

func TestWaitForTaskWithoutATask(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	if task, err := c.WaitForTask(context.Background(), "t1", PollPolicy{}); err == nil || task != nil {
		t.Errorf("task = %v, err = %v", task, err)
	}
}

func TestBackoffDoesNotOverflow(t *testing.T) {
	p := RetryPolicy{MinBackoff: time.Second, MaxBackoff: time.Minute}
	h := &http.Response{Header: http.Header{"Retry-After": {"10000000000"}}}
	if d := p.backoff(0, h); d != time.Minute {
		t.Errorf("huge Retry-After waits %v", d)
	}
	huge := RetryPolicy{MinBackoff: 1 << 62, MaxBackoff: math.MaxInt64}
	for range 100 {
		if d := huge.backoff(1, nil); d < 0 {
			t.Fatalf("backoff = %v", d)
		}
	}
	// A shift that wraps round to a small positive value is still the cap.
	wraps := RetryPolicy{MinBackoff: 1<<44 + 1, MaxBackoff: math.MaxInt64}
	var longest time.Duration
	for range 100 {
		longest = max(longest, wraps.backoff(20, nil))
	}
	if longest < 1<<60 {
		t.Errorf("wrapped shift caps the wait at %v", longest)
	}
}
