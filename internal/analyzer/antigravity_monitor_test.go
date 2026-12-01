package analyzer

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
)

// antigravityPeriodicConfigured 只看配置存在且启用（与 workbuddy/dsh 同型判定）。
func TestAntigravityPeriodicConfigured(t *testing.T) {
	enabled := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	if !antigravityPeriodicConfigured(enabled) {
		t.Fatalf("enabled antigravity must be periodic configured")
	}

	disabled := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: false},
	}}
	if antigravityPeriodicConfigured(disabled) {
		t.Fatalf("disabled antigravity must not be periodic configured")
	}

	missing := &config.Config{}
	if antigravityPeriodicConfigured(missing) {
		t.Fatalf("missing antigravity config must not be periodic configured")
	}

	if antigravityPeriodicConfigured(nil) {
		t.Fatalf("nil config must not be periodic configured")
	}
}

func TestHasMonitorTargetsAntigravity(t *testing.T) {
	enabled := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	if !HasMonitorTargets(enabled) {
		t.Fatalf("enabled antigravity must count as a monitor target")
	}

	disabled := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: false},
	}}
	if HasMonitorTargets(disabled) {
		t.Fatalf("disabled antigravity must not count as a monitor target")
	}
}

// 装配：仅启用 antigravity 时恰注册 1 个 client 名为 "antigravity" 的
// periodicSubmitter，请求为无日期的 client 源全量；未启用时不注册。
func TestSetupFromConfigAntigravityPeriodicSubmitter(t *testing.T) {
	newAnalyzerForTest := func(cfg *config.Config) *Analyzer {
		return NewFromConfig(cfg, func(context.Context, string, collector.CollectRequest) error { return nil },
			slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
	}

	enabled := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	a := newAnalyzerForTest(enabled)
	if len(a.periodicSubmitters) != 1 {
		t.Fatalf("enabled antigravity: want exactly 1 periodic submitter, got %d", len(a.periodicSubmitters))
	}
	p := a.periodicSubmitters[0]
	if p.clientName != "antigravity" {
		t.Errorf("periodic submitter client = %q, want %q", p.clientName, "antigravity")
	}
	if p.request.Source != collector.CollectSourceClient {
		t.Errorf("request Source = %q, want client", p.request.Source)
	}
	if len(p.request.Dates) != 0 {
		t.Errorf("request Dates should be empty, got %v", p.request.Dates)
	}

	disabled := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: false},
	}}
	if a := newAnalyzerForTest(disabled); len(a.periodicSubmitters) != 0 {
		t.Fatalf("disabled antigravity: want 0 periodic submitters, got %d", len(a.periodicSubmitters))
	}
}
