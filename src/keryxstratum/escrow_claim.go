package keryxstratum

import (
	"fmt"
	"sort"
	"strings"
	"time"

	w "github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
)

const coinbaseSubnetwork = "0100000000000000000000000000000000000000"

const (
	// maxClaimInputs mirrors the verifier's batch bound.
	maxClaimInputs = 87
	// claimMaturityMargin is added to the CSV window before an output is spent.
	claimMaturityMargin = 10
	// claimPartialAfterDAA releases a partial batch once its oldest output has been mature this long.
	claimPartialAfterDAA = 864_000
	// claimResubmitDAA is how long a submitted claim waits before it is rebuilt and resent.
	claimResubmitDAA = 3_000
	// claimRetryDelay spaces claim attempts after a refusal.
	claimRetryDelay = time.Minute
	// claimFeeSompi mirrors the verifier's flat claim fee.
	claimFeeSompi = 30_000_000
)

// escrowOutput is a coinbase output locked to the bridge's escrow key.
type escrowOutput struct {
	Txid     string `json:"txid"`
	Index    uint32 `json:"index"`
	Amount   uint64 `json:"amount"`
	DAA      uint64 `json:"daa"`
	Block    string `json:"block"`
	Claim    string `json:"claim,omitempty"`
	ClaimDAA uint64 `json:"claim_daa,omitempty"`
	Done     bool   `json:"done,omitempty"`
	Dead     string `json:"dead,omitempty"`
}

func (e *escrowOutput) key() string { return fmt.Sprintf("%s:%d", e.Txid, e.Index) }

// escrowView summarises the escrow outputs for the dashboard.
type escrowView struct {
	tracked, mature, inFlight int
	lockedSompi, claimedSompi uint64
}

// recordEscrowLocked tracks the outputs of a selected-chain block's coinbase that pay the
// bridge's escrow script.
func (s *serviceRelay) recordEscrowLocked(block *w.RpcBlock) {
	if s.verifier == nil {
		return
	}
	script := s.verifier.identity.EscrowScript
	if script == "" || block == nil || block.Header == nil || block.VerboseData == nil ||
		len(block.Transactions) == 0 || len(block.VerboseData.TransactionIds) == 0 {
		return
	}
	coinbase := block.Transactions[0]
	if coinbase.SubnetworkId != coinbaseSubnetwork {
		return
	}
	txid := block.VerboseData.TransactionIds[0]
	if s.state.Escrows == nil {
		s.state.Escrows = make(map[string]*escrowOutput)
	}
	for i, out := range coinbase.Outputs {
		if out.ScriptPublicKey == nil || out.ScriptPublicKey.Version != 0 || out.ScriptPublicKey.ScriptPublicKey != script {
			continue
		}
		e := &escrowOutput{Txid: txid, Index: uint32(i), Amount: out.Amount, DAA: block.Header.DaaScore, Block: block.VerboseData.Hash}
		if _, known := s.state.Escrows[e.key()]; !known {
			s.state.Escrows[e.key()] = e
		}
	}
}

func (s *serviceRelay) escrowViewLocked() escrowView {
	var v escrowView
	if s.verifier == nil {
		return v
	}
	csv := s.verifier.identity.EscrowCsv
	for _, e := range s.state.Escrows {
		switch {
		case e.Done:
			v.claimedSompi += e.Amount
		case e.Dead != "":
		case e.Claim != "":
			v.inFlight++
		default:
			v.tracked++
			v.lockedSompi += e.Amount
			if e.DAA+csv+claimMaturityMargin <= s.daa {
				v.mature++
			}
		}
	}
	return v
}

// claimLocked resends unconfirmed claims and spends mature escrow outputs to the payout address.
func (s *serviceRelay) claimLocked() {
	if s.verifier == nil || s.verifier.identity.EscrowScript == "" || len(s.state.Escrows) == 0 || time.Since(s.lastClaim) < claimRetryDelay {
		return
	}
	s.lastClaim = time.Now()
	s.resendClaimsLocked()
	csv := s.verifier.identity.EscrowCsv
	var mature []*escrowOutput
	for _, e := range s.state.Escrows {
		if !e.Done && e.Dead == "" && e.Claim == "" && e.DAA+csv+claimMaturityMargin <= s.daa {
			mature = append(mature, e)
		}
	}
	if len(mature) == 0 {
		return
	}
	sort.Slice(mature, func(i, j int) bool { return mature[i].DAA < mature[j].DAA })
	if len(mature) < maxClaimInputs && s.daa < mature[0].DAA+csv+claimPartialAfterDAA {
		return
	}
	batch := mature[:min(len(mature), s.claimBatchLimit())]
	live := batch[:0]
	for _, e := range batch {
		block, err := s.rpc.GetBlock(e.Block, false)
		if err != nil {
			return
		}
		if block.VerboseData == nil || !block.VerboseData.IsChainBlock {
			e.Dead = "source block left the selected chain"
			continue
		}
		live = append(live, e)
	}
	if len(live) == 0 {
		s.saveLocked() //nolint:errcheck
		return
	}
	s.submitClaimLocked(live, false)
}

// claimBatchLimit shrinks after a refused batch so a single bad output is isolated.
func (s *serviceRelay) claimBatchLimit() int {
	if s.claimLimit <= 0 || s.claimLimit > maxClaimInputs {
		return maxClaimInputs
	}
	return s.claimLimit
}

// submitClaimLocked builds, signs and submits one claim; `resend` marks a rebuilt in-flight claim.
func (s *serviceRelay) submitClaimLocked(batch []*escrowOutput, resend bool) {
	var total uint64
	inputs := make([]map[string]any, 0, len(batch))
	for _, e := range batch {
		total += e.Amount
		inputs = append(inputs, map[string]any{"txid": e.Txid, "index": e.Index, "amount": e.Amount, "daa": e.DAA})
	}
	if total <= claimFeeSompi {
		return
	}
	v, err := s.verifier.call(map[string]any{"op": "claim", "inputs": inputs, "csv": s.verifier.identity.EscrowCsv})
	if err != nil {
		s.warnOnce("claim-build", "escrow claim could not be built", "error", err)
		return
	}
	tx := &w.RpcTransaction{Version: 0, SubnetworkId: "0000000000000000000000000000000000000000"}
	for _, in := range v.ClaimInputs {
		tx.Inputs = append(tx.Inputs, &w.RpcTransactionInput{PreviousOutpoint: &w.RpcOutpoint{TransactionId: in.Txid, Index: in.Index},
			SignatureScript: in.SignatureScript, Sequence: in.Sequence, SigOpCount: in.SigOpCount})
	}
	for _, out := range v.ClaimOutputs {
		tx.Outputs = append(tx.Outputs, &w.RpcTransactionOutput{Amount: out.Amount, ScriptPublicKey: &w.RpcScriptPublicKey{Version: out.Version, ScriptPublicKey: out.Script}})
	}
	_, err = s.rpc.SubmitTransaction(tx)
	switch {
	case err == nil:
		for _, e := range batch {
			e.Claim, e.ClaimDAA = v.Txid, s.daa
		}
		s.claimLimit = 0
		s.info("escrow claim submitted", "txid", v.Txid, "outputs", len(batch), "amount_krx", float64(total-claimFeeSompi)/1e8, "resend", resend)
	case strings.Contains(err.Error(), "already accepted"):
		for _, e := range batch {
			e.Done = true
		}
		s.info("escrow claim confirmed", "txid", v.Txid, "outputs", len(batch))
	case resend:
		// The rebuilt claim no longer spends unspent outputs: it was mined, or the outputs were burned.
		for _, e := range batch {
			e.Done = true
		}
		s.warnOnce("claim-closed:"+v.Txid, "escrow claim closed without confirmation", "txid", v.Txid, "error", err)
	case len(batch) == 1:
		batch[0].Dead = err.Error()
		s.api.logger.Warnw("escrow output cannot be claimed", "outpoint", batch[0].key(), "error", err)
	default:
		s.claimLimit = max(1, len(batch)/2)
		s.warnOnce("claim-split", "escrow claim refused, retrying with smaller batches", "error", err)
	}
	s.saveLocked() //nolint:errcheck
}

// resendClaimsLocked rebuilds the claims still unconfirmed after claimResubmitDAA; a claim is
// deterministic, so the node either reports it already accepted or takes it again.
func (s *serviceRelay) resendClaimsLocked() {
	groups := make(map[string][]*escrowOutput)
	for _, e := range s.state.Escrows {
		if e.Claim != "" && !e.Done && e.ClaimDAA+claimResubmitDAA <= s.daa {
			groups[e.Claim] = append(groups[e.Claim], e)
		}
	}
	for _, batch := range groups {
		sort.Slice(batch, func(i, j int) bool { return batch[i].DAA < batch[j].DAA })
		s.submitClaimLocked(batch, true)
	}
}

// pruneEscrowsLocked forgets settled outputs once they are well past their CSV window.
func (s *serviceRelay) pruneEscrowsLocked() {
	if s.verifier == nil {
		return
	}
	csv := s.verifier.identity.EscrowCsv
	for k, e := range s.state.Escrows {
		if (e.Done || e.Dead != "") && e.DAA+2*csv+claimPartialAfterDAA < s.daa {
			delete(s.state.Escrows, k)
		}
	}
}

// escrowBackfill walks the selected chain backwards to find escrow outputs minted before tracking.
type escrowBackfill struct {
	Next    string `json:"next"`
	StopDAA uint64 `json:"stop_daa"`
	Done    bool   `json:"done,omitempty"`
}

// backfillSteps bounds the chain blocks read per poll.
const backfillSteps = 200

func (s *serviceRelay) backfillEscrowsLocked() {
	if s.verifier == nil || s.verifier.identity.EscrowScript == "" || s.backfillDAA == 0 || s.state.Cursor == "" {
		return
	}
	b := s.state.Backfill
	if b == nil || (b.Done && b.StopDAA != s.backfillDAA) {
		b = &escrowBackfill{Next: s.state.Cursor, StopDAA: s.backfillDAA}
		s.state.Backfill = b
		s.info("escrow backfill started", "stop_daa", b.StopDAA)
	}
	if b.Done {
		return
	}
	for i := 0; i < backfillSteps && b.Next != ""; i++ {
		block, err := s.rpc.GetBlock(b.Next, true)
		if err != nil || block.Header == nil || block.VerboseData == nil {
			return
		}
		if block.Header.DaaScore < b.StopDAA {
			b.Next = ""
			break
		}
		s.recordEscrowLocked(block)
		b.Next = block.VerboseData.SelectedParentHash
	}
	if b.Next == "" {
		b.Done = true
		v := s.escrowViewLocked()
		s.info("escrow backfill finished", "stop_daa", b.StopDAA, "outputs", v.tracked, "locked_krx", float64(v.lockedSompi)/1e8)
	}
	s.saveLocked() //nolint:errcheck
}
