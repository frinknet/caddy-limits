package limits

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"

	"github.com/frinknet/caddy-plugin-template/pkg/config"
)

func newLimits(t *testing.T, body string) *Limits {
	t.Helper()

	var l Limits
	if err := l.UnmarshalCaddyfile(caddyfile.NewTestDispenser(body)); err != nil {
		t.Fatalf("UnmarshalCaddyfile error: %v", err)
	}
	if err := l.Provision(caddy.Context{}); err != nil {
		t.Fatalf("Provision error: %v", err)
	}
	if err := l.Validate(); err != nil {
		t.Fatalf("Validate error: %v", err)
	}
	return &l
}

func okHandler() caddyhttp.Handler {
	return caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return nil
	})
}

func serve(t *testing.T, l *Limits, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	if err := l.ServeHTTP(rec, r, okHandler()); err != nil {
		t.Fatalf("ServeHTTP error: %v", err)
	}
	return rec
}

func TestHitRate(t *testing.T) {
	l := newLimits(t, "limits {\n\thitrate 1r/s 1\n}")

	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", rec.Code)
	}
	rec := serve(t, l, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429", rec.Code)
	}
	if got := rec.Body.String(); got != "rate limit exceeded\n" {
		t.Errorf("body = %q", got)
	}
}

func TestHitRateDefaultBurst(t *testing.T) {
	l := newLimits(t, "limits {\n\thitrate 2r/s\n}")

	if l.burst != 2 {
		t.Fatalf("burst = %v, want 2", l.burst)
	}
	for i := 0; i < 2; i++ {
		if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i+1, rec.Code)
		}
	}
	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request = %d, want 429", rec.Code)
	}
}

func TestHitRateRefills(t *testing.T) {
	l := newLimits(t, "limits {\n\thitrate 100r/s 1\n}")

	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", rec.Code)
	}
	time.Sleep(30 * time.Millisecond)
	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("request after refill = %d, want 200", rec.Code)
	}
}

func TestMaxConn(t *testing.T) {
	l := newLimits(t, "limits {\n\tmaxconn 1\n}")

	entered := make(chan struct{})
	release := make(chan struct{})
	blocking := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
		return nil
	})

	done := make(chan error, 1)
	go func() {
		rec := httptest.NewRecorder()
		done <- l.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil), blocking)
	}()

	<-entered

	rec := serve(t, l, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent request = %d, want 429", rec.Code)
	}
	if got := rec.Body.String(); got != "too many concurrent requests\n" {
		t.Errorf("body = %q", got)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first request error: %v", err)
	}

	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("request after release = %d, want 200", rec.Code)
	}
}

func TestProbeBan(t *testing.T) {
	l := newLimits(t, "limits {\n\tprobeban 2 1m 403\n}")

	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", rec.Code)
	}
	rec := serve(t, l, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("second request = %d, want 403", rec.Code)
	}
	if got := rec.Body.String(); got != "too many probes\n" {
		t.Errorf("body = %q", got)
	}
	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusForbidden {
		t.Fatalf("request during ban = %d, want 403", rec.Code)
	}
}

func TestProbeBanExpires(t *testing.T) {
	l := newLimits(t, "limits {\n\tprobeban 2 1s 403\n}")

	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", rec.Code)
	}
	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusForbidden {
		t.Fatalf("second request = %d, want 403", rec.Code)
	}

	past := time.Now().Add(-time.Minute)
	l.mu.Lock()
	p := l.clients["192.0.2.1"]
	p.probe.bannedUntil = past
	p.expiry = past
	l.swept = past
	l.mu.Unlock()
	l.sweep(time.Now())

	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("request after expiry = %d, want 200", rec.Code)
	}
}

func TestBodySize(t *testing.T) {
	l := newLimits(t, "limits {\n\tbodysize 5\n}")

	tooBig := httptest.NewRequest("POST", "/", strings.NewReader("123456"))
	tooBig.ContentLength = 6
	rec := serve(t, l, tooBig)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request = %d, want 413", rec.Code)
	}
	if got := rec.Body.String(); got != "request body too large\n" {
		t.Errorf("body = %q", got)
	}

	fits := httptest.NewRequest("POST", "/", strings.NewReader("12345"))
	fits.ContentLength = 5
	if rec := serve(t, l, fits); rec.Code != http.StatusOK {
		t.Fatalf("sized request = %d, want 200", rec.Code)
	}
}

func TestBodySizeUnknownLength(t *testing.T) {
	l := newLimits(t, "limits {\n\tbodysize 5\n}")

	var readErr error
	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		_, readErr = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		return nil
	})

	r := httptest.NewRequest("POST", "/", strings.NewReader("123456789"))
	r.ContentLength = -1
	rec := httptest.NewRecorder()
	if err := l.ServeHTTP(rec, r, next); err != nil {
		t.Fatalf("ServeHTTP error: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if readErr == nil {
		t.Fatal("read error = nil, want a MaxBytesError")
	}
}

func TestBandwidth(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		minElapsed time.Duration
	}{
		{name: "paced", body: "limits {\n\tbandwidth 10k\n}", minElapsed: 900 * time.Millisecond},
		{name: "burst", body: "limits {\n\tbandwidth 10k 20k\n}", minElapsed: 0},
	}

	for _, tc := range tests {
		l := newLimits(t, tc.body)

		var written int
		var writeErr error
		next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			w.WriteHeader(http.StatusOK)
			written, writeErr = w.Write([]byte(strings.Repeat("x", 20480)))
			return nil
		})

		rec := httptest.NewRecorder()
		start := time.Now()
		if err := l.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil), next); err != nil {
			t.Fatalf("%s: ServeHTTP error: %v", tc.name, err)
		}
		elapsed := time.Since(start)

		if writeErr != nil {
			t.Errorf("%s: write error: %v", tc.name, writeErr)
		}
		if written != 20480 {
			t.Errorf("%s: written = %d, want 20480", tc.name, written)
		}
		if elapsed < tc.minElapsed {
			t.Errorf("%s: elapsed = %v, want >= %v", tc.name, elapsed, tc.minElapsed)
		}
	}
}

func TestBandwidthPerClient(t *testing.T) {
	l := newLimits(t, "limits {\n\tbandwidth 10k 20k\n}")

	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("x", 20480)))
		return nil
	})

	first := httptest.NewRequest("GET", "/", nil)
	first.RemoteAddr = "203.0.113.1:1234"
	second := httptest.NewRequest("GET", "/", nil)
	second.RemoteAddr = "203.0.113.2:1234"

	for _, r := range []*http.Request{first, second} {
		rec := httptest.NewRecorder()
		start := time.Now()
		if err := l.ServeHTTP(rec, r, next); err != nil {
			t.Fatalf("ServeHTTP error: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("client %s: elapsed = %v, want < 500ms", r.RemoteAddr, elapsed)
		}
	}
}

func TestProvisionRejectsBadBandwidth(t *testing.T) {
	for _, body := range []string{"nope", "0", "10k 0", "10k nope"} {
		l := Limits{Config: config.Config{Bandwidth: body}}
		if err := l.Provision(caddy.Context{}); err == nil {
			t.Errorf("Provision(%q) succeeded, want error", body)
		}
	}
}

func TestClientIPFromVar(t *testing.T) {
	l := newLimits(t, "limits {\n\thitrate 1r/s 1\n}")

	ctx := context.Background()
	caddyhttp.SetVar(ctx, caddyhttp.ClientIPVarKey, "203.0.113.9")
	r := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	if rec := serve(t, l, r); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", rec.Code)
	}
	if rec := serve(t, l, r); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429", rec.Code)
	}

	other := httptest.NewRequest("GET", "/", nil)
	other.RemoteAddr = "198.51.100.7:1234"
	if rec := serve(t, l, other); rec.Code != http.StatusOK {
		t.Fatalf("other client = %d, want 200", rec.Code)
	}
}

func TestNoLimitsPassesThrough(t *testing.T) {
	l := new(Limits)
	if rec := serve(t, l, httptest.NewRequest("GET", "/", nil)); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestValidateRejectsEmpty(t *testing.T) {
	l := new(Limits)
	if err := l.Provision(caddy.Context{}); err != nil {
		t.Fatalf("Provision error: %v", err)
	}
	if err := l.Validate(); err == nil {
		t.Fatal("Validate succeeded, want error")
	}
}

func TestProvisionRejectsBadValues(t *testing.T) {
	tests := []Limits{
		{Config: config.Config{HitRate: &config.HitRate{Rate: "nope"}}},
		{Config: config.Config{ProbeBan: &config.ProbeBan{Count: 1, Window: "nope", Code: 403}}},
		{Config: config.Config{ProbeBan: &config.ProbeBan{Count: 1, Window: "1m", Code: 99}}},
		{Config: config.Config{BodySize: "nope"}},
		{Config: config.Config{BodySize: "0"}},
	}
	for i := range tests {
		if err := tests[i].Provision(caddy.Context{}); err == nil {
			t.Errorf("case %d: Provision succeeded, want error", i)
		}
	}
}

func TestSweepDropsExpiredState(t *testing.T) {
	l := newLimits(t, "limits {\n\thitrate 1r/s 1\n\tprobeban 5 1m 403\n\tmaxconn 2\n}")

	now := time.Now()
	l.mu.Lock()
	l.clients["203.0.113.1"] = &client{expiry: now.Add(-time.Minute)}
	l.clients["203.0.113.2"] = &client{expiry: now.Add(-time.Minute), conns: 1}
	l.swept = now.Add(-2 * time.Minute)
	l.mu.Unlock()

	l.sweep(now)

	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.clients) != 1 {
		t.Errorf("clients = %d, want 1 (the in-flight one)", len(l.clients))
	}
	if _, ok := l.clients["203.0.113.2"]; !ok {
		t.Error("in-flight client was swept")
	}
	if _, ok := l.clients["203.0.113.1"]; ok {
		t.Error("idle client was not swept")
	}
}
