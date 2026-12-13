package keryxstratum

import (
	"context"
	"math"
	"time"

	"github.com/keryx-labs/keryx-stratum-bridge/src/pmn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

var pmnStorageFreeBytes = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pmn_share_storage_free_bytes",
	Help: "Available bytes on the configured PostgreSQL filesystem.",
})

var pmnStoragePaused = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pmn_share_storage_paused",
	Help: "One when PMN has paused mining because the storage reserve cannot be guaranteed.",
})

var pmnOldestSharePartition = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pmn_oldest_share_partition_timestamp_seconds",
	Help: "UTC starting time of the oldest PMN share partition.",
})

func monitorPMNStorage(ctx context.Context, path string, reserve uint64, ledger *pmn.Ledger, logger *zap.SugaredLogger) *atomic.Bool {
	ready := new(atomic.Bool)
	lastState := ""
	checkDisk := func() {
		free, err := availableStorage(path)
		state := "ready"
		if err != nil {
			state = "unavailable"
			pmnStorageFreeBytes.Set(math.NaN())
		} else {
			pmnStorageFreeBytes.Set(float64(free))
			if free < reserve {
				state = "paused"
			} else if free < 2*reserve {
				state = "low"
			}
		}
		canMine := state == "ready" || state == "low"
		ready.Store(canMine)
		if canMine {
			pmnStoragePaused.Set(0)
		} else {
			pmnStoragePaused.Set(1)
		}
		if state != lastState {
			if state != "ready" {
				logger.Warnw("PMN share storage state changed", "state", state, "path", path, "free_bytes", free, "reserve_bytes", reserve, "error", err)
			} else if lastState != "" {
				logger.Infow("PMN share storage recovered", "free_bytes", free)
			}
			lastState = state
		}
	}
	checkOldest := func() {
		query, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		oldest, err := ledger.OldestShareDay(query)
		if err != nil || oldest.IsZero() {
			pmnOldestSharePartition.Set(math.NaN())
			return
		}
		pmnOldestSharePartition.Set(float64(oldest.Unix()))
	}
	checkDisk()
	go func() {
		disk := time.NewTicker(5 * time.Second)
		oldest := time.NewTicker(time.Minute)
		defer disk.Stop()
		defer oldest.Stop()
		checkOldest()
		for {
			select {
			case <-ctx.Done():
				return
			case <-disk.C:
				checkDisk()
			case <-oldest.C:
				checkOldest()
			}
		}
	}()
	return ready
}
