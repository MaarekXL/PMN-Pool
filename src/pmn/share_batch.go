package pmn

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	shareQueueCapacity = 1024
	maxShareBatch      = 32
	shareWriteTimeout  = 3 * time.Second
)

var (
	ErrShareQueueFull = errors.New("PMN share queue is full")
	errLedgerClosed   = errors.New("PMN share ledger is closed")
	shareQueueFull    = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pmn_share_queue_full_total",
		Help: "Ordinary verified shares refused because the in-memory write queue was full.",
	})
	shareBatchSize = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pmn_share_batch_size",
		Help:    "Number of ordinary verified shares sent to PostgreSQL per write.",
		Buckets: []float64{1, 2, 4, 8, 16, maxShareBatch},
	})
)

type shareRow struct {
	proofID     [32]byte
	wallet      string
	worker      string
	daa         int64
	tier        int16
	shareTarget [32]byte
	work        string
	template    time.Time
}

type ledgerWrite struct {
	ctx    context.Context
	row    shareRow
	result chan writeResult
	turn   *candidateTurn
}

type writeResult struct {
	sequence int64
	err      error
}

type candidateTurn struct {
	ready chan struct{}
	done  chan struct{}
}

// Record acknowledges verified work after PostgreSQL commits it. A replay
// returns zero; a candidate is recorded in the same order as ordinary shares.
func (l *Ledger) Record(ctx context.Context, s Share) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if l.writeContext.Err() != nil {
		return 0, errLedgerClosed
	}
	if len(s.Wallet) == 0 || len(s.Wallet) > 80 || len(s.Worker) > 64 || s.DAA < 0 || s.Tier > 7 ||
		s.WeightedWork == nil || s.WeightedWork.Sign() <= 0 || s.WeightedWork.BitLen() > 270 {
		return 0, errors.New("invalid verified share metadata")
	}
	work := s.WeightedWork.String()
	if len(work) > 81 {
		return 0, errors.New("share weight exceeds the ledger range")
	}
	if (s.CandidateHash == nil) != (s.CandidateData == nil) {
		return 0, errors.New("a block candidate requires both its hash and wire data")
	}
	if s.CandidateHash != nil {
		return l.recordCandidateInOrder(ctx, s)
	}
	entry := newLedgerWrite(ctx, s, work)
	entry.result = make(chan writeResult, 1)
	select {
	case l.writes <- entry:
	case <-l.writeContext.Done():
		return 0, errLedgerClosed
	default:
		shareQueueFull.Inc()
		return 0, ErrShareQueueFull
	}
	select {
	case result := <-entry.result:
		return result.sequence, result.err
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-l.writeContext.Done():
		return 0, errLedgerClosed
	}
}

func newLedgerWrite(ctx context.Context, s Share, work string) ledgerWrite {
	return ledgerWrite{ctx: ctx, row: shareRow{
		proofID: s.ProofID, wallet: strings.Clone(s.Wallet), worker: strings.Clone(s.Worker),
		daa: s.DAA, tier: int16(s.Tier), shareTarget: s.ShareTarget, work: work, template: s.TemplateTime,
	}}
}

func shareWriteResult(seq int64) (int64, error) {
	if seq < 0 {
		return 0, ErrExpiredTemplate
	}
	return seq, nil
}

// Only the ordering marker waits in the RAM queue. The submitting goroutine
// retains the wire block and saves it when the writer reaches the marker.
func (l *Ledger) recordCandidateInOrder(ctx context.Context, s Share) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, shareWriteTimeout)
	defer cancel()
	stop := context.AfterFunc(l.writeContext, cancel)
	defer stop()
	turn := candidateTurn{ready: make(chan struct{}), done: make(chan struct{})}
	defer close(turn.done)
	select {
	case l.writes <- ledgerWrite{ctx: ctx, turn: &turn}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	select {
	case <-turn.ready:
		return l.recordCandidate(ctx, s)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (l *Ledger) writeShares() {
	defer close(l.writerDone)
	var next ledgerWrite
	var haveNext bool
	var batch [maxShareBatch]ledgerWrite
	for l.writeContext.Err() == nil {
		if !haveNext {
			select {
			case next = <-l.writes:
			case <-l.writeContext.Done():
				return
			}
		}
		haveNext = false
		if next.turn != nil {
			if next.ctx.Err() == nil {
				close(next.turn.ready)
				select {
				case <-next.turn.done:
				case <-l.writeContext.Done():
					return
				}
			}
			continue
		}
		batch[0] = next
		next = ledgerWrite{}
		length := 1
	collect:
		for length < len(batch) {
			select {
			case entry := <-l.writes:
				if entry.turn != nil {
					next, haveNext = entry, true
					break collect
				}
				batch[length] = entry
				length++
			default:
				break collect
			}
		}
		l.flushShares(batch[:length])
		clear(batch[:length])
	}
}

func (l *Ledger) flushShares(batch []ledgerWrite) {
	active := batch[:0]
	for _, entry := range batch {
		if err := entry.ctx.Err(); err != nil {
			entry.result <- writeResult{err: err}
			continue
		}
		active = append(active, entry)
	}
	if len(active) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(l.writeContext, shareWriteTimeout)
	defer cancel()
	shareBatchSize.Observe(float64(len(active)))
	var sequences map[[32]byte]int64
	var err error
	if l.retention {
		sequences, err = l.insertPartitionedBatch(ctx, active, nil, nil)
	} else {
		sequences, err = l.insertShareBatch(ctx, active)
	}
	for _, entry := range active {
		if err != nil {
			entry.result <- writeResult{err: err}
			continue
		}
		proof := entry.row.proofID
		seq, shareErr := shareWriteResult(sequences[proof])
		entry.result <- writeResult{sequence: seq, err: shareErr}
		delete(sequences, proof)
	}
}

func (l *Ledger) insertShareBatch(ctx context.Context, batch []ledgerWrite) (map[[32]byte]int64, error) {
	rows, err := l.db.Query(ctx, `
		WITH locked AS MATERIALIZED (
			SELECT pg_advisory_xact_lock(hashtextextended($1, 0)),
			       set_config('synchronous_commit', 'on', true)
		)
		INSERT INTO pmn_shares (ledger, proof_id, wallet, worker, daa, tier, share_target, weighted_work)
		SELECT $1::text, i.proof, i.wallet, i.worker, i.daa, i.tier, i.target, i.weight::numeric
		FROM `+shareRowsSQL+`
		CROSS JOIN locked ORDER BY i.ordinal
		ON CONFLICT (ledger, proof_id) DO NOTHING RETURNING seq, proof_id`, l.shareArgs(batch)...)
	return readShareSequences(rows, err, len(batch))
}

const shareRowsSQL = `unnest($2::bytea[], $3::text[], $4::text[], $5::bigint[], $6::smallint[], $7::bytea[], $8::text[])
	WITH ORDINALITY AS i(proof, wallet, worker, daa, tier, target, weight, ordinal)`

func (l *Ledger) shareArgs(batch []ledgerWrite) []any {
	length := len(batch)
	proofs := make([][]byte, length)
	wallets := make([]string, length)
	workers := make([]string, length)
	levels := make([]int64, length)
	tiers := make([]int16, length)
	targets := make([][]byte, length)
	weights := make([]string, length)
	for i := range batch {
		row := &batch[i].row
		proofs[i], wallets[i], workers[i] = row.proofID[:], row.wallet, row.worker
		levels[i], tiers[i] = row.daa, row.tier
		targets[i], weights[i] = row.shareTarget[:], row.work
	}
	return []any{l.namespace, proofs, wallets, workers, levels, tiers, targets, weights}
}

func (l *Ledger) insertPartitionedBatch(ctx context.Context, batch []ledgerWrite, candidateHash, candidateData []byte) (map[[32]byte]int64, error) {
	var sequences map[[32]byte]int64
	templates := make([]time.Time, len(batch))
	for i := range batch {
		templates[i] = batch[i].row.template
	}
	args := append(l.shareArgs(batch), templates, candidateHash, candidateData)
	err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Acquire the lock in a separate statement so the replay lookup sees
		// every commit made by the preceding writer, even across UTC days.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0)), set_config('synchronous_commit', 'on', true)`, l.namespace); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			WITH incoming AS MATERIALIZED (
				SELECT DISTINCT ON (i.proof) i.*,
					($9::timestamptz[])[i.ordinal] BETWEEN
						greatest(statement_timestamp() - interval '24 hours', s.pruned_before + interval '10 minutes')
						AND statement_timestamp() + interval '10 minutes' AS valid
				FROM `+shareRowsSQL+` JOIN pmn_share_retention s ON s.ledger = $1
				ORDER BY i.proof, i.ordinal
			), inserted AS (
				INSERT INTO pmn_shares (ledger, proof_id, wallet, worker, daa, tier, share_target, weighted_work, candidate_hash, received_at)
				SELECT $1::text, i.proof, i.wallet, i.worker, i.daa, i.tier, i.target, i.weight::numeric, $10::bytea, statement_timestamp()
				FROM incoming i WHERE i.valid AND NOT EXISTS (
					SELECT FROM pmn_shares p WHERE p.ledger = $1 AND p.proof_id = i.proof)
				ORDER BY i.ordinal RETURNING seq, proof_id
			), queued AS (
				INSERT INTO pmn_block_candidates (ledger, hash, share_seq, block_data)
				SELECT $1, $10, seq, $11::bytea FROM inserted WHERE $10 IS NOT NULL
			)
			SELECT seq, proof_id FROM inserted UNION ALL SELECT -1::bigint, proof FROM incoming WHERE NOT valid`, args...)
		sequences, err = readShareSequences(rows, err, len(batch))
		return err
	})
	return sequences, err
}

func readShareSequences(rows pgx.Rows, err error, length int) (map[[32]byte]int64, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sequences := make(map[[32]byte]int64, length)
	for rows.Next() {
		var sequence int64
		var proof []byte
		if err = rows.Scan(&sequence, &proof); err != nil {
			return nil, err
		}
		sequences[[32]byte(proof)] = sequence
	}
	return sequences, rows.Err()
}
