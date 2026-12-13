package keryxstratum

import (
	"testing"

	w "github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
)

func escrowTestRelay() *serviceRelay {
	v := &protocolVerifier{}
	v.identity.EscrowScript = "03c0150cb120aa"
	v.identity.EscrowCsv = 100
	return &serviceRelay{verifier: v, state: relayState{Tasks: map[string]*relayTask{}, Pending: map[string]*relayTX{}}}
}

func coinbaseBlock(hash string, daa uint64, scripts ...string) *w.RpcBlock {
	tx := &w.RpcTransaction{SubnetworkId: coinbaseSubnetwork}
	for _, s := range scripts {
		tx.Outputs = append(tx.Outputs, &w.RpcTransactionOutput{Amount: 100_000_000, ScriptPublicKey: &w.RpcScriptPublicKey{ScriptPublicKey: s}})
	}
	return &w.RpcBlock{Header: &w.RpcBlockHeader{DaaScore: daa}, Transactions: []*w.RpcTransaction{tx},
		VerboseData: &w.RpcBlockVerboseData{Hash: hash, TransactionIds: []string{hash + "cb"}}}
}

func TestEscrowOutputsAreTrackedFromCoinbases(t *testing.T) {
	s := escrowTestRelay()
	s.recordEscrowLocked(coinbaseBlock("b1", 10, "2001ac", "03c0150cb120aa", "03c0150cb120aa"))
	s.recordEscrowLocked(coinbaseBlock("b1", 10, "2001ac", "03c0150cb120aa", "03c0150cb120aa"))
	s.recordEscrowLocked(coinbaseBlock("b2", 50, "2002ac"))
	if len(s.state.Escrows) != 2 {
		t.Fatalf("tracked %d escrow outputs, want 2", len(s.state.Escrows))
	}
	if e := s.state.Escrows["b1cb:1"]; e == nil || e.Amount != 100_000_000 || e.DAA != 10 || e.Block != "b1" {
		t.Fatalf("unexpected escrow entry %+v", e)
	}
}

func TestEscrowViewCountsMatureOutputs(t *testing.T) {
	s := escrowTestRelay()
	s.recordEscrowLocked(coinbaseBlock("b1", 10, "03c0150cb120aa"))
	s.recordEscrowLocked(coinbaseBlock("b2", 500, "03c0150cb120aa"))
	s.daa = 10 + 100 + claimMaturityMargin
	v := s.escrowViewLocked()
	if v.tracked != 2 || v.mature != 1 || v.lockedSompi != 200_000_000 {
		t.Fatalf("unexpected escrow view %+v", v)
	}
	s.state.Escrows["b1cb:0"].Done = true
	if v = s.escrowViewLocked(); v.tracked != 1 || v.claimedSompi != 100_000_000 {
		t.Fatalf("unexpected escrow view after claim %+v", v)
	}
}

func TestNonCoinbaseTransactionsAreIgnored(t *testing.T) {
	s := escrowTestRelay()
	b := coinbaseBlock("b1", 10, "03c0150cb120aa")
	b.Transactions[0].SubnetworkId = "0000000000000000000000000000000000000000"
	s.recordEscrowLocked(b)
	if len(s.state.Escrows) != 0 {
		t.Fatal("a non-coinbase transaction was tracked as escrow")
	}
}
