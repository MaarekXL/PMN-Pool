package keryxstratum

import (
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestDashboardDrawsWithoutPanicking(t *testing.T) {
	ring := newLogRing(50)
	logger := zap.New(&ringCore{LevelEnabler: zap.InfoLevel, ring: ring}).Sugar()
	logger.Infow("inference request sent", "request", strings.Repeat("ab", 32), "worker", "rig01", "since_observed", 1500*time.Millisecond)
	logger.Warnw("prepared service transaction remains pending", "component", "hidden")
	sh := &shareHandler{stats: map[string]*WorkStats{"rig01": {WorkerName: "rig01", StartTime: time.Now().Add(-time.Minute), LastShare: time.Now()}}}
	sh.stats["rig01"].SharesDiff.Store(3.4)
	relay := &serviceRelay{state: relayState{Tasks: map[string]*relayTask{"aa": {ID: "aa"}}, Pending: map[string]*relayTX{}},
		seenAt: map[string]time.Time{"aa": time.Now().Add(-3 * time.Second)}, sentAt: map[string]time.Time{"aa": time.Now()}, answeredAt: map[string]time.Time{}, lastRequest: "aa"}
	d := newDashboard(BridgeConfig{Network: "testnet", StratumPort: "127.0.0.1:5555", PayoutAddress: "keryxtest:" + strings.Repeat("q", 61)}, ring)
	d.sh, d.service, d.strikes = sh, relay, newStrikeMonitor("127.0.0.1:1", strings.Repeat("a2", 32), strings.Repeat("d8", 32), nil)
	null, _ := os.Open(os.DevNull)
	stdout := os.Stdout
	os.Stdout = null
	defer func() { os.Stdout = stdout }()
	d.draw()
	lines := ring.tail(10)
	if len(lines) != 2 || strings.Contains(lines[1].text, "hidden") || !strings.Contains(lines[0].text, "abababab…") {
		t.Fatalf("unexpected log lines: %+v", lines)
	}
}
