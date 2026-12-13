package pmn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
)

const createLotteryTransfers = `
ALTER TABLE pmn_lottery_contributions ADD COLUMN IF NOT EXISTS contribution_seq bigint GENERATED ALWAYS AS IDENTITY;
CREATE INDEX IF NOT EXISTS pmn_lottery_contribution_order
    ON pmn_lottery_contributions (ledger, contribution_seq) INCLUDE (contribution_sompi)
    WHERE contribution_sompi > 0;
CREATE TABLE IF NOT EXISTS pmn_lottery_transfers (
    ledger text NOT NULL,
    id uuid NOT NULL,
    destination text NOT NULL,
    through_contribution bigint NOT NULL CHECK (through_contribution > 0),
    amount_sompi numeric(20, 0) NOT NULL CHECK (amount_sompi BETWEEN 1 AND 18446744073709551615),
    signed_transfer bytea,
    txid text CHECK (txid ~ '^[0-9a-f]{64}$'),
    submitted_at timestamptz,
    confirmed_at timestamptz,
    PRIMARY KEY (ledger, id),
    UNIQUE (ledger, through_contribution),
    UNIQUE (ledger, txid),
    CHECK ((signed_transfer IS NULL) = (txid IS NULL)),
    CHECK (submitted_at IS NULL OR txid IS NOT NULL),
    CHECK (confirmed_at IS NULL OR submitted_at IS NOT NULL)
);
CREATE UNIQUE INDEX IF NOT EXISTS pmn_one_pending_lottery_transfer
    ON pmn_lottery_transfers (ledger) WHERE confirmed_at IS NULL;`

type LotteryTransfer struct {
	ID          string `json:"id"`
	Network     string `json:"network"`
	Pool        string `json:"pool"`
	Destination string `json:"destination"`
	Source      string `json:"source,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Cycle       int64  `json:"cycle,omitempty"`
	Amount      uint64 `json:"amount_sompi,string"`
	TxID        string `json:"txid,omitempty"`
	Status      string `json:"status"`
}

const readLotteryTransfer = `
SELECT destination, amount_sompi::text, coalesce(txid, ''), signed_transfer, source_address, kind, cycle,
       CASE WHEN confirmed_at IS NOT NULL THEN 'confirmed'
            WHEN submitted_at IS NOT NULL THEN 'submitted'
            WHEN signed_transfer IS NOT NULL THEN 'ready'
            ELSE 'planned' END
FROM pmn_lottery_transfers WHERE ledger = $1 AND id = $2`

func (l *Ledger) readLotteryTransfer(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id uuid.UUID) (LotteryTransfer, []byte, error) {
	out := LotteryTransfer{ID: id.String(), Network: l.network, Pool: l.lotteryPoolAddress()}
	var signed []byte
	var amount string
	err := db.QueryRow(ctx, readLotteryTransfer, l.namespace, id).Scan(&out.Destination, &amount, &out.TxID, &signed, &out.Source, &out.Kind, &out.Cycle, &out.Status)
	if err == nil {
		out.Amount, err = parseLotteryAmount(amount)
	}
	return out, signed, err
}

func (l *Ledger) lotteryPoolAddress() string {
	return l.namespace[len(l.network)+1:]
}

// PlanLotteryTransfer reserves a prefix of contributions allocated to the
// current jackpot. The first funding plan binds the jackpot wallet.
func (l *Ledger) PlanLotteryTransfer(ctx context.Context, id uuid.UUID, destination string, maximum uint64) (LotteryTransfer, error) {
	return l.planLotteryFunding(ctx, id, "reserve", destination, maximum)
}

// PlanLotteryBurn reserves overflow already allocated to the canonical Keryx
// burn address. An unsettled burn remains payable even after a new draw opens.
func (l *Ledger) PlanLotteryBurn(ctx context.Context, id uuid.UUID, maximum uint64) (LotteryTransfer, error) {
	return l.planLotteryFunding(ctx, id, "burn", lotteryBurnAddress(l.network), maximum)
}

func (l *Ledger) planLotteryFunding(ctx context.Context, id uuid.UUID, kind, destination string, maximum uint64) (LotteryTransfer, error) {
	if id == uuid.Nil {
		return LotteryTransfer{}, errors.New("a nonzero transfer UUID is required")
	}
	pool := l.lotteryPoolAddress()
	if err := validateLotteryAddresses(l.network, pool, destination); err != nil {
		return LotteryTransfer{}, err
	}
	if kind == "reserve" && destination == lotteryBurnAddress(l.network) {
		return LotteryTransfer{}, errors.New("the burn address cannot receive jackpot funding")
	}
	if maximum > maxLotteryValue {
		return LotteryTransfer{}, errors.New("lottery limit exceeds the Keryx transaction range")
	}
	if maximum == 0 {
		maximum = maxLotteryValue
	}
	var out LotteryTransfer
	err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		existing, _, err := l.readLotteryTransfer(ctx, tx, id)
		if err == nil {
			if existing.Kind != kind || existing.Destination != destination || existing.Amount > maximum {
				return errors.New("transfer UUID is already bound to different terms")
			}
			out = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var last, paid int64
		var pending bool
		err = tx.QueryRow(ctx, `
			SELECT coalesce(max(through_contribution) FILTER (WHERE kind = $2), 0),
			       coalesce(bool_or(confirmed_at IS NULL), false)
			FROM pmn_lottery_transfers WHERE ledger = $1`, l.namespace, kind).Scan(&last, &pending)
		if err != nil {
			return err
		}
		if pending {
			return errors.New("the previous lottery transfer is still pending")
		}
		cycle, err := l.activeLotteryCycle(ctx, tx)
		if err != nil {
			return err
		}
		if kind == "reserve" {
			if cycle.address == "" {
				if _, err := lotteryAddressScript(l.network, destination, true); err != nil {
					return fmt.Errorf("the new reserve requires a Schnorr wallet for its offline payout: %w", err)
				}
			}
			if cycle.address != "" && cycle.address != destination {
				return errors.New("lottery reserve is already bound to another wallet address")
			}
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(amount_sompi), 0)::bigint FROM pmn_lottery_transfers
				WHERE ledger = $1 AND cycle = $2 AND kind = 'reserve'`, l.namespace, cycle.number).Scan(&paid); err != nil {
				return err
			}
		}
		var through int64
		var amount string
		err = tx.QueryRow(ctx, `
			WITH parts AS (
				SELECT contribution_seq, CASE WHEN $4 = 'reserve' THEN coalesce(reserve_sompi, contribution_sompi)
					ELSE contribution_sompi - coalesce(reserve_sompi, contribution_sompi) END AS value
				FROM pmn_lottery_contributions
				WHERE ledger = $1 AND contribution_seq > $2 AND contribution_sompi > 0
					AND ($4 = 'burn' OR coalesce(lottery_cycle, 1) = $5)
			), outstanding AS (
				SELECT contribution_seq, sum(value) OVER (ORDER BY contribution_seq) AS running_total
				FROM parts WHERE value > 0
			)
			SELECT contribution_seq, running_total::text FROM outstanding
			WHERE running_total BETWEEN $6::bigint AND $3::text::numeric
			      AND ($4 = 'burn' OR running_total = $7::bigint OR running_total <= $7::bigint - $6::bigint)
			ORDER BY contribution_seq DESC LIMIT 1`, l.namespace, last, strconv.FormatUint(maximum, 10),
			kind, cycle.number, int64(minLotteryOutput), lotteryReserveCap-paid).Scan(&through, &amount)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("no transferable lottery balance within the amount and output limits")
		}
		if err != nil {
			return err
		}
		value, err := parseLotteryAmount(amount)
		if err != nil {
			return err
		}
		if kind == "reserve" && cycle.address == "" {
			if _, err := tx.Exec(ctx, `UPDATE pmn_lottery_cycles SET reserve_address = $3 WHERE ledger = $1 AND cycle = $2`,
				l.namespace, cycle.number, destination); err != nil {
				return err
			}
		}
		out = LotteryTransfer{
			ID: id.String(), Network: l.network, Pool: pool, Destination: destination, Amount: value,
			Status: "planned", Kind: kind, Cycle: cycle.number,
		}
		return l.insertLotteryTransfer(ctx, tx, out, id, through)
	})
	return out, err
}

func (l *Ledger) insertLotteryTransfer(ctx context.Context, tx pgx.Tx, out LotteryTransfer, id uuid.UUID, through int64) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO pmn_lottery_transfers
			(ledger, id, destination, through_contribution, amount_sompi, kind, cycle, source_address)
		VALUES ($1, $2, $3, $4, $5::text::numeric, $6, $7, $8)`,
		l.namespace, id, out.Destination, through, strconv.FormatUint(out.Amount, 10), out.Kind, out.Cycle, out.Source)
	return err
}

// LotteryTransferStatus reads the plan, without contacting the Keryx node.
func (l *Ledger) LotteryTransferStatus(ctx context.Context, id uuid.UUID) (LotteryTransfer, error) {
	out, _, err := l.readLotteryTransfer(ctx, l.db, id)
	return out, err
}

// StageLotteryTransfer durably binds the plan to precisely one signed payment.
func (l *Ledger) StageLotteryTransfer(ctx context.Context, id uuid.UUID, signed LotterySignedTransfer) (LotteryTransfer, error) {
	plan, _, err := l.readLotteryTransfer(ctx, l.db, id)
	if err != nil {
		return LotteryTransfer{}, err
	}
	txid, err := validateLotteryTransaction(plan, signed)
	if err != nil {
		return LotteryTransfer{}, err
	}
	encoded, err := json.Marshal(signed)
	if err != nil {
		return LotteryTransfer{}, err
	}
	var out LotteryTransfer
	err = pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		existing, saved, err := l.readLotteryTransfer(ctx, tx, id)
		if err != nil {
			return err
		}
		out = existing
		if len(saved) != 0 {
			if existing.TxID != txid || !bytes.Equal(saved, encoded) {
				return errors.New("transfer already has an immutable signed transaction")
			}
			return nil
		}
		_, err = tx.Exec(ctx, `
			UPDATE pmn_lottery_transfers SET txid = $3, signed_transfer = $4
			WHERE ledger = $1 AND id = $2 AND signed_transfer IS NULL`, l.namespace, id, txid, encoded)
		out.TxID, out.Status = txid, "ready"
		return err
	})
	return out, err
}

type lotteryNode interface {
	GetBlockDAGInfo() (*keryxwire.GetBlockDagInfoResponseMessage, error)
	GetInfo() (*keryxwire.GetInfoResponseMessage, error)
	GetUTXOEntriesByOutpoints([]*keryxwire.RpcOutpoint) ([]*keryxwire.RpcUtxosByAddressesEntry, error)
	SubmitTransaction(*keryxwire.RpcTransaction) (string, error)
}

// SendLotteryTransfer reconciles an already staged payment before attempting to
// send it. Every attempt starts by reloading the same durable transaction.
func (l *Ledger) SendLotteryTransfer(ctx context.Context, id uuid.UUID, node lotteryNode) (LotteryTransfer, error) {
	plan, saved, err := l.readLotteryTransfer(ctx, l.db, id)
	if err != nil || plan.Status == "confirmed" {
		return plan, err
	}
	if len(saved) == 0 {
		return plan, errors.New("stage the signed transaction before sending")
	}
	var signed LotterySignedTransfer
	if err := json.Unmarshal(saved, &signed); err != nil {
		return plan, err
	}
	if txid, err := validateLotteryTransaction(plan, signed); err != nil || txid != plan.TxID {
		return plan, errors.New("persisted lottery transaction failed verification")
	}
	info, err := node.GetInfo()
	if err != nil {
		return plan, err
	}
	if !info.GetIsSynced() {
		return plan, errors.New("Keryx node is not synchronized")
	}
	dag, err := node.GetBlockDAGInfo()
	if err != nil {
		return plan, err
	}
	depth, err := lotteryConfirmationDepth(plan.Network, dag.GetNetworkName())
	if err != nil {
		return plan, err
	}
	target := &keryxwire.RpcOutpoint{TransactionId: plan.TxID, Index: 0}
	outpoints := []*keryxwire.RpcOutpoint{target}
	for _, input := range signed.Transaction.Inputs {
		outpoints = append(outpoints, input.PreviousOutpoint)
	}
	entries, err := node.GetUTXOEntriesByOutpoints(outpoints)
	if err != nil {
		return plan, err
	}
	for _, entry := range entries {
		if !sameLotteryOutpoint(target, entry.GetOutpoint()) {
			continue
		}
		utxo := entry.GetUtxoEntry()
		expected := signed.Transaction.Outputs[0]
		if utxo == nil || utxo.IsCoinbase || utxo.Amount != expected.Amount || !sameLotteryScript(expected.ScriptPublicKey, utxo.ScriptPublicKey) {
			return plan, errors.New("lottery output does not match the signed transaction")
		}
		confirmed := utxo.BlockDaaScore <= dag.VirtualDaaScore && dag.VirtualDaaScore-utxo.BlockDaaScore >= depth
		return l.markLotteryTransfer(ctx, id, plan.TxID, confirmed)
	}
	poolScript, _ := lotteryAddressScript(plan.Network, plan.spendingAddress(), true)
	for _, input := range signed.Inputs {
		if !hasLotteryInput(entries, input, poolScript) {
			return plan, errors.New("lottery funding outpoint is missing or changed; keep the transfer pending and reconcile the saved txid")
		}
	}
	if err := ctx.Err(); err != nil {
		return plan, err
	}
	nodeTxID, err := node.SubmitTransaction(signed.Transaction)
	if err != nil {
		return plan, fmt.Errorf("lottery submission unresolved for %s; retry the same transfer UUID: %w", plan.TxID, err)
	}
	if nodeTxID != plan.TxID {
		return plan, errors.New("unexpected transaction ID from Keryx; reconcile the persisted transaction")
	}
	return l.markLotteryTransfer(ctx, id, plan.TxID, false)
}

func (l *Ledger) markLotteryTransfer(ctx context.Context, id uuid.UUID, txid string, confirmed bool) (LotteryTransfer, error) {
	var out LotteryTransfer
	err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE pmn_lottery_transfers SET submitted_at = coalesce(submitted_at, clock_timestamp()),
				confirmed_at = CASE WHEN $4 THEN coalesce(confirmed_at, clock_timestamp()) ELSE confirmed_at END
			WHERE ledger = $1 AND id = $2 AND txid = $3`, l.namespace, id, txid, confirmed)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("lottery transaction changed during reconciliation")
		}
		out, _, err = l.readLotteryTransfer(ctx, tx, id)
		if err != nil {
			return err
		}
		if confirmed && out.Kind == "prize" {
			return l.settleLotteryCycle(ctx, tx, out.Cycle)
		}
		return nil
	})
	return out, err
}

func sameLotteryOutpoint(a, b *keryxwire.RpcOutpoint) bool {
	return a != nil && b != nil && a.TransactionId == b.TransactionId && a.Index == b.Index
}

func sameLotteryScript(a, b *keryxwire.RpcScriptPublicKey) bool {
	return a != nil && b != nil && a.Version == b.Version && a.ScriptPublicKey == b.ScriptPublicKey
}

func hasLotteryInput(entries []*keryxwire.RpcUtxosByAddressesEntry, input LotteryInput, script *keryxwire.RpcScriptPublicKey) bool {
	want := &keryxwire.RpcOutpoint{TransactionId: input.TxID, Index: input.Index}
	for _, entry := range entries {
		utxo := entry.GetUtxoEntry()
		if sameLotteryOutpoint(want, entry.GetOutpoint()) && utxo.GetAmount() == input.Amount &&
			sameLotteryScript(script, utxo.GetScriptPublicKey()) {
			return true
		}
	}
	return false
}
