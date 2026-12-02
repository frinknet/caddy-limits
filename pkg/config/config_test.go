package config

import (
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

func TestParseRate(t *testing.T) {
	tests := []struct {
		in      string
		want    float64
		wantErr bool
	}{
		{in: "10", want: 10},
		{in: "10r/s", want: 10},
		{in: "10/s", want: 10},
		{in: "10R/S", want: 10},
		{in: "1r/m", want: 1.0 / 60.0},
		{in: "60r/m", want: 1},
		{in: "1r/h", want: 1.0 / 3600.0},
		{in: "2.5", want: 2.5},
		{in: " 5 ", want: 5},
		{in: "", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "0", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "10r/x", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseRate(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseRate(%q) = %v, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseRate(%q) error: %v", tc.in, err)
			continue
		}
		if diff := got - tc.want; diff > 1e-9 || diff < -1e-9 {
			t.Errorf("ParseRate(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{in: "0", want: 0},
		{in: "1024", want: 1024},
		{in: "10k", want: 10 * 1024},
		{in: "10kb", want: 10 * 1024},
		{in: "1m", want: 1 << 20},
		{in: "1M", want: 1 << 20},
		{in: "1g", want: 1 << 30},
		{in: " 2k ", want: 2 * 1024},
		{in: "", wantErr: true},
		{in: "1z", wantErr: true},
		{in: "kb", wantErr: true},
		{in: "-1k", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseSize(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSize(%q) = %v, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSize(%q) error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseSize(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseWindow(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{in: "30s", want: 30 * time.Second},
		{in: "1m", want: time.Minute},
		{in: "2h", want: 2 * time.Hour},
		{in: "1d", want: 24 * time.Hour},
		{in: "45", want: 45 * time.Second},
		{in: " 10s ", want: 10 * time.Second},
		{in: "", wantErr: true},
		{in: "soon", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseWindow(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseWindow(%q) = %v, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseWindow(%q) error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseWindow(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseBlock(t *testing.T) {
	d := caddyfile.NewTestDispenser(`limits {
		hitrate 10r/s 20
		maxconn 5
		probeban 3 1m 403
		bodysize 1m
		bandwidth 100k
	}`)

	cfg, err := Parse(d)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if cfg.HitRate == nil || cfg.HitRate.Rate != "10r/s" || cfg.HitRate.Burst != 20 {
		t.Errorf("HitRate = %+v", cfg.HitRate)
	}
	if cfg.MaxConn != 5 {
		t.Errorf("MaxConn = %d, want 5", cfg.MaxConn)
	}
	if cfg.ProbeBan == nil || cfg.ProbeBan.Count != 3 || cfg.ProbeBan.Window != "1m" || cfg.ProbeBan.Code != 403 {
		t.Errorf("ProbeBan = %+v", cfg.ProbeBan)
	}
	if cfg.BodySize != "1m" {
		t.Errorf("BodySize = %q, want 1m", cfg.BodySize)
	}
	if cfg.Bandwidth != "100k" {
		t.Errorf("Bandwidth = %q, want 100k", cfg.Bandwidth)
	}
}

func TestParseInline(t *testing.T) {
	d := caddyfile.NewTestDispenser("limits bodysize 10k")

	cfg, err := Parse(d)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if cfg.BodySize != "10k" {
		t.Errorf("BodySize = %q, want 10k", cfg.BodySize)
	}
	if cfg.HitRate != nil || cfg.MaxConn != 0 || cfg.ProbeBan != nil || cfg.Bandwidth != "" {
		t.Errorf("unexpected settings: %+v", cfg)
	}
}

func TestParseBandwidthForms(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "limits bandwidth 10k", want: "10k"},
		{in: "limits bandwidth 10k/s", want: "10k/s"},
		{in: "limits bandwidth 10k 20k", want: "10k 20k"},
		{in: "limits bandwidth 10k 10k", want: "10k"},
	}

	for _, tc := range tests {
		cfg, err := Parse(caddyfile.NewTestDispenser(tc.in))
		if err != nil {
			t.Errorf("Parse(%q) error: %v", tc.in, err)
			continue
		}
		if cfg.Bandwidth != tc.want {
			t.Errorf("Parse(%q) Bandwidth = %q, want %q", tc.in, cfg.Bandwidth, tc.want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	tests := []string{
		"limits {\n\tnope 1\n}",
		"limits {\n\thitrate\n}",
		"limits {\n\thitrate 0\n}",
		"limits {\n\thitrate 1r/s 0\n}",
		"limits {\n\thitrate 1r/s nope\n}",
		"limits {\n\tmaxconn 0\n}",
		"limits {\n\tmaxconn nope\n}",
		"limits {\n\tprobeban 3 1m 99\n}",
		"limits {\n\tprobeban 3 nope 403\n}",
		"limits {\n\tprobeban 3 1m nope\n}",
		"limits {\n\tbodysize nope\n}",
		"limits {\n\tbandwidth\n}",
		"limits {\n\tbandwidth 0\n}",
		"limits {\n\tbandwidth nope\n}",
		"limits {\n\tbandwidth 10k 0\n}",
		"limits {\n\tbandwidth 10k nope\n}",
		"limits {\n\tbodysize 0\n}",
		"limits {\n\tmaxconn 1\n\tmaxconn 2\n}",
		"limits {\n\thitrate 1r/s\n\thitrate 2r/s\n}",
		"limits {\n}",
	}

	for _, body := range tests {
		d := caddyfile.NewTestDispenser(body)
		if _, err := Parse(d); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", body)
		}
	}
}
