package pmn

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kaspanet/kaspad/util/bech32"
	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
	"google.golang.org/protobuf/proto"
)

func TestLotteryUsesConsensusBurnAddress(t *testing.T) {
	const explorerAddress = "keryx:qqjjd7ny5ajmvstund85wrkc6f7yewjutkamd3g9xu62w4ym2dufzqzqcfle8"
	if actual := lotteryBurnAddress("mainnet"); actual != explorerAddress {
		t.Fatalf("mainnet burn address differs from the Keryx explorer: %s", actual)
	}
	address := lotteryBurnAddress("testnet")
	prefix, _, version, err := bech32.Decode(address)
	if err != nil || prefix != "keryxtest" || version != 0 {
		t.Fatalf("invalid testnet burn address: %s %v", address, err)
	}
	mainScript, err := lotteryAddressScript("mainnet", explorerAddress, false)
	if err != nil {
		t.Fatal(err)
	}
	testScript, err := lotteryAddressScript("testnet", address, false)
	if err != nil || !sameLotteryScript(mainScript, testScript) {
		t.Fatalf("canonical output scripts must match on both networks: %v", err)
	}
}

func stageLotteryForTest(t *testing.T, ctx context.Context, ledger *Ledger, plan LotteryTransfer,
	key []byte, inputByte string) (LotteryTransfer, *lotteryTestNode, *keryxwire.RpcTransaction) {
	t.Helper()
	id := uuid.MustParse(plan.ID)
	input := LotteryInput{TxID: strings.Repeat(inputByte, 32), Index: 0, Amount: plan.Amount + lotteryNetworkFee}
	signed, err := SignLotteryTransfer(plan, []LotteryInput{input}, key)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ledger.StageLotteryTransfer(ctx, id, signed)
	if err != nil {
		t.Fatal(err)
	}
	sourceScript, err := lotteryAddressScript(plan.Network, plan.spendingAddress(), true)
	if err != nil {
		t.Fatal(err)
	}
	node := &lotteryTestNode{
		txid: out.TxID, output: signed.Transaction.Outputs[0], accept: true, score: 6100,
		funding: &keryxwire.RpcUtxosByAddressesEntry{
			Outpoint:  signed.Transaction.Inputs[0].PreviousOutpoint,
			UtxoEntry: &keryxwire.RpcUtxoEntry{Amount: input.Amount, ScriptPublicKey: sourceScript},
		},
	}
	return out, node, signed.Transaction
}

func TestLotteryOverflowBurnAndPrizeRecoverExactlyOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture, _, poolKey := lotteryFixture(t)
	reserve, reserveKey := lotteryWalletFixture(t, 2)
	winner, _ := lotteryWalletFixture(t, 3)
	dsn := retentionTestDSN(t, ctx)
	ledger, err := Open(ctx, dsn, fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ledger.Close() }()

	creditLotteryTestReward(t, ctx, ledger, 11, (lotteryReserveCap-25_000_000)*10)
	crossing := creditLotteryTestReward(t, ctx, ledger, 12, 500_000_000)
	if crossing.LotterySompi != "50000000" || crossing.ReserveSompi != "25000000" || crossing.BurnSompi != "25000000" ||
		crossing.MinersSompi != "450000000" {
		t.Fatalf("the crossing reward must fill only the remaining space: %+v", crossing)
	}
	overflow := creditLotteryTestReward(t, ctx, ledger, 13, 500_000_000)
	if overflow.ReserveSompi != "0" || overflow.BurnSompi != "50000000" {
		t.Fatalf("capped contributions must all go to burn: %+v", overflow)
	}
	replay, err := ledger.CreditConfirmedMiningReward(ctx, ConfirmedReward{
		BlockHash: [32]byte{13}, TxID: [32]byte{13, 1}, Window: big.NewInt(1), Amount: 500_000_000,
	})
	if err != nil || replay.Credited || replay.BurnSompi != overflow.BurnSompi {
		t.Fatalf("reward replay changed its overflow amount: %+v %v", replay, err)
	}

	// Simulate lost acknowledgement for the first burn. The same transfer is
	// discovered via its canonical burn output after restarting PMN.
	burnID := uuid.New()
	burn, err := ledger.PlanLotteryBurn(ctx, burnID, 0)
	if err != nil || burn.Amount != 75_000_000 || burn.Destination != lotteryBurnAddress("testnet") {
		t.Fatalf("expected the exact overflow at the canonical burn address: %+v %v", burn, err)
	}
	if _, err := ledger.PlanLotteryTransfer(ctx, burnID, reserve, 0); err == nil {
		t.Fatal("reused a burn UUID to fund the reserve")
	}
	redirected := burn
	redirected.Destination = reserve
	if _, err := SignLotteryTransfer(redirected, []LotteryInput{{TxID: strings.Repeat("ab", 32), Amount: burn.Amount + lotteryNetworkFee}}, poolKey); err == nil {
		t.Fatal("signed an overflow payment redirected away from the canonical burn address")
	}
	_, burnNode, burnTx := stageLotteryForTest(t, ctx, ledger, burn, poolKey, "ab")
	burnNode.dropReply = true
	if _, err := ledger.SendLotteryTransfer(ctx, burnID, burnNode); err == nil {
		t.Fatal("expected loss of the burn acknowledgement")
	}
	reopened, err := OpenExisting(ctx, dsn, fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	ledger.Close()
	ledger = reopened
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			if result, err := ledger.SendLotteryTransfer(ctx, burnID, burnNode); err != nil || result.Status != "confirmed" {
				t.Errorf("burn recovery: %+v %v", result, err)
			}
		})
	}
	workers.Wait()
	if len(burnNode.submissions) != 1 || !proto.Equal(burnNode.submissions[0], burnTx) {
		t.Fatalf("recovery broadcast a different or additional burn: %d attempts", len(burnNode.submissions))
	}
	if _, err := ledger.PlanLotteryBurn(ctx, uuid.New(), 0); err == nil {
		t.Fatal("a confirmed burn can be allocated again")
	}

	// A full accounting balance alone cannot pay the prize, and neither can an
	// early draw. First fund the reserve using its separately journaled transfer.
	drawAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := ledger.PlanLotteryPrize(ctx, uuid.New(), winner, drawAt); err == nil {
		t.Fatal("planned a prize without confirmed jackpot funding")
	}
	fundID := uuid.New()
	fund, err := ledger.PlanLotteryTransfer(ctx, fundID, reserve, 0)
	if err != nil || fund.Amount != lotteryReserveCap {
		t.Fatalf("reserve crossed its cap or lost the remainder: %+v %v", fund, err)
	}
	_, fundNode, _ := stageLotteryForTest(t, ctx, ledger, fund, poolKey, "cd")
	if _, err := ledger.SendLotteryTransfer(ctx, fundID, fundNode); err != nil {
		t.Fatal(err)
	}
	if state, err := ledger.SendLotteryTransfer(ctx, fundID, fundNode); err != nil || state.Status != "confirmed" {
		t.Fatalf("reserve funding confirmation: %+v %v", state, err)
	}
	if _, err := ledger.PlanLotteryPrize(ctx, uuid.New(), winner, time.Now().UTC().Add(time.Hour)); err == nil {
		t.Fatal("planned a prize before the scheduled draw")
	}
	prizeID := uuid.New()
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_lottery_cycles ADD CONSTRAINT test_reject_next_cycle CHECK (cycle = 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PlanLotteryPrize(ctx, prizeID, winner, drawAt); err == nil {
		t.Fatal("expected a failure while booking the draw and opening the next cycle")
	}
	state, err := ledger.LotteryReserveStatus(ctx)
	if err != nil || state.Cycle != 1 || state.LastDrawAt != nil {
		t.Fatalf("the failed draw booking changed the active reserve: %+v %v", state, err)
	}
	if _, err := ledger.LotteryTransferStatus(ctx, prizeID); err == nil {
		t.Fatal("failed rollover left a payable prize")
	}
	pendingOverflow := creditLotteryTestReward(t, ctx, ledger, 14, 500_000_000)
	if pendingOverflow.BurnSompi != "50000000" {
		t.Fatalf("a draw that rolled back must leave overflow allocated to burn: %+v", pendingOverflow)
	}
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_lottery_cycles DROP CONSTRAINT test_reject_next_cycle`); err != nil {
		t.Fatal(err)
	}
	prize, err := ledger.PlanLotteryPrize(ctx, prizeID, winner, drawAt)
	if err != nil || prize.Source != reserve || prize.Amount != lotteryReserveCap || prize.Cycle != 1 {
		t.Fatalf("planned prize: %+v %v", prize, err)
	}
	if _, err := ledger.PlanLotteryPrize(ctx, uuid.New(), winner, drawAt); err == nil {
		t.Fatal("two prize transfers were planned for the same cycle")
	}
	// The draw has been recorded. New contributions fill the next pot even
	// when the preceding prize is still awaiting its first broadcast.
	newCredit := creditLotteryTestReward(t, ctx, ledger, 15, 500_000_000)
	if newCredit.ReserveSompi != "50000000" || newCredit.BurnSompi != "0" {
		t.Fatalf("new cycle must start filling its reserve after the draw: %+v", newCredit)
	}
	state, err = ledger.LotteryReserveStatus(ctx)
	if err != nil || state.Cycle != 2 || state.LastDrawAt == nil || !state.LastDrawAt.Equal(drawAt) ||
		state.Funded != 0 || state.Allocated != 50_000_000 {
		t.Fatalf("expected the new unfunded reserve while the prize is pending: %+v %v", state, err)
	}
	_, prizeNode, prizeTx := stageLotteryForTest(t, ctx, ledger, prize, reserveKey, "ef")
	brokenCtx, breakDatabaseWrite := context.WithCancel(ctx)
	defer breakDatabaseWrite()
	prizeNode.onSubmit = breakDatabaseWrite
	if _, err := ledger.SendLotteryTransfer(brokenCtx, prizeID, prizeNode); !errors.Is(err, context.Canceled) {
		t.Fatalf("prize submission should survive the failing DB acknowledgement: %v", err)
	}
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_lottery_cycles ADD CONSTRAINT test_reject_settlement CHECK (settled_at IS NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.SendLotteryTransfer(ctx, prizeID, prizeNode); err == nil {
		t.Fatal("expected a failure while settling the draw")
	}
	if ready, err := ledger.LotteryTransferStatus(ctx, prizeID); err != nil || ready.Status != "ready" {
		t.Fatalf("failed settlement did not roll back prize confirmation: %+v %v", ready, err)
	}
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_lottery_cycles DROP CONSTRAINT test_reject_settlement`); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		workers.Go(func() {
			if result, err := ledger.SendLotteryTransfer(ctx, prizeID, prizeNode); err != nil || result.Status != "confirmed" {
				t.Errorf("prize recovery: %+v %v", result, err)
			}
		})
	}
	workers.Wait()
	if len(prizeNode.submissions) != 1 || !proto.Equal(prizeNode.submissions[0], prizeTx) {
		t.Fatalf("expected a single prize payment: %d calls", len(prizeNode.submissions))
	}
	var openCycle int64
	if err := ledger.db.QueryRow(ctx, `SELECT cycle FROM pmn_lottery_cycles WHERE ledger = $1 AND draw_at IS NULL`,
		ledger.namespace).Scan(&openCycle); err != nil || openCycle != 2 {
		t.Fatalf("expected exactly one new cycle: %d %v", openCycle, err)
	}
	if returned, err := ledger.PlanLotteryPrize(ctx, prizeID, winner, drawAt); err != nil || returned.Status != "confirmed" || returned.Cycle != 1 {
		t.Fatalf("expected previous prize on an identical retry: %+v %v", returned, err)
	}
	if _, err := ledger.PlanLotteryPrize(ctx, uuid.New(), winner, drawAt); err == nil {
		t.Fatal("the old draw released another jackpot")
	}
	oldCredit, err := ledger.CreditConfirmedMiningReward(ctx, ConfirmedReward{
		BlockHash: [32]byte{14}, TxID: [32]byte{14, 1}, Window: big.NewInt(1), Amount: 500_000_000,
	})
	if err != nil || oldCredit.Credited || oldCredit.ReserveSompi != "0" || oldCredit.BurnSompi != "50000000" {
		t.Fatalf("replaying an old reward must preserve its burn allocation after rollover: %+v %v", oldCredit, err)
	}
	oldBurnID := uuid.New()
	oldBurn, err := ledger.PlanLotteryBurn(ctx, oldBurnID, 0)
	if err != nil || oldBurn.Amount != 50_000_000 {
		t.Fatalf("the previous cycle's pending burn disappeared or swept the new reserve: %+v %v", oldBurn, err)
	}
	_, oldBurnNode, _ := stageLotteryForTest(t, ctx, ledger, oldBurn, poolKey, "ec")
	for _, state := range []string{"submitted", "confirmed"} {
		if result, err := ledger.SendLotteryTransfer(ctx, oldBurnID, oldBurnNode); err != nil || result.Status != state {
			t.Fatalf("burn from previous cycle: %+v %v", result, err)
		}
	}
	// Fill the next reserve. Reusing the previous draw time with a new UUID
	// must still fail even though another full jackpot is available.
	creditLotteryTestReward(t, ctx, ledger, 16, (lotteryReserveCap-50_000_000)*10)
	fund2ID := uuid.New()
	fund2, err := ledger.PlanLotteryTransfer(ctx, fund2ID, reserve, 0)
	if err != nil || fund2.Amount != lotteryReserveCap {
		t.Fatalf("second reserve funding: %+v %v", fund2, err)
	}
	_, fund2Node, _ := stageLotteryForTest(t, ctx, ledger, fund2, poolKey, "dc")
	for _, state := range []string{"submitted", "confirmed"} {
		if result, err := ledger.SendLotteryTransfer(ctx, fund2ID, fund2Node); err != nil || result.Status != state {
			t.Fatalf("second reserve confirmation: %+v %v", result, err)
		}
	}
	if _, err := ledger.PlanLotteryPrize(ctx, uuid.New(), winner, drawAt); err == nil {
		t.Fatal("replaying an old draw time with a fresh UUID opened a second prize")
	}
}
