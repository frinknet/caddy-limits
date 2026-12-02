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
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"

	"github.com/frinknet/caddy-plugin-template/pkg/config"
)

func TestUploadBandwidth(t *testing.T) {
	l := newLimits(t, "limits {\n\tuploadbandwidth 10k\n}")

	var readErr error
	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		_, readErr = io.ReadAll(r.Body)
		return nil
	})

	r := httptest.NewRequest("POST", "/", strings.NewReader(strings.Repeat("x", 20480)))
	r.ContentLength = 20480
	rec := httptest.NewRecorder()
	start := time.Now()
	if err := l.ServeHTTP(rec, r, next); err != nil {
		t.Fatalf("ServeHTTP error: %v", err)
	}
	elapsed := time.Since(start)

	if readErr != nil {
		t.Errorf("read error: %v", readErr)
	}
	if elapsed < 900*time.Millisecond {
		t.Errorf("elapsed = %v, want >= 900ms", elapsed)
	}
}

func TestQuota(t *testing.T) {
	l := newLimits(t, "limits {\n\tquota 3 1m\n}")

	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return nil
	})

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		if err := l.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil), next); err != nil {
			t.Fatalf("request %d error: %v", i+1, err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i+1, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	if err := l.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil), next); err != nil {
		t.Fatalf("third request error: %v", err)
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request = %d, want 429", rec.Code)
	}
	if got := rec.Body.String(); got != "quota exceeded\n" {
		t.Errorf("body = %q", got)
	}
}

func TestGlobalMaxConn(t *testing.T) {
	l := newLimits(t, "limits {\n\tglobalmaxconn 1\n}")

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

	other := httptest.NewRequest("GET", "/", nil)
	other.RemoteAddr = "203.0.113.5:1234"
	rec := httptest.NewRecorder()
	if err := l.ServeHTTP(rec, other, okHandler()); err != nil {
		t.Fatalf("second request error: %v", err)
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429", rec.Code)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first request error: %v", err)
	}
}

func TestKey(t *testing.T) {
	l := newLimits(t, "limits {\n\tkey {http.request.header.X-Api-Key}\n\thitrate 1r/s 1\n}")

	ctx := context.Background()
	caddyhttp.SetVar(ctx, caddyhttp.ClientIPVarKey, "192.0.2.1")
	repl := caddy.NewReplacer()
	ctx = context.WithValue(ctx, caddy.ReplacerCtxKey, repl)

	newReq := func(key string) *http.Request {
		repl.Set("http.request.header.X-Api-Key", key)
		r := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
		r.Header.Set("X-Api-Key", key)
		return r
	}

	if rec := serve(t, l, newReq("a")); rec.Code != http.StatusOK {
		t.Fatalf("first key request = %d, want 200", rec.Code)
	}
	if rec := serve(t, l, newReq("a")); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second key request = %d, want 429", rec.Code)
	}
	if rec := serve(t, l, newReq("b")); rec.Code != http.StatusOK {
		t.Fatalf("other key request = %d, want 200", rec.Code)
	}
}

func TestProvisionRejectsBadExtras(t *testing.T) {
	tests := []Limits{
		{Config: config.Config{UploadBandwidth: "nope"}},
		{Config: config.Config{UploadBandwidth: "0"}},
		{Config: config.Config{Quota: &config.Quota{Size: "nope", Window: "1d"}}},
		{Config: config.Config{Quota: &config.Quota{Size: "1m", Window: "nope"}}},
		{Config: config.Config{GlobalHitRate: &config.HitRate{Rate: "nope"}}},
	}
	for i := range tests {
		if err := tests[i].Provision(caddy.Context{}); err == nil {
			t.Errorf("case %d: Provision succeeded, want error", i)
		}
	}
}

func TestValidateRejectsEmptyExtras(t *testing.T) {
	l := new(Limits)
	if err := l.Provision(caddy.Context{}); err != nil {
		t.Fatalf("Provision error: %v", err)
	}
	if err := l.Validate(); err == nil {
		t.Fatal("Validate succeeded, want error")
	}
}
