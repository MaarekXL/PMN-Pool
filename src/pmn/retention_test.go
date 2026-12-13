package pmn

import (
	"context"
	"errors"
	"math/big"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func retentionTestDSN(t *testing.T, ctx context.Context) string {
	t.Helper()
	dsn := os.Getenv("PMN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PMN_TEST_DATABASE_URL to use a PostgreSQL test database")
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	schema := "pmn_retention_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	if parsed, _ := url.Parse(dsn); parsed != nil && (parsed.Scheme == "postgres" || parsed.Scheme == "postgresql") {
		params := parsed.Query()
		params.Set("search_path", schema)
		params.Set("default_transaction_isolation", "repeatable read")
		parsed.RawQuery = strings.ReplaceAll(params.Encode(), "+", "%20")
		dsn = parsed.String()
	} else {
		dsn += " search_path=" + schema + " default_transaction_isolation='repeatable read'"
	}
	return dsn
}

func TestShareRetentionPreservesAccountingAndReplayProtection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dsn := retentionTestDSN(t, ctx)
	legacy, err := Open(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	makeShare := func(id byte, wallet string) Share {
		return Share{ProofID: [32]byte{id}, Wallet: wallet, WeightedWork: big.NewInt(10), TemplateTime: time.Now().UTC()}
	}
	insert := func(day int, share Share) int64 {
		t.Helper()
		seq, err := legacy.Record(ctx, share)
		if err != nil || seq == 0 {
			t.Fatalf("legacy share: %d %v", seq, err)
		}
		if _, err := legacy.db.Exec(ctx, `UPDATE pmn_shares SET received_at = $1 WHERE seq = $2`,
			today.AddDate(0, 0, day).Add(23*time.Hour), seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	obsolete := insert(-6, makeShare(1, "obsolete"))
	insert(-5, makeShare(2, "alice"))
	block := [32]byte{3}
	oldCandidate := makeShare(3, "bob")
	oldCandidate.CandidateHash, oldCandidate.CandidateData = block[:], []byte{3}
	anchor := insert(-4, oldCandidate)
	crossMidnight := makeShare(4, "alice")
	lastOldSeq := insert(-1, crossMidnight)
	window := big.NewInt(20)
	if err := legacy.EnableRetention(ctx, window); err != nil {
		t.Fatal(err)
	}
	ledger, err := OpenExisting(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err := ledger.EnableRetention(ctx, window); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	if seq, err := ledger.Record(ctx, crossMidnight); seq != 0 || err != nil {
		t.Fatalf("cross-day replay: %d %v", seq, err)
	}
	oldReplay := makeShare(1, "obsolete")
	oldReplay.TemplateTime = today.AddDate(0, 0, -6)
	if seq, err := ledger.Record(ctx, oldReplay); seq != 0 || !errors.Is(err, ErrExpiredTemplate) {
		t.Fatalf("expired template: %d %v", seq, err)
	}
	newSeq, err := ledger.Record(ctx, makeShare(5, "bob"))
	if err != nil || newSeq <= lastOldSeq {
		t.Fatalf("partitioned share sequence: %d %v", newSeq, err)
	}
	preview, err := ledger.Preview(ctx, newSeq, window, 100)
	if err != nil || len(preview.Credits) != 2 || preview.Credits[0].Amount != 50 || preview.Credits[1].Amount != 50 {
		t.Fatalf("cross-day PPLNS window: %+v %v", preview, err)
	}
	dry, err := ledger.MaintainShareRetention(ctx, true)
	if err != nil || dry.Result != "eligible" || len(dry.Retired) != 0 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	run, err := ledger.MaintainShareRetention(ctx, false)
	if err != nil || run.Result != "protected-window" || len(run.Retired) != 1 || run.Retired[0] != today.AddDate(0, 0, -6).Format(time.DateOnly) {
		t.Fatalf("purge with a pending candidate: %+v %v", run, err)
	}
	if _, err := ledger.Preview(ctx, obsolete, window, 100); !errors.Is(err, ErrPrunedWindow) {
		t.Fatalf("purged anchor: %v", err)
	}
	if seq, err := ledger.Record(ctx, oldReplay); seq != 0 || !errors.Is(err, ErrExpiredTemplate) {
		t.Fatalf("replay after purging the proof: %d %v", seq, err)
	}
	if _, err := ledger.Preview(ctx, anchor, big.NewInt(30), 100); !errors.Is(err, ErrPrunedWindow) {
		t.Fatalf("truncated PPLNS window: %v", err)
	}
	claimed, err := ledger.ClaimCandidate(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claim existing candidate: %v %v", claimed, err)
	}
	if ok, err := ledger.CompleteCandidate(ctx, *claimed, CandidateAccepted); err != nil || !ok {
		t.Fatalf("accept candidate: %t %v", ok, err)
	}
	reward := ConfirmedReward{BlockHash: block, TxID: [32]byte{7}, Window: window, Amount: 105}
	if ok, err := ledger.CreditConfirmedPPLNS(ctx, reward); err != nil || !ok {
		t.Fatalf("credit after initial purge: %t %v", ok, err)
	}
	if err := ledger.FinalizeBlockAccounting(ctx, block, "credited"); err != nil {
		t.Fatal(err)
	}
	run, err = ledger.MaintainShareRetention(ctx, false)
	if err != nil || len(run.Retired) != 2 || run.Result != "within-retention" {
		t.Fatalf("purge with finalized accounting: %+v %v", run, err)
	}
	if ok, err := ledger.CreditConfirmedPPLNS(ctx, reward); err != nil || ok {
		t.Fatalf("credit replay after purging the anchor: %t %v", ok, err)
	}
	var creditTotal string
	if err := ledger.db.QueryRow(ctx, `SELECT sum(amount_sompi)::text FROM pmn_reward_credits`).Scan(&creditTotal); err != nil || creditTotal != "95" {
		t.Fatalf("durable reward credits: %s %v", creditTotal, err)
	}
	current := makeShare(8, "bob")
	current.CandidateHash, current.CandidateData = []byte(strings.Repeat("a", 32)), []byte{8}
	if seq, err := ledger.Record(ctx, current); err != nil || seq <= newSeq {
		t.Fatalf("new candidate write: %d %v", seq, err)
	}
	if got, err := ledger.ClaimCandidate(ctx); err != nil || got == nil || string(got.Hash) != string(current.CandidateHash) {
		t.Fatalf("new candidate queue: %+v %v", got, err)
	}
	other, err := OpenExisting(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var writers sync.WaitGroup
	start := make(chan struct{})
	inserted := make(chan int64, 2)
	duplicate := makeShare(9, "alice")
	for _, writer := range []*Ledger{ledger, other} {
		writers.Go(func() {
			<-start
			seq, err := writer.Record(ctx, duplicate)
			if err != nil {
				t.Errorf("concurrent share write: %v", err)
			}
			inserted <- seq
		})
	}
	close(start)
	writers.Wait()
	if first, second := <-inserted, <-inserted; (first == 0) == (second == 0) {
		t.Fatalf("concurrent proof recorded sequence values %d and %d", first, second)
	}
}

func TestTestnetRetentionCalibratesAndReusesSixHoursOfWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dsn := retentionTestDSN(t, ctx)
	mainnet, err := Open(ctx, dsn, "mainnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	_, err = mainnet.EnableTestnetRetention(ctx)
	mainnet.Close()
	if err == nil {
		t.Fatal("mainnet accepted testnet window calibration")
	}
	legacy, err := Open(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	end := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
	start := end.Add(-6 * time.Hour)
	block := [32]byte{5}
	insert := func(id byte, received time.Time, wallet string, weight int64) {
		t.Helper()
		share := Share{ProofID: [32]byte{id}, Wallet: wallet, WeightedWork: big.NewInt(weight)}
		if id == 5 {
			share.CandidateHash, share.CandidateData = block[:], []byte{5}
		}
		seq, err := legacy.Record(ctx, share)
		if err != nil || seq == 0 {
			t.Fatalf("record fixture: %d %v", seq, err)
		}
		if _, err := legacy.db.Exec(ctx, `UPDATE pmn_shares SET received_at = $1 WHERE seq = $2`, received, seq); err != nil {
			t.Fatal(err)
		}
	}
	insert(1, start.Add(-time.Millisecond), "older", 100)
	insert(2, start, "boundary", 500)
	if _, err := legacy.EnableTestnetRetention(ctx); !errors.Is(err, ErrCalibrationHistory) {
		t.Fatalf("calibration with less than six hours: %v", err)
	}
	var installed bool
	if err := legacy.db.QueryRow(ctx, `SELECT to_regclass('pmn_share_retention') IS NOT NULL`).Scan(&installed); err != nil || installed {
		t.Fatalf("incomplete calibration created retention: %t %v", installed, err)
	}
	insert(3, start.Add(time.Millisecond), "alice", 7)
	insert(4, end.Add(-time.Hour), "bob", 13)
	insert(5, end, "alice", 19)
	calibration, err := legacy.EnableTestnetRetention(ctx)
	if err != nil || !calibration.Start.Equal(start) || !calibration.End.Equal(end) || calibration.ShareCount != 3 || calibration.WindowWork != "39" {
		t.Fatalf("wrong six-hour weighted sample: %+v %v", calibration, err)
	}
	ledger, err := OpenExisting(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	candidate, err := ledger.ClaimCandidate(ctx)
	if err != nil || candidate == nil {
		t.Fatalf("claim existing candidate: %v %v", candidate, err)
	}
	if ok, err := ledger.CompleteCandidate(ctx, *candidate, CandidateAccepted); err != nil || !ok {
		t.Fatalf("accept candidate: %t %v", ok, err)
	}
	reward := ConfirmedReward{BlockHash: block, TxID: [32]byte{6}, Amount: 410}
	if ok, err := ledger.CreditConfirmedPPLNS(ctx, reward); err != nil || !ok {
		t.Fatalf("credit with the configured window: %t %v", ok, err)
	}
	var alice, bob string
	if err := ledger.db.QueryRow(ctx, `SELECT sum(amount_sompi) FILTER (WHERE wallet = 'alice')::text,
		sum(amount_sompi) FILTER (WHERE wallet = 'bob')::text FROM pmn_reward_credits`).Scan(&alice, &bob); err != nil || alice != "246" || bob != "123" {
		t.Fatalf("window credits: alice=%s bob=%s %v", alice, bob, err)
	}
	if seq, err := ledger.Record(ctx, Share{ProofID: [32]byte{9}, Wallet: "carol", WeightedWork: big.NewInt(90), TemplateTime: time.Now()}); err != nil || seq == 0 {
		t.Fatalf("write after calibration: %d %v", seq, err)
	}
	if repeated, err := ledger.EnableTestnetRetention(ctx); err != nil || repeated != calibration {
		t.Fatalf("repeat setup changed the fixed window: %+v %v", repeated, err)
	}
}

func TestPPLNSGroupsPagesAndProratesTheOldestShare(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ledger, err := Open(ctx, retentionTestDSN(t, ctx), "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	var anchor int64
	if err := ledger.db.QueryRow(ctx, `WITH recorded AS (
		INSERT INTO pmn_shares (ledger, proof_id, wallet, worker, daa, tier, share_target, weighted_work)
		SELECT $1, decode(lpad(to_hex(i), 64, '0'), 'hex'), CASE WHEN i = 1 THEN 'alice' ELSE 'bob' END,
			'rig', 0, 0, decode(repeat('00', 32), 'hex'), 10
		FROM generate_series(1, 20001) AS i ORDER BY i RETURNING seq
	) SELECT max(seq) FROM recorded`, ledger.namespace).Scan(&anchor); err != nil {
		t.Fatal(err)
	}
	preview, err := ledger.Preview(ctx, anchor, big.NewInt(200001), 200001)
	if err != nil || preview.IncludedWork != "200001" || len(preview.Credits) != 2 {
		t.Fatalf("multi-page preview: %+v %v", preview, err)
	}
	if preview.Credits[0] != (Credit{Wallet: "alice", Work: "1", Amount: 1}) ||
		preview.Credits[1] != (Credit{Wallet: "bob", Work: "200000", Amount: 200000}) {
		t.Fatalf("wrong cutoff distribution: %+v", preview.Credits)
	}
}
