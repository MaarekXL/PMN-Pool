package keryxstratum

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kaspanet/kaspad/app/appmessage"
	"github.com/keryx-labs/keryx-stratum-bridge/src/gostratum"
	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
	"github.com/keryx-labs/keryx-stratum-bridge/src/pmn"
	"go.uber.org/zap"
)

func TestPMNSubmitPersistsVerifiedSharesAndQueuesCandidates(t *testing.T) {
	dsn := os.Getenv("PMN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PMN_TEST_DATABASE_URL to use a PostgreSQL test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	poolAddress := "submit-test-" + uuid.NewString()
	ledger, err := pmn.Open(ctx, dsn, "testnet", poolAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	check, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close(ctx)
	defer check.Exec(ctx, `DELETE FROM pmn_shares WHERE ledger = $1`, "testnet/"+poolAddress)
	defer check.Exec(ctx, `DELETE FROM pmn_block_candidates WHERE ledger = $1`, "testnet/"+poolAddress)

	// Stub only the consensus helper; exercise the real submission path and ledger.
	toHelper, fromBridge := net.Pipe()
	defer toHelper.Close()
	defer fromBridge.Close()
	pow := DiffToTarget(1).FillBytes(make([]byte, 32))
	for i := 0; i < len(pow)/2; i++ {
		pow[i], pow[len(pow)-1-i] = pow[len(pow)-1-i], pow[i]
	}
	go func() {
		scan := bufio.NewScanner(fromBridge)
		if scan.Scan() {
			fmt.Fprintln(fromBridge, `{"ok":false,"error":"invalid proof"}`)
		}
		if scan.Scan() {
			fmt.Fprintf(fromBridge, "{\"ok\":true,\"model\":\"model\",\"tier\":0,\"pow_le\":%q}\n", hex.EncodeToString(pow))
		}
		if scan.Scan() {
			fmt.Fprintf(fromBridge, "{\"ok\":true,\"model\":\"model\",\"tier\":0,\"pow_le\":%q}\n", strings.Repeat("00", 32))
		}
	}()

	now := time.Now()
	handler := newShareHandler(nil, nil, "", nil)
	handler.ledger, handler.network = ledger, "testnet"
	handler.verifier = &protocolVerifier{in: toHelper, out: bufio.NewReader(toHelper), slots: make(chan struct{}, 1)}
	handler.service = &serviceRelay{lastGood: now}
	handler.strikes = &strikeMonitor{value: escrowStanding{Available: true, ObservedUTC: now, VirtualDAA: 3100}}

	client, conn := gostratum.NewMockContext(ctx, zap.NewNop(), MiningStateGenerator())
	defer conn.Close()
	client.PublicPool, client.StratumV3 = true, true
	client.WalletAddr, client.WorkerName = "test-wallet", "rig01"
	client.MarkAuthorized()
	state := GetMiningState(client)
	state.capabilitiesReady, state.initialized = true, true
	state.declaredModels = []string{"model"}
	state.stratumDiff = newKeryxDiff()
	state.stratumDiff.setDiffValue(1)
	const bits = 0x1b01ffff
	job := state.AddJob(&BlockJob{
		App:  &appmessage.RPCBlock{Header: &appmessage.RPCBlockHeader{Bits: bits, DAAScore: 3100}},
		Wire: &keryxwire.RpcBlock{Header: &keryxwire.RpcBlockHeader{Bits: bits, DaaScore: 3100, Timestamp: 3000}},
	})

	for i, nonce := range []uint64{1, 1, 2} {
		responses := make(chan []byte, 1)
		conn.AsyncReadTestDataFromBuffer(func(data []byte) { responses <- data })
		event := gostratum.NewEvent("3", "mining.submit", []any{
			workerLogin(client), fmt.Sprint(job), fmt.Sprintf("%x", nonce), tagFixed(nonce), "", strings.Repeat("00", pomProofMinLen),
		})
		if err := handler.HandleSubmit(client, event); err != nil {
			t.Fatal(err)
		}
		var reply gostratum.JsonRpcResponse
		if err := json.Unmarshal(<-responses, &reply); err != nil || (reply.Result == true) != (i > 0) {
			t.Fatalf("reply=%+v err=%v", reply, err)
		}
		var count int
		if err := check.QueryRow(ctx, `SELECT count(*) FROM pmn_shares WHERE ledger = $1 AND wallet = $2`,
			"testnet/"+poolAddress, client.WalletAddr).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != i {
			t.Fatalf("submissions with %d verified shares produced %d rows", i, count)
		}
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	delivered := make(chan uint64, 1)
	go func() {
		defer close(workerDone)
		handler.processCandidates(workerCtx, func(block *keryxwire.RpcBlock) (*keryxwire.SubmitBlockResponseMessage, error) {
			delivered <- block.Header.Nonce
			return &keryxwire.SubmitBlockResponseMessage{}, nil
		}, zap.NewNop().Sugar())
	}()
	defer func() { stopWorker(); <-workerDone }()
	select {
	case nonce := <-delivered:
		if nonce != 2 {
			t.Fatalf("queued candidate nonce=%d", nonce)
		}
	case <-ctx.Done():
		t.Fatal("the queued candidate did not reach the simulated node")
	}
	for ctx.Err() == nil {
		var status string
		if err := check.QueryRow(ctx, `SELECT status FROM pmn_block_candidates WHERE ledger = $1`,
			"testnet/"+poolAddress).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "accepted" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the simulated node response was not persisted")
}
