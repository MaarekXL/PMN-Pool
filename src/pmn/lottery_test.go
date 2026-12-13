package pmn

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kaspanet/go-secp256k1"
	"github.com/kaspanet/kaspad/domain/consensus/model/externalapi"
	"github.com/kaspanet/kaspad/domain/consensus/utils/consensushashing"
	"github.com/kaspanet/kaspad/domain/consensus/utils/utxo"
	"github.com/kaspanet/kaspad/util/bech32"
	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
	"google.golang.org/protobuf/proto"
)

func lotteryWalletFixture(t *testing.T, number byte) (string, []byte) {
	t.Helper()
	secret := make([]byte, 32)
	secret[len(secret)-1] = number
	key, err := secp256k1.DeserializeSchnorrPrivateKeyFromSlice(secret)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.SchnorrPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	serialized, err := public.Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return bech32.Encode("keryxtest", serialized[:], 0), secret
}

func lotteryFixture(t *testing.T) (LotteryTransfer, []LotteryInput, []byte) {
	t.Helper()
	pool, secret := lotteryWalletFixture(t, 1)
	reserve, _ := lotteryWalletFixture(t, 2)
	plan := LotteryTransfer{Network: "testnet", Pool: pool, Destination: reserve, Amount: 250_000_000, Status: "planned"}
	return plan, []LotteryInput{{TxID: strings.Repeat("12", 32), Index: 3, Amount: 500_000_000}}, secret
}

func TestLotterySignedTransactionValidatesAmountsAndScripts(t *testing.T) {
	plan, inputs, secret := lotteryFixture(t)
	signed, err := SignLotteryTransfer(plan, inputs, secret)
	if err != nil {
		t.Fatal(err)
	}
	tx := signed.Transaction
	if len(tx.Outputs) != 2 || tx.Outputs[0].Amount != plan.Amount || tx.Outputs[1].Amount != 220_000_000 || tx.Mass != 6545 {
		t.Fatalf("unexpected mining contribution, pool change or storage mass: %v", tx)
	}
	for name, modify := range map[string]func(*keryxwire.RpcTransaction){
		"wrong amount": func(tx *keryxwire.RpcTransaction) { tx.Outputs[0].Amount++ },
		"wrong wallet": func(tx *keryxwire.RpcTransaction) { tx.Outputs[0].ScriptPublicKey = tx.Outputs[1].ScriptPublicKey },
		"wrong fee":    func(tx *keryxwire.RpcTransaction) { tx.Outputs[1].Amount-- },
		"wrong mass":   func(tx *keryxwire.RpcTransaction) { tx.Mass++ },
		"bad signature": func(tx *keryxwire.RpcTransaction) {
			tx.Inputs[0].SignatureScript = "41" + strings.Repeat("00", 64) + "01"
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := LotterySignedTransfer{Inputs: inputs, Transaction: proto.CloneOf(tx)}
			modify(changed.Transaction)
			if _, err := validateLotteryTransaction(plan, changed); err == nil {
				t.Fatal("accepted modified signed transaction")
			}
		})
	}
	secret[len(secret)-1] = 2
	if _, err := SignLotteryTransfer(plan, inputs, secret); err == nil {
		t.Fatal("signed with a key that does not own the pool address")
	}
	if _, err := SignLotteryTransfer(plan, append(inputs, inputs[0]), secret); err == nil {
		t.Fatal("signed a duplicate input")
	}
}

// Native transaction ID and Schnorr preimage vectors from the pinned Keryx
// v1.6.9-PoM consensus hashing tests.
func TestLotteryKeryxConsensusHashVectors(t *testing.T) {
	tx := &externalapi.DomainTransaction{
		Version: 1,
		Inputs: []*externalapi.DomainTransactionInput{
			{PreviousOutpoint: externalapi.DomainOutpoint{Index: 2}, SignatureScript: []byte{1, 2}, Sequence: 7, SigOpCount: 5},
		},
		Outputs: []*externalapi.DomainTransactionOutput{
			{Value: 1564, ScriptPublicKey: &externalapi.ScriptPublicKey{Version: 7, Script: []byte{1, 2, 3, 4, 5}}},
		},
	}
	if got := consensushashing.TransactionID(tx).String(); got != "d1cd9dc1f26955832ccd12c27afaef4b71443aa7e7487804baf340952ca927e5" {
		t.Fatalf("native transaction ID differs from Keryx: %s", got)
	}
	prev, err := externalapi.NewDomainTransactionIDFromString("880eb9819a31821d9d2399e2f35e2433b72637e393d71ecc9b8d0250f49153c3")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := hex.DecodeString("208325613d2eeaf7176ac6c670b13c0043156c427438ed72d74b7800862ad884e8ac")
	second, _ := hex.DecodeString("20fcef4c106cf11135bbd70f02a726a92162d2fb8b22f0469126f800862ad884e8ac")
	script1 := &externalapi.ScriptPublicKey{Script: first}
	script2 := &externalapi.ScriptPublicKey{Script: second}
	native := &externalapi.DomainTransaction{
		LockTime: 1615462089000,
		Outputs: []*externalapi.DomainTransactionOutput{
			{Value: 300, ScriptPublicKey: script2}, {Value: 300, ScriptPublicKey: script1},
		},
	}
	for i, script := range []*externalapi.ScriptPublicKey{script1, script2, script2} {
		native.Inputs = append(native.Inputs, &externalapi.DomainTransactionInput{
			PreviousOutpoint: externalapi.DomainOutpoint{TransactionID: *prev, Index: uint32(i)}, Sequence: uint64(i),
			UTXOEntry: utxo.NewUTXOEntry(uint64(i+1)*100, script, false, 0),
		})
	}
	digest, err := consensushashing.CalculateSignatureHashSchnorr(native, 0, consensushashing.SigHashAll, &consensushashing.SighashReusedValues{})
	if err != nil || digest.String() != "03b7ac6927b2b67100734c3cc313ff8c2e8b3ce3e746d46dd660b706a916b1f5" {
		t.Fatalf("native signature hash differs from Keryx: %v %v", digest, err)
	}
}

func creditLotteryTestReward(t *testing.T, ctx context.Context, ledger *Ledger, index byte, gross uint64) MiningRewardCredit {
	t.Helper()
	block := [32]byte{index}
	_, err := ledger.Record(ctx, Share{ProofID: block, Wallet: "miner", WeightedWork: big.NewInt(1), CandidateHash: block[:], CandidateData: []byte{1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.db.Exec(ctx, `UPDATE pmn_block_candidates SET status = 'accepted' WHERE ledger = $1 AND hash = $2`, ledger.namespace, block[:]); err != nil {
		t.Fatal(err)
	}
	credited, err := ledger.CreditConfirmedMiningReward(ctx, ConfirmedReward{
		BlockHash: block, TxID: [32]byte{index, 1}, Window: big.NewInt(1), Amount: gross,
	})
	if err != nil {
		t.Fatal(err)
	}
	return credited
}

func TestLotteryTransferRestartAndLostNodeReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture, inputs, secret := lotteryFixture(t)
	dsn := retentionTestDSN(t, ctx)
	ledger, err := Open(ctx, dsn, fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	live := ledger
	defer func() { live.Close() }()
	first, second := uuid.New(), uuid.New()
	creditLotteryTestReward(t, ctx, ledger, 1, 2_500_000_000)
	plan, err := ledger.PlanLotteryTransfer(ctx, first, fixture.Destination, 0)
	if err != nil || plan.Amount != 250_000_000 || plan.Status != "planned" {
		t.Fatalf("expected a plan for the 10%% share: %+v %v", plan, err)
	}
	creditLotteryTestReward(t, ctx, ledger, 2, 8_000_000_000)
	if _, err := ledger.PlanLotteryTransfer(ctx, second, fixture.Destination, 0); err == nil {
		t.Fatal("reserved another transfer while the first is pending")
	}
	if replay, err := ledger.PlanLotteryTransfer(ctx, first, fixture.Destination, 0); err != nil || replay != plan {
		t.Fatalf("plan retry changed the committed amount: %+v %v", replay, err)
	}
	signed, err := SignLotteryTransfer(plan, inputs, secret)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := ledger.StageLotteryTransfer(ctx, first, signed)
	if err != nil || ready.Status != "ready" || ready.TxID == "" {
		t.Fatalf("expected a durable signed transfer: %+v %v", ready, err)
	}
	alternate := append([]LotteryInput(nil), inputs...)
	alternate[0].Index++
	replacement, err := SignLotteryTransfer(plan, alternate, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.StageLotteryTransfer(ctx, first, replacement); err == nil {
		t.Fatal("replaced a durable signed transaction")
	}
	poolScript, _ := lotteryAddressScript(plan.Network, plan.Pool, true)
	node := &lotteryTestNode{
		txid: ready.TxID, output: signed.Transaction.Outputs[0], dropReply: true, accept: true, score: 100,
		funding: &keryxwire.RpcUtxosByAddressesEntry{Outpoint: signed.Transaction.Inputs[0].PreviousOutpoint,
			UtxoEntry: &keryxwire.RpcUtxoEntry{Amount: inputs[0].Amount, ScriptPublicKey: poolScript}},
	}
	if _, err := ledger.SendLotteryTransfer(ctx, first, node); err == nil {
		t.Fatal("expected failure after the node accepted the transaction")
	}
	reopened, err := OpenExisting(ctx, dsn, fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	live = reopened
	ledger.Close()
	if state, err := reopened.LotteryTransferStatus(ctx, first); err != nil || state.Status != "ready" {
		t.Fatalf("the lost RPC reply must leave a durable ready transfer: %+v %v", state, err)
	}
	if state, err := reopened.SendLotteryTransfer(ctx, first, node); err != nil || state.Status != "submitted" {
		t.Fatalf("expected to recover the existing on-chain output: %+v %v", state, err)
	}
	if _, err := reopened.PlanLotteryTransfer(ctx, second, fixture.Destination, 0); err == nil {
		t.Fatal("opened a new transfer before confirmation")
	}
	node.score += 6_000
	if state, err := reopened.SendLotteryTransfer(ctx, first, node); err != nil || state.Status != "confirmed" {
		t.Fatalf("expected confirmation at depth: %+v %v", state, err)
	}
	if state, err := reopened.SendLotteryTransfer(ctx, first, node); err != nil || state.Status != "confirmed" {
		t.Fatalf("confirmed retry: %+v %v", state, err)
	}
	next, err := reopened.PlanLotteryTransfer(ctx, second, fixture.Destination, 0)
	if err != nil || next.Amount != 800_000_000 || len(node.submissions) != 1 || !proto.Equal(node.submissions[0], signed.Transaction) {
		t.Fatalf("new rewards repeated a confirmed payment: next=%+v submissions=%d error=%v", next, len(node.submissions), err)
	}
}

func TestLotteryTransferReconcilesAfterDatabaseWriteFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture, inputs, secret := lotteryFixture(t)
	ledger, err := Open(ctx, retentionTestDSN(t, ctx), fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	id := uuid.New()
	creditLotteryTestReward(t, ctx, ledger, 1, 500_000_000)
	plan, err := ledger.PlanLotteryTransfer(ctx, id, fixture.Destination, 0)
	if err != nil || plan.Amount != 50_000_000 {
		t.Fatalf("one 5 KRX output funds exactly 0.50 KRX: %+v %v", plan, err)
	}
	signed, err := SignLotteryTransfer(plan, inputs, secret)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := ledger.StageLotteryTransfer(ctx, id, signed)
	if err != nil {
		t.Fatal(err)
	}
	poolScript, _ := lotteryAddressScript(plan.Network, plan.Pool, true)
	attemptCtx, failCommit := context.WithCancel(ctx)
	defer failCommit()
	node := &lotteryTestNode{
		txid: ready.TxID, output: signed.Transaction.Outputs[0], accept: true, score: 6100,
		onSubmit: failCommit,
		funding: &keryxwire.RpcUtxosByAddressesEntry{Outpoint: signed.Transaction.Inputs[0].PreviousOutpoint,
			UtxoEntry: &keryxwire.RpcUtxoEntry{Amount: inputs[0].Amount, ScriptPublicKey: poolScript}},
	}
	if _, err := ledger.SendLotteryTransfer(attemptCtx, id, node); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected PostgreSQL write to fail after the node acknowledged: %v", err)
	}
	if state, err := ledger.LotteryTransferStatus(ctx, id); err != nil || state.Status != "ready" {
		t.Fatalf("signed transaction must survive failed acknowledgment write: %+v %v", state, err)
	}
	if state, err := ledger.SendLotteryTransfer(ctx, id, node); err != nil || state.Status != "confirmed" || len(node.submissions) != 1 {
		t.Fatalf("expected to reconcile without broadcasting again: %+v %v", state, err)
	}
}

func TestLotterySenderConcurrentRetriesKeepIdenticalPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture, inputs, secret := lotteryFixture(t)
	ledger, err := Open(ctx, retentionTestDSN(t, ctx), fixture.Network, fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	id := uuid.New()
	creditLotteryTestReward(t, ctx, ledger, 1, 2_500_000_000)
	plan, err := ledger.PlanLotteryTransfer(ctx, id, fixture.Destination, 0)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := SignLotteryTransfer(plan, inputs, secret)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := ledger.StageLotteryTransfer(ctx, id, signed)
	if err != nil {
		t.Fatal(err)
	}
	poolScript, _ := lotteryAddressScript(plan.Network, plan.Pool, true)
	node := &lotteryTestNode{
		txid: ready.TxID, output: signed.Transaction.Outputs[0], dropReply: true,
		funding: &keryxwire.RpcUtxosByAddressesEntry{Outpoint: signed.Transaction.Inputs[0].PreviousOutpoint,
			UtxoEntry: &keryxwire.RpcUtxoEntry{Amount: inputs[0].Amount, ScriptPublicKey: poolScript}},
	}
	if _, err := ledger.SendLotteryTransfer(ctx, id, node); err == nil {
		t.Fatal("expected outage on the first attempt")
	}
	node.dropReply = false
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			if result, err := ledger.SendLotteryTransfer(ctx, id, node); err != nil || result.Status != "submitted" {
				t.Errorf("concurrent retry failed: %+v %v", result, err)
			}
		})
	}
	workers.Wait()
	if len(node.submissions) != 5 {
		t.Fatalf("unexpected send attempt count: %d", len(node.submissions))
	}
	for _, attempt := range node.submissions {
		if !proto.Equal(attempt, signed.Transaction) {
			t.Fatal("an attempt changed signed bytes or funding inputs")
		}
	}
	node.funding = nil
	if _, err := ledger.SendLotteryTransfer(ctx, id, node); err == nil || len(node.submissions) != 5 {
		t.Fatalf("sent a replacement despite ambiguous missing funds: %v", err)
	}
	if _, err := ledger.PlanLotteryTransfer(ctx, uuid.New(), fixture.Destination, 0); err == nil {
		t.Fatal("released unresolved funds to a new transaction")
	}
}

type lotteryTestNode struct {
	mu          sync.Mutex
	txid        string
	output      *keryxwire.RpcTransactionOutput
	funding     *keryxwire.RpcUtxosByAddressesEntry
	submissions []*keryxwire.RpcTransaction
	accept      bool
	accepted    bool
	dropReply   bool
	onSubmit    func()
	score       uint64
}

func (n *lotteryTestNode) GetInfo() (*keryxwire.GetInfoResponseMessage, error) {
	return &keryxwire.GetInfoResponseMessage{IsSynced: true}, nil
}

func (n *lotteryTestNode) GetBlockDAGInfo() (*keryxwire.GetBlockDagInfoResponseMessage, error) {
	return &keryxwire.GetBlockDagInfoResponseMessage{NetworkName: "keryx-testnet-10", VirtualDaaScore: n.score}, nil
}

func (n *lotteryTestNode) GetUTXOEntriesByOutpoints(outpoints []*keryxwire.RpcOutpoint) ([]*keryxwire.RpcUtxosByAddressesEntry, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.accepted {
		return []*keryxwire.RpcUtxosByAddressesEntry{
			{Outpoint: outpoints[0], UtxoEntry: &keryxwire.RpcUtxoEntry{
				Amount: n.output.Amount, ScriptPublicKey: n.output.ScriptPublicKey, BlockDaaScore: 100,
			}},
		}, nil
	}
	if n.funding == nil {
		return nil, nil
	}
	return []*keryxwire.RpcUtxosByAddressesEntry{n.funding}, nil
}

func (n *lotteryTestNode) SubmitTransaction(tx *keryxwire.RpcTransaction) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.submissions = append(n.submissions, proto.CloneOf(tx))
	n.accepted = n.accept
	if n.onSubmit != nil {
		n.onSubmit()
	}
	if n.dropReply {
		return "", errors.New("simulated connection loss")
	}
	return n.txid, nil
}
