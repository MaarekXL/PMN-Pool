package pmn

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"
)

func TestMiningTimeSurvivesRollbacksRetirementAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture, _, _ := lotteryFixture(t)
	wallet := fixture.Pool
	dsn := retentionTestDSN(t, ctx)
	ledger, err := Open(ctx, dsn, fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ledger.Close() }()

	insertAt := func(number byte, at time.Time, worker string) {
		t.Helper()
		hash := [32]byte{number}
		_, err := ledger.db.Exec(ctx, `
			INSERT INTO pmn_shares (ledger, proof_id, wallet, worker, daa, tier, share_target, weighted_work, received_at)
			VALUES ($1, $2, $3, $4, 1, 0, $2, 1, $5) ON CONFLICT DO NOTHING`, ledger.namespace, hash[:], wallet, worker, at)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Cross the end of a UTC month in the synthetic history. Hours are kept
	// by wallet even when rigs change, or a duplicate replays much later.
	point := time.Now().UTC().AddDate(0, -2, 0)
	boundary := time.Date(point.Year(), point.Month(), 1, 0, 0, 0, 0, time.UTC)
	first := boundary.Add(-time.Minute)
	insertAt(1, first, "first-rig")
	insertAt(2, boundary, "second-rig")
	insertAt(3, boundary.Add(time.Minute), "first-rig")
	insertAt(3, boundary.Add(2*time.Minute), "replay")
	before, err := ledger.WalletMiningTime(ctx, wallet)
	if err != nil || before.ActiveMicros != (2*time.Minute).Microseconds() || !before.LastShareAt.Equal(boundary.Add(time.Minute)) {
		t.Fatalf("cross-month or replay accounting: %+v %v", before, err)
	}

	// A long offline gap adds no time. A new accepted share starts activity
	// again. The new share also gives the retention window a recent anchor.
	insertAt(4, time.Now().UTC().Add(-time.Second), "new-session")
	if err := ledger.EnableRetention(ctx, big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(ctx, dsn, fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	ledger.Close()
	ledger = reopened
	for range 2 {
		if _, err := ledger.MaintainShareRetention(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	var historical int
	if err := ledger.db.QueryRow(ctx, `SELECT count(*) FROM pmn_shares WHERE received_at < $1`, time.Now().Add(-72*time.Hour)).Scan(&historical); err != nil || historical != 0 {
		t.Fatalf("test needs to purge the old raw shares: count=%d %v", historical, err)
	}
	after, err := ledger.WalletMiningTime(ctx, wallet)
	if err != nil || after.ActiveMicros != before.ActiveMicros {
		t.Fatalf("rotation, migration, pruning or offline time changed the balance: %+v %v", after, err)
	}

	// Force the time write to fail after the share INSERT. The affected share
	// has to roll back so that a later retry can count it once.
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_mining_time ADD CONSTRAINT test_time_failure CHECK (active_micros <= 120000000)`); err != nil {
		t.Fatal(err)
	}
	next := Share{ProofID: [32]byte{5}, Wallet: wallet, WeightedWork: big.NewInt(1), TemplateTime: time.Now().UTC()}
	if _, err := ledger.Record(ctx, next); err == nil {
		t.Fatal("the fixture did not force a mining-time write failure")
	}
	if failed, err := ledger.WalletMiningTime(ctx, wallet); err != nil || failed.ActiveMicros != after.ActiveMicros {
		t.Fatalf("failed transaction changed mining time: %+v %v", failed, err)
	}
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_mining_time DROP CONSTRAINT test_time_failure`); err != nil {
		t.Fatal(err)
	}
	// Set a deterministic hour balance so the test also crosses the 24-hour
	// eligibility boundary without waiting a day.
	if _, err := ledger.db.Exec(ctx, `UPDATE pmn_mining_time SET active_micros = $3, last_share_at = clock_timestamp() - interval '1 minute'
		WHERE ledger = $1 AND wallet = $2`, ledger.namespace, wallet, (24*time.Hour - 30*time.Second).Microseconds()); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	accepted := make(chan int64, 8)
	for range cap(accepted) {
		workers.Go(func() {
			seq, err := ledger.Record(ctx, next)
			if err != nil {
				t.Errorf("retrying a durable share: %v", err)
			}
			accepted <- seq
		})
	}
	workers.Wait()
	close(accepted)
	var count int
	for sequence := range accepted {
		if sequence > 0 {
			count++
		}
	}
	got, err := ledger.WalletMiningTime(ctx, wallet)
	if err != nil || count != 1 || got.Completed24HourUnits != 1 || got.ActiveMicros < (24*time.Hour).Microseconds() ||
		got.ActiveMicros >= (24*time.Hour+2*time.Minute).Microseconds() {
		t.Fatalf("concurrent retry must accrue mining time exactly once: accepted=%d activity=%+v %v", count, got, err)
	}
}
