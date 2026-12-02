// Package config parses the limits Caddyfile directive into the JSON
// shape of the handler, and the value formats the directive accepts:
// rates, sizes, and time windows.
package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

// Config is the JSON shape of the limits handler. Every field is
// optional; an empty Config is a handler that does nothing.
type Config struct {
	// Key names the placeholder that identifies a client. It defaults
	// to the client IP.
	Key string `json:"key,omitempty"`

	HitRate   *HitRate  `json:"hitrate,omitempty"`
	MaxConn   int       `json:"maxconn,omitempty"`
	ProbeBan  *ProbeBan `json:"probeban,omitempty"`
	BodySize  string    `json:"bodysize,omitempty"`
	Bandwidth string    `json:"bandwidth,omitempty"`

	UploadBandwidth string `json:"uploadbandwidth,omitempty"`
	Quota           *Quota `json:"quota,omitempty"`

	GlobalHitRate *HitRate `json:"globalhitrate,omitempty"`
	GlobalMaxConn int      `json:"globalmaxconn,omitempty"`
}

// HitRate is a token bucket that refills at Rate tokens per second and
// holds at most Burst tokens. A request costs one token.
type HitRate struct {
	Rate  string `json:"rate"`
	Burst int    `json:"burst,omitempty"`
}

// ProbeBan bans a client for Window after Count requests inside any
// Window, answering with Code while the ban lasts.
type ProbeBan struct {
	Count  int    `json:"count"`
	Window string `json:"window"`
	Code   int    `json:"code"`
}

// Quota is a byte budget per client per Window.
type Quota struct {
	Size   string `json:"size"`
	Window string `json:"window"`
}

// Parse reads a limits directive from d. Both shapes are accepted:
//
//	limits {
//		hitrate 10r/s 20
//		bodysize 1m
//	}
//
//	limits bodysize 1m
func Parse(d *caddyfile.Dispenser) (*Config, error) {
	cfg := new(Config)
	seen := map[string]bool{}

	for d.Next() {
		if args := d.RemainingArgs(); len(args) > 0 {
			if err := cfg.parseEntry(seen, args[0], args[1:]); err != nil {
				return nil, err
			}
		}
		for d.NextBlock(0) {
			if err := cfg.parseEntry(seen, d.Val(), d.RemainingArgs()); err != nil {
				return nil, err
			}
		}
	}
	if len(seen) == 0 {
		return nil, errors.New("limits: no settings")
	}
	return cfg, nil
}

func (c *Config) parseEntry(seen map[string]bool, key string, rest []string) error {
	key = strings.ToLower(key)
	if key == "" {
		return errors.New("limits: expected a setting")
	}

	if seen[key] {
		return fmt.Errorf("limits: %s is set more than once", key)
	}
	seen[key] = true

	switch key {
	case "key":
		if len(rest) != 1 || rest[0] == "" {
			return errors.New("limits: key needs <placeholder>")
		}
		c.Key = rest[0]

	case "hitrate", "globalhitrate":
		hit, err := parseHitRate(rest)
		if err != nil {
			return err
		}
		if key == "hitrate" {
			c.HitRate = hit
		} else {
			c.GlobalHitRate = hit
		}

	case "maxconn", "globalmaxconn":
		if len(rest) != 1 {
			return fmt.Errorf("limits: %s needs <n>", key)
		}
		n, err := strconv.Atoi(rest[0])
		if err != nil {
			return fmt.Errorf("limits: invalid %s %q", key, rest[0])
		}
		if n <= 0 {
			return fmt.Errorf("limits: %s must be greater than zero", key)
		}
		if key == "maxconn" {
			c.MaxConn = n
		} else {
			c.GlobalMaxConn = n
		}

	case "probeban":
		if len(rest) != 3 {
			return errors.New("limits: probeban needs <n> <window> <code>")
		}
		n, err := strconv.Atoi(rest[0])
		if err != nil {
			return fmt.Errorf("limits: invalid probe count %q", rest[0])
		}
		if n <= 0 {
			return errors.New("limits: probe count must be greater than zero")
		}
		if _, err := ParseWindow(rest[1]); err != nil {
			return err
		}
		code, err := strconv.Atoi(rest[2])
		if err != nil {
			return fmt.Errorf("limits: invalid probe code %q", rest[2])
		}
		if code < 100 || code > 599 {
			return fmt.Errorf("limits: probe code %d is not a valid HTTP status", code)
		}
		c.ProbeBan = &ProbeBan{Count: n, Window: rest[1], Code: code}

	case "bodysize":
		if len(rest) != 1 {
			return errors.New("limits: bodysize needs <size>")
		}
		size, err := ParseSize(rest[0])
		if err != nil {
			return err
		}
		if size <= 0 {
			return errors.New("limits: bodysize must be greater than zero")
		}
		c.BodySize = rest[0]

	case "bandwidth", "uploadbandwidth":
		rate, burst, err := parseBandwidth(rest)
		if err != nil {
			return err
		}
		value := rest[0]
		if burst != rate {
			value += " " + rest[1]
		}
		if key == "bandwidth" {
			c.Bandwidth = value
		} else {
			c.UploadBandwidth = value
		}

	case "quota":
		if len(rest) != 2 {
			return errors.New("limits: quota needs <size> <window>")
		}
		size, err := ParseSize(rest[0])
		if err != nil {
			return err
		}
		if size <= 0 {
			return errors.New("limits: quota must be greater than zero")
		}
		if _, err := ParseWindow(rest[1]); err != nil {
			return err
		}
		c.Quota = &Quota{Size: rest[0], Window: rest[1]}

	default:
		return fmt.Errorf("limits: unknown setting %q", key)
	}
	return nil
}

func parseHitRate(rest []string) (*HitRate, error) {
	if len(rest) < 1 || len(rest) > 2 {
		return nil, errors.New("limits: hitrate needs <rate> [<burst>]")
	}
	if _, err := ParseRate(rest[0]); err != nil {
		return nil, err
	}
	hit := &HitRate{Rate: rest[0]}
	if len(rest) == 2 {
		burst, err := strconv.Atoi(rest[1])
		if err != nil {
			return nil, fmt.Errorf("limits: invalid burst %q", rest[1])
		}
		if burst <= 0 {
			return nil, errors.New("limits: burst must be greater than zero")
		}
		hit.Burst = burst
	}
	return hit, nil
}

func parseBandwidth(rest []string) (int64, int64, error) {
	if len(rest) < 1 || len(rest) > 2 {
		return 0, 0, errors.New("limits: bandwidth needs <rate> [<burst>]")
	}
	rate, err := ParseSize(strings.TrimSuffix(strings.ToLower(rest[0]), "/s"))
	if err != nil {
		return 0, 0, err
	}
	if rate <= 0 {
		return 0, 0, errors.New("limits: bandwidth must be greater than zero")
	}
	burst := rate
	if len(rest) == 2 {
		burst, err = ParseSize(rest[1])
		if err != nil {
			return 0, 0, err
		}
		if burst <= 0 {
			return 0, 0, errors.New("limits: bandwidth burst must be greater than zero")
		}
	}
	return rate, burst, nil
}

// ParseRate reads a rate such as "10", "10r/s", "10/s", "1r/m", or
// "5r/h" and returns tokens per second. A bare number is per second.
func ParseRate(s string) (float64, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, errors.New("limits: empty rate")
	}

	per := float64(time.Second)
	num := s
	if i := strings.IndexByte(s, '/'); i >= 0 {
		num = s[:i]
		switch unit := s[i+1:]; unit {
		case "s", "sec", "secs", "second", "seconds":
			per = float64(time.Second)
		case "m", "min", "mins", "minute", "minutes":
			per = float64(time.Minute)
		case "h", "hr", "hrs", "hour", "hours":
			per = float64(time.Hour)
		case "d", "day", "days":
			per = float64(24 * time.Hour)
		default:
			return 0, fmt.Errorf("limits: unknown rate period %q", s[i+1:])
		}
	}

	num = strings.TrimSuffix(num, "r")
	n, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0, fmt.Errorf("limits: invalid rate %q", s)
	}
	if n <= 0 {
		return 0, fmt.Errorf("limits: rate %q must be greater than zero", s)
	}
	return n * float64(time.Second) / per, nil
}

// ParseSize reads a size such as "1024", "10k", "1m", "1g", or "10kb"
// and returns bytes. K, M, and G are powers of 1024.
func ParseSize(s string) (int64, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, errors.New("limits: empty size")
	}
	s = strings.TrimSuffix(s, "b")

	mult := int64(1)
	if len(s) > 0 {
		switch s[len(s)-1] {
		case 'k':
			mult = 1 << 10
			s = s[:len(s)-1]
		case 'm':
			mult = 1 << 20
			s = s[:len(s)-1]
		case 'g':
			mult = 1 << 30
			s = s[:len(s)-1]
		}
	}

	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("limits: invalid size %q", s)
	}
	if n < 0 {
		return 0, fmt.Errorf("limits: size %q must not be negative", s)
	}
	return n * mult, nil
}

// ParseWindow reads a window such as "30s", "1m", "2h", "1d", or a
// bare number of seconds.
func ParseWindow(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("limits: empty window")
	}

	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	if days := strings.TrimSuffix(strings.ToLower(s), "d"); days != s {
		if n, err := strconv.ParseInt(days, 10, 64); err == nil {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	return 0, fmt.Errorf("limits: invalid window %q", s)
}
