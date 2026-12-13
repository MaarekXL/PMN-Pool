package pmn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestWeightedWorkUsesVerifiedTierAndTarget(t *testing.T) {
	target := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(1))
	for _, tc := range []struct {
		tier uint32
		h18  bool
		want int64
	}{
		{0, true, 90}, {7, true, 1080}, {0, false, 120}, {4, false, 200},
	} {
		got, err := WeightedWork(target, tc.tier, tc.h18)
		if err != nil || got.Cmp(big.NewInt(tc.want)) != 0 {
			t.Fatalf("tier %d h18=%v: %v, %v; want %d", tc.tier, tc.h18, got, err, tc.want)
		}
	}
	if _, err := WeightedWork(target, 7, false); err == nil {
		t.Fatal("pre-H18 work accepted an H18-only tier")
	}
}

func TestAllocateConservesFullRewardAndBreaksTies(t *testing.T) {
	work := map[string]*big.Int{"c": big.NewInt(1), "a": big.NewInt(1), "b": big.NewInt(1)}
	credits := allocate(work, big.NewInt(3), math.MaxUint64-1)
	want := (uint64(math.MaxUint64) - 1) / 3
	if len(credits) != 3 || credits[0].Wallet != "a" || credits[1].Wallet != "b" || credits[2].Wallet != "c" ||
		credits[0].Amount != want+1 || credits[1].Amount != want+1 || credits[2].Amount != want {
		t.Fatalf("unexpected credits: %+v", credits)
	}
}

func TestDurablePPLNSWindow(t *testing.T) {
	dsn := os.Getenv("PMN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PMN_TEST_DATABASE_URL to use a PostgreSQL test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	poolAddress := "test-" + uuid.NewString()
	ledger, err := Open(ctx, dsn, "testnet", poolAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	insert := func(id byte, wallet string, weight int64) int64 {
		t.Helper()
		sequence, err := ledger.Record(ctx, Share{
			ProofID: [32]byte{id}, Wallet: wallet, Worker: "rig01", DAA: 3001,
			Tier: 0, ShareTarget: [32]byte{31: 1}, WeightedWork: big.NewInt(weight),
		})
		if err != nil {
			t.Fatal(err)
		}
		return sequence
	}
	insert(1, "wallet-a", 50)
	anchor := insert(2, "wallet-b", 30)
	if duplicate := insert(2, "wallet-a", 5000); duplicate != 0 {
		t.Fatal("duplicate share was credited to a different wallet")
	}
	insert(3, "wallet-a", 1000)

	// Reopen the ledger after closing its database connections.
	ledger.Close()
	reopened, err := Open(ctx, dsn, "testnet", poolAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	defer reopened.db.Exec(ctx, `DELETE FROM pmn_shares WHERE ledger = $1`, reopened.namespace)
	request := httptest.NewRequest(http.MethodGet, "/pmn/pplns?anchor="+strconv.FormatInt(anchor, 10)+"&window_work=50&reward_sompi=101", nil)
	response := httptest.NewRecorder()
	reopened.ServePreview(response, request)
	var got Preview
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &got) != nil {
		t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
	}
	wanted := map[string]Credit{"wallet-a": {Work: "20", Amount: 40}, "wallet-b": {Work: "30", Amount: 61}}
	if len(got.Credits) != 2 || got.IncludedWork != "50" || got.Reward != 101 {
		t.Fatalf("unexpected preview: %+v", got)
	}
	for _, credit := range got.Credits {
		if want := wanted[credit.Wallet]; want.Work != credit.Work || want.Amount != credit.Amount {
			t.Fatalf("wrong amount for %s: %+v", credit.Wallet, credit)
		}
	}
	other, err := Open(ctx, dsn, "mainnet", poolAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err = other.Preview(ctx, anchor, big.NewInt(50), 101); !errors.Is(err, ErrUnknownAnchor) {
		t.Fatalf("cross-network window: %v", err)
	}
}

func TestCandidateRecoversFromInterruptedDelivery(t *testing.T) {
	dsn := os.Getenv("PMN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PMN_TEST_DATABASE_URL to use a PostgreSQL test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	address := "candidate-" + uuid.NewString()
	ledger, err := Open(ctx, dsn, "testnet", address)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	defer ledger.db.Exec(ctx, `DELETE FROM pmn_shares WHERE ledger = $1`, ledger.namespace)
	defer ledger.db.Exec(ctx, `DELETE FROM pmn_block_candidates WHERE ledger = $1`, ledger.namespace)
	data := []byte{1, 2, 3}
	share := Share{
		ProofID: [32]byte{1}, Wallet: "wallet", WeightedWork: big.NewInt(500),
		CandidateHash: make([]byte, 32), CandidateData: data,
	}
	seq, err := ledger.Record(ctx, share)
	if err != nil || seq == 0 {
		t.Fatalf("record candidate share: seq=%d, err=%v", seq, err)
	}
	if duplicate, err := ledger.Record(ctx, share); err != nil || duplicate != 0 {
		t.Fatalf("replay reinserted candidate: seq=%d, err=%v", duplicate, err)
	}
	first, err := ledger.ClaimCandidate(ctx)
	if err != nil || first == nil || first.Attempt != 1 {
		t.Fatalf("initial reservation: %+v, %v", first, err)
	}
	reopened, err := Open(ctx, dsn, "testnet", address)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if pending, err := reopened.ClaimCandidate(ctx); err != nil || pending != nil {
		t.Fatalf("candidate was claimed before its reservation expired: %+v, %v", pending, err)
	}
	if _, err := reopened.db.Exec(ctx, `UPDATE pmn_block_candidates SET next_attempt = now() WHERE ledger = $1`, reopened.namespace); err != nil {
		t.Fatal(err)
	}
	recovered, err := reopened.ClaimCandidate(ctx)
	if err != nil || recovered == nil || recovered.Attempt != 2 || !bytes.Equal(recovered.Data, data) {
		t.Fatalf("recovered candidate: %+v, %v", recovered, err)
	}
	if applied, err := ledger.CompleteCandidate(ctx, *first, CandidateRejected); err != nil || applied {
		t.Fatalf("outdated delivery overwrote recovery: applied=%v, err=%v", applied, err)
	}
	if applied, err := reopened.CompleteCandidate(ctx, *recovered, CandidateAccepted); err != nil || !applied {
		t.Fatalf("recovered delivery was lost: applied=%v, err=%v", applied, err)
	}
	var status CandidateStatus
	var anchor int64
	if err := reopened.db.QueryRow(ctx, `SELECT status, share_seq FROM pmn_block_candidates WHERE ledger = $1`, reopened.namespace).Scan(&status, &anchor); err != nil || status != CandidateAccepted || anchor != seq {
		t.Fatalf("stored status=%s anchor=%d: %v", status, anchor, err)
	}
}

func TestHardenedLedgerRejectsTCPAndTCPFallbacks(t *testing.T) {
	for _, dsn := range []string{
		"host=127.0.0.1 dbname=pmn user=pmn_runtime sslmode=disable",
		"host=/var/run/postgresql,127.0.0.1 dbname=pmn user=pmn_runtime sslmode=disable",
	} {
		_, err := OpenLocalExisting(context.Background(), dsn, "testnet", "fixture")
		if err == nil || !strings.Contains(err.Error(), "Unix socket") {
			t.Fatalf("expected a Unix socket requirement, got %v", err)
		}
	}
}
