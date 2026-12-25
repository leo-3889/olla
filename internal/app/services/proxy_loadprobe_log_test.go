package services

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/thushan/olla/internal/adapter/balancer"
	appconfig "github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
)

// A knob that cannot do its job must say so at boot. least-load with the probe
// off runs as priority, which looks like a balancer that does nothing.

type loggedLine struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

func captureLoadProbeLog(t *testing.T, cfg appconfig.ProxyConfig) []loggedLine {
	t.Helper()

	var buf bytes.Buffer
	s := &ProxyServiceWrapper{
		config: &cfg,
		logger: logger.NewPlainStyledLogger(slog.New(slog.NewJSONHandler(&buf, nil))),
	}
	s.logLoadProbeConfig()

	var lines []loggedLine
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var l loggedLine
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("unparseable log line %q: %v", line, err)
		}
		lines = append(lines, l)
	}
	return lines
}

func hasLine(lines []loggedLine, level, substr string) bool {
	for _, l := range lines {
		if l.Level == level && strings.Contains(l.Msg, substr) {
			return true
		}
	}
	return false
}

func TestLogLoadProbeConfig(t *testing.T) {
	for _, tc := range []struct {
		balancer string
		enabled  bool
		level    string
		msg      string
	}{
		{balancer.DefaultBalancerLeastLoad, true, "INFO", "Load tracking armed"},
		{balancer.DefaultBalancerPriority, true, "INFO", "Load tracking armed"},
		{balancer.DefaultBalancerLeastLoad, false, "WARN", "runs as"},
		{balancer.DefaultBalancerPriority, false, "", ""},
	} {
		lines := captureLoadProbeLog(t, appconfig.ProxyConfig{
			LoadBalancer: tc.balancer, LoadProbe: appconfig.LoadProbeConfig{Enabled: tc.enabled},
		})
		if tc.level == "" {
			if len(lines) != 0 {
				t.Errorf("the default configuration must log nothing, got %+v", lines)
			}
			continue
		}
		if len(lines) != 1 || !hasLine(lines, tc.level, tc.msg) {
			t.Errorf("%s enabled=%v: got %+v, want one %s with %q", tc.balancer, tc.enabled, lines, tc.level, tc.msg)
		}
	}
}
