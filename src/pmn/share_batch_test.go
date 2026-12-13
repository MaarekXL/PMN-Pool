package pmn

import (
	"context"
	"errors"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestShareQueueBackpressure(t *testing.T) {
	ledger := &Ledger{writes: make(chan ledgerWrite, shareQueueCapacity), writeContext: context.Background()}
	for range shareQueueCapacity {
		ledger.writes <- ledgerWrite{}
	}
	if sequence, err := ledger.Record(context.Background(), Share{Wallet: "wallet", WeightedWork: big.NewInt(1)}); sequence != 0 || !errors.Is(err, ErrShareQueueFull) {
		t.Fatalf("full queue returned sequence=%d, err=%v", sequence, err)
	}
	if len(ledger.writes) != shareQueueCapacity {
		t.Fatal("full queue changed capacity")
	}
}

func TestShareBatchPreservesCandidateOrder(t *testing.T) {
	dsn := os.Getenv("PMN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PMN_TEST_DATABASE_URL to use a PostgreSQL test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ledger, err := Open(ctx, dsn, "testnet", "batch-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	defer ledger.db.Exec(ctx, `DELETE FROM pmn_shares WHERE ledger = $1`, ledger.namespace)
	defer ledger.db.Exec(ctx, `DELETE FROM pmn_block_candidates WHERE ledger = $1`, ledger.namespace)

	// Hold the writer so the earlier shares arrive together and bracket the candidate.
	head := candidateTurn{ready: make(chan struct{}), done: make(chan struct{})}
	ledger.writes <- ledgerWrite{ctx: ctx, turn: &head}
	select {
	case <-head.ready:
	case <-ctx.Done():
		t.Fatal("writer did not reach the first marker")
	}
	push := func(id byte, wallet string) chan writeResult {
		result := make(chan writeResult, 1)
		ledger.writes <- ledgerWrite{ctx: ctx, result: result, row: shareRow{
			proofID: [32]byte{id}, wallet: wallet, work: "5",
		}}
		return result
	}
	early := push(1, "earlier-wallet")
	duplicate := push(1, "duplicate-wallet")
	candidate := make(chan writeResult, 1)
	go func() {
		sequence, err := ledger.Record(ctx, Share{
			ProofID: [32]byte{2}, Wallet: "candidate-wallet", WeightedWork: big.NewInt(5),
			CandidateHash: make([]byte, 32), CandidateData: []byte{1},
		})
		candidate <- writeResult{sequence: sequence, err: err}
	}()
	for len(ledger.writes) != 3 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("candidate did not queue its marker")
	}
	late := push(3, "later-wallet")
	select {
	case <-early:
		t.Fatal("a share was acknowledged while the writer was held")
	default:
	}
	close(head.done)

	read := func(c chan writeResult) int64 {
		t.Helper()
		select {
		case result := <-c:
			if result.err != nil {
				t.Fatal(result.err)
			}
			return result.sequence
		case <-ctx.Done():
			t.Fatal("missing write result")
			return 0
		}
	}
	first, replay, anchor, after := read(early), read(duplicate), read(candidate), read(late)
	if first <= 0 || replay != 0 || !(first < anchor && anchor < after) {
		t.Fatalf("unexpected sequences: first=%d duplicate=%d candidate=%d later=%d", first, replay, anchor, after)
	}
	preview, err := ledger.Preview(ctx, anchor, big.NewInt(10), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Credits) != 2 || preview.Credits[0].Wallet != "candidate-wallet" ||
		preview.Credits[1].Wallet != "earlier-wallet" || preview.Credits[0].Amount != 50 || preview.Credits[1].Amount != 50 {
		t.Fatalf("incorrect candidate window: %+v", preview)
	}
}
