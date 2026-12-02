// Package limits implements the limits HTTP handler: per-client token
// buckets, concurrency caps, probe bans, request body size caps,
// response and upload bandwidth pacing, byte quotas, and server-wide
// ceilings. All state is kept in memory.
package limits

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"golang.org/x/time/rate"

	"github.com/frinknet/caddy-plugin-template/pkg/config"
)

func init() {
	caddy.RegisterModule(new(Limits))
	httpcaddyfile.RegisterHandlerDirective("limits", parseCaddyfile)
	httpcaddyfile.RegisterDirectiveOrder("limits", httpcaddyfile.Before, "root")
}

// Limits is the Caddy module. The embedded Config is the JSON shape;
// the unexported fields hold the parsed values and the in-memory state.
type Limits struct {
	config.Config

	hitRate   float64
	burst     float64
	probeN    int
	probeWin  time.Duration
	probeCode int
	bodySize  int64
	bandwidth int64
	bwBurst   int
	upload    int64
	upBurst   int
	quotaSize int64
	quotaWin  time.Duration
	key       string

	globalHitRate float64
	globalBurst   float64
	globalMaxConn int

	mu      sync.Mutex
	clients map[string]*client
	global  globalState
	swept   time.Time
}

// client is one client's state: a token bucket, in-flight requests, a
// probe counter, response and upload limiters, and a byte quota.
type client struct {
	tokens  float64
	last    time.Time
	conns   int
	probe   probe
	bw      *rate.Limiter
	up      *rate.Limiter
	quota   int64
	quotaAt time.Time
	expiry  time.Time
}

// probe is a client's probe counter and ban.
type probe struct {
	count       int
	windowStart time.Time
	bannedUntil time.Time
}

// globalState is the server-wide state.
type globalState struct {
	tokens float64
	last   time.Time
	conns  int
	bw     *rate.Limiter
	expiry time.Time
}

// CaddyModule returns the Caddy module information.
func (*Limits) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.limits",
		New: func() caddy.Module { return new(Limits) },
	}
}

// Provision parses the configured values and starts with empty state.
func (l *Limits) Provision(caddy.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.clients = make(map[string]*client)
	l.global = globalState{}

	if l.HitRate != nil {
		rate, burst, err := parseRateLimit(l.HitRate)
		if err != nil {
			return err
		}
		l.hitRate = rate
		l.burst = burst
	}

	if l.GlobalHitRate != nil {
		rate, burst, err := parseRateLimit(l.GlobalHitRate)
		if err != nil {
			return err
		}
		l.globalHitRate = rate
		l.globalBurst = burst
	}

	if l.ProbeBan != nil {
		window, err := config.ParseWindow(l.ProbeBan.Window)
		if err != nil {
			return err
		}
		if window <= 0 {
			return errors.New("limits: probeban window must be greater than zero")
		}
		if l.ProbeBan.Count <= 0 {
			return errors.New("limits: probeban count must be greater than zero")
		}
		if l.ProbeBan.Code < 100 || l.ProbeBan.Code > 599 {
			return fmt.Errorf("limits: probeban code %d is not a valid HTTP status", l.ProbeBan.Code)
		}
		l.probeN = l.ProbeBan.Count
		l.probeWin = window
		l.probeCode = l.ProbeBan.Code
	}

	if l.BodySize != "" {
		size, err := config.ParseSize(l.BodySize)
		if err != nil {
			return err
		}
		if size <= 0 {
			return errors.New("limits: bodysize must be greater than zero")
		}
		l.bodySize = size
	}

	if l.Bandwidth != "" {
		rate, burst, err := parseBandwidth(l.Bandwidth)
		if err != nil {
			return err
		}
		l.bandwidth = rate
		l.bwBurst = burst
	}

	if l.UploadBandwidth != "" {
		rate, burst, err := parseBandwidth(l.UploadBandwidth)
		if err != nil {
			return err
		}
		l.upload = rate
		l.upBurst = burst
	}

	if l.Quota != nil {
		size, err := config.ParseSize(l.Quota.Size)
		if err != nil {
			return err
		}
		if size <= 0 {
			return errors.New("limits: quota must be greater than zero")
		}
		window, err := config.ParseWindow(l.Quota.Window)
		if err != nil {
			return err
		}
		if window <= 0 {
			return errors.New("limits: quota window must be greater than zero")
		}
		l.quotaSize = size
		l.quotaWin = window
	}

	l.key = strings.TrimSpace(l.Key)
	l.globalMaxConn = l.GlobalMaxConn

	return nil
}

// Validate rejects a handler that has nothing to do.
func (l *Limits) Validate() error {
	if l.HitRate == nil && l.MaxConn <= 0 && l.ProbeBan == nil && l.bodySize <= 0 &&
		l.bandwidth <= 0 && l.upload <= 0 && l.quotaSize <= 0 &&
		l.globalHitRate <= 0 && l.globalMaxConn <= 0 {
		return errors.New("limits: no limits configured")
	}
	return nil
}

// ServeHTTP applies the configured limits in a fixed order: probe ban,
// hit rate, global hit rate, concurrency, global concurrency, quota,
// then body size. The first limit that rejects the request answers and
// the chain stops.
func (l *Limits) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	if !l.enabled() {
		return next.ServeHTTP(w, r)
	}

	now := time.Now()
	l.sweep(now)

	ip := clientIP(r)
	if l.key != "" {
		_, ctx := newReplacer(r)
		r = r.WithContext(ctx)
	}
	key := l.keyFor(r, ip)

	if l.ProbeBan != nil {
		if code, banned := l.probe(key, now); banned {
			return l.reject(w, code, "too many probes")
		}
	}

	if l.HitRate != nil && !l.allow(key, now) {
		return l.reject(w, http.StatusTooManyRequests, "rate limit exceeded")
	}

	if l.globalHitRate > 0 && !l.allowGlobal(now) {
		return l.reject(w, http.StatusTooManyRequests, "rate limit exceeded")
	}

	if l.MaxConn > 0 {
		if !l.acquire(key) {
			return l.reject(w, http.StatusTooManyRequests, "too many concurrent requests")
		}
		defer l.release(key)
	}

	if l.globalMaxConn > 0 {
		if !l.acquireGlobal() {
			return l.reject(w, http.StatusTooManyRequests, "too many concurrent requests")
		}
		defer l.releaseGlobal()
	}

	if l.quotaSize > 0 && !l.withinQuota(key, now) {
		return l.reject(w, http.StatusTooManyRequests, "quota exceeded")
	}

	if l.bodySize > 0 {
		if r.ContentLength > l.bodySize {
			return l.reject(w, http.StatusRequestEntityTooLarge, "request body too large")
		}
		r.Body = http.MaxBytesReader(w, r.Body, l.bodySize)
	}

	if l.upload > 0 {
		r.Body = &pacedReader{
			ReadCloser: r.Body,
			limiter:    l.uploadLimiter(key, now),
			burst:      l.upBurst,
			l:          l,
			key:        key,
			ctx:        r.Context(),
		}
	}

	if l.bandwidth > 0 || l.quotaSize > 0 {
		var limiter *rate.Limiter
		if l.bandwidth > 0 {
			limiter = l.responseLimiter(key, now)
		}
		w = &pacedWriter{
			ResponseWriter: w,
			limiter:        limiter,
			burst:          l.bwBurst,
			l:              l,
			key:            key,
			ctx:            r.Context(),
		}
	}

	return next.ServeHTTP(w, r)
}

// UnmarshalCaddyfile reads the directive from d.
func (l *Limits) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	cfg, err := config.Parse(d)
	if err != nil {
		return err
	}
	l.Config = *cfg
	return nil
}

func parseCaddyfile(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	var l Limits
	if err := l.UnmarshalCaddyfile(h.Dispenser); err != nil {
		return nil, err
	}
	return &l, nil
}

func parseRateLimit(hit *config.HitRate) (float64, float64, error) {
	rate, err := config.ParseRate(hit.Rate)
	if err != nil {
		return 0, 0, err
	}
	burst := hit.Burst
	if burst <= 0 {
		burst = int(math.Ceil(rate))
		if burst < 1 {
			burst = 1
		}
	}
	return rate, float64(burst), nil
}

// parseBandwidth reads a "rate [burst]" value in bytes per second.
func parseBandwidth(value string) (int64, int, error) {
	parts := strings.Fields(value)
	if len(parts) == 0 {
		return 0, 0, errors.New("limits: empty bandwidth")
	}
	rate, err := config.ParseSize(strings.TrimSuffix(strings.ToLower(parts[0]), "/s"))
	if err != nil {
		return 0, 0, err
	}
	if rate <= 0 {
		return 0, 0, errors.New("limits: bandwidth must be greater than zero")
	}
	burst := rate
	if len(parts) > 1 {
		burst, err = config.ParseSize(parts[1])
		if err != nil {
			return 0, 0, err
		}
		if burst <= 0 {
			return 0, 0, errors.New("limits: bandwidth burst must be greater than zero")
		}
	}
	if burst > math.MaxInt32 {
		return 0, 0, errors.New("limits: bandwidth burst is too large")
	}
	return rate, int(burst), nil
}

// enabled reports whether any limit is configured.
func (l *Limits) enabled() bool {
	return l.HitRate != nil || l.MaxConn > 0 || l.ProbeBan != nil || l.bodySize > 0 ||
		l.bandwidth > 0 || l.upload > 0 || l.quotaSize > 0 ||
		l.globalHitRate > 0 || l.globalMaxConn > 0
}

// reject answers with code and a plain text reason.
func (l *Limits) reject(w http.ResponseWriter, code int, reason string) error {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(reason + "\n"))
	return nil
}

// allow spends one token from the client's bucket.
func (l *Limits) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		c = &client{tokens: l.burst, last: now}
		l.clients[key] = c
	}
	if elapsed := now.Sub(c.last).Seconds(); elapsed > 0 {
		c.tokens += elapsed * l.hitRate
		if c.tokens > l.burst {
			c.tokens = l.burst
		}
		c.last = now
	}
	c.expiry = now.Add(time.Minute)

	if c.tokens < 1 {
		return false
	}
	c.tokens--
	return true
}

// allowGlobal spends one token from the server-wide bucket.
func (l *Limits) allowGlobal(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	g := &l.global
	if g.last.IsZero() || now.Sub(g.last) > time.Minute {
		g.tokens = l.globalBurst
		g.last = now
	}
	if elapsed := now.Sub(g.last).Seconds(); elapsed > 0 {
		g.tokens += elapsed * l.globalHitRate
		if g.tokens > l.globalBurst {
			g.tokens = l.globalBurst
		}
		g.last = now
	}
	g.expiry = now.Add(time.Minute)

	if g.tokens < 1 {
		return false
	}
	g.tokens--
	return true
}

// probe counts one request and reports whether the client is banned.
func (l *Limits) probe(key string, now time.Time) (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		c = &client{}
		l.clients[key] = c
	}
	p := &c.probe

	if p.bannedUntil.After(now) {
		return l.probeCode, true
	}
	if now.Sub(p.windowStart) > l.probeWin {
		p.windowStart = now
		p.count = 0
	}
	p.count++
	c.expiry = now.Add(2 * l.probeWin)

	if p.count >= l.probeN {
		p.bannedUntil = now.Add(l.probeWin)
		return l.probeCode, true
	}
	return 0, false
}

// acquire takes one concurrency slot for the client.
func (l *Limits) acquire(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		c = &client{}
		l.clients[key] = c
	}
	if c.conns >= l.MaxConn {
		return false
	}
	c.conns++
	c.expiry = time.Now().Add(time.Minute)
	return true
}

// release gives one concurrency slot back.
func (l *Limits) release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		return
	}
	c.conns--
	if c.conns <= 0 {
		c.conns = 0
	}
}

// acquireGlobal takes one server-wide concurrency slot.
func (l *Limits) acquireGlobal() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.global.conns >= l.globalMaxConn {
		return false
	}
	l.global.conns++
	return true
}

// releaseGlobal gives one server-wide concurrency slot back.
func (l *Limits) releaseGlobal() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.global.conns > 0 {
		l.global.conns--
	}
}

// withinQuota reports whether the client is still inside its byte
// budget for the current window.
func (l *Limits) withinQuota(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		return true
	}
	if c.quotaAt.IsZero() || now.Sub(c.quotaAt) > l.quotaWin {
		return true
	}
	return c.quota < l.quotaSize
}

// count adds bytes to the client's quota for the current window.
func (l *Limits) count(key string, n int) {
	if n <= 0 || l.quotaSize <= 0 {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	c, ok := l.clients[key]
	if !ok {
		c = &client{}
		l.clients[key] = c
	}
	if c.quotaAt.IsZero() || now.Sub(c.quotaAt) > l.quotaWin {
		c.quotaAt = now
		c.quota = 0
	}
	c.quota += int64(n)
	c.expiry = now.Add(l.quotaWin)
}

// responseLimiter returns the client's response pacing limiter.
func (l *Limits) responseLimiter(key string, now time.Time) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		c = &client{}
		l.clients[key] = c
	}
	if c.bw == nil {
		c.bw = rate.NewLimiter(rate.Limit(l.bandwidth), l.bwBurst)
	}
	c.expiry = now.Add(time.Minute)
	return c.bw
}

// uploadLimiter returns the client's upload pacing limiter.
func (l *Limits) uploadLimiter(key string, now time.Time) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()

	c, ok := l.clients[key]
	if !ok {
		c = &client{}
		l.clients[key] = c
	}
	if c.up == nil {
		c.up = rate.NewLimiter(rate.Limit(l.upload), l.upBurst)
	}
	c.expiry = now.Add(time.Minute)
	return c.up
}

// sweep drops state that can no longer reject anything. It runs at most
// once a minute, so a busy server does not pay for a lock and a scan on
// every request.
func (l *Limits) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.swept) < time.Minute {
		return
	}
	l.swept = now

	for key, c := range l.clients {
		if now.After(c.expiry) && c.conns == 0 {
			delete(l.clients, key)
		}
	}
	if l.global.bw != nil && now.After(l.global.expiry) {
		l.global.bw = nil
	}
}

// keyFor resolves the state key for a request: the configured
// placeholder when it yields a value, the client IP otherwise.
func (l *Limits) keyFor(r *http.Request, ip string) string {
	if l.key == "" {
		return ip
	}
	repl, _ := newReplacer(r)
	if v := repl.ReplaceKnown(l.key, ""); v != "" && v != l.key {
		return v
	}
	return ip
}

// newReplacer returns the request's replacer, adding one to the context
// when the request does not already carry one.
func newReplacer(r *http.Request) (*caddy.Replacer, context.Context) {
	if repl, ok := r.Context().Value(caddy.ReplacerCtxKey).(*caddy.Replacer); ok {
		return repl, r.Context()
	}
	repl := caddy.NewReplacer()
	return repl, context.WithValue(r.Context(), caddy.ReplacerCtxKey, repl)
}

// clientIP returns the client address Caddy resolved for the request,
// falling back to the remote address.
func clientIP(r *http.Request) string {
	if ip, ok := caddyhttp.GetVar(r.Context(), caddyhttp.ClientIPVarKey).(string); ok && ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// pacedWriter paces response bytes through the client's limiter and
// counts them against the client's quota. A write larger than the burst
// is split so one write can never exceed the limiter's capacity and
// stall forever.
type pacedWriter struct {
	http.ResponseWriter
	limiter *rate.Limiter
	burst   int
	l       *Limits
	key     string
	ctx     context.Context
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	written := 0
	defer func() { w.l.count(w.key, written) }()

	for len(p) > 0 {
		n := len(p)
		if w.limiter != nil && n > w.burst {
			n = w.burst
		}
		if w.limiter != nil {
			if err := w.limiter.WaitN(w.ctx, n); err != nil {
				return written, err
			}
		}
		nw, err := w.ResponseWriter.Write(p[:n])
		written += nw
		p = p[nw:]
		if err != nil {
			return written, err
		}
		if nw == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// Flush forwards to the underlying writer when it supports flushing.
func (w *pacedWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (w *pacedWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// pacedReader paces request body reads through the client's limiter and
// counts them against the client's quota.
type pacedReader struct {
	io.ReadCloser
	limiter *rate.Limiter
	burst   int
	l       *Limits
	key     string
	ctx     context.Context
}

func (r *pacedReader) Read(p []byte) (int, error) {
	if r.limiter != nil {
		if len(p) > r.burst {
			p = p[:r.burst]
		}
		if err := r.limiter.WaitN(r.ctx, len(p)); err != nil {
			return 0, err
		}
	}
	n, err := r.ReadCloser.Read(p)
	r.l.count(r.key, n)
	return n, err
}
