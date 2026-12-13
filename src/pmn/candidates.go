package pmn

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type Candidate struct {
	Hash    []byte
	Data    []byte
	Attempt int64
}

type CandidateStatus string

const (
	CandidateAccepted CandidateStatus = "accepted"
	CandidateKnown    CandidateStatus = "known"
	CandidateRejected CandidateStatus = "rejected"
)

// ClaimCandidate reserves a pending candidate past the node RPC timeout. A
// crashed worker leaves it eligible again when the reservation expires.
func (l *Ledger) ClaimCandidate(ctx context.Context) (*Candidate, error) {
	var c Candidate
	err := l.db.QueryRow(ctx, `
		WITH ready AS (
			SELECT hash FROM pmn_block_candidates
			WHERE ledger = $1 AND status = 'pending' AND next_attempt <= clock_timestamp()
			ORDER BY next_attempt, share_seq LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE pmn_block_candidates AS c
		SET next_attempt = clock_timestamp() + interval '30 seconds', attempts = c.attempts + 1
		FROM ready WHERE c.ledger = $1 AND c.hash = ready.hash
		RETURNING c.hash, c.block_data, c.attempts`, l.namespace).Scan(&c.Hash, &c.Data, &c.Attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// CompleteCandidate records what the node reported. Chain confirmation is
// evaluated independently of this delivery status.
func (l *Ledger) CompleteCandidate(ctx context.Context, c Candidate, status CandidateStatus) (bool, error) {
	result, err := l.db.Exec(ctx, `
		UPDATE pmn_block_candidates SET status = $4
		WHERE ledger = $1 AND hash = $2 AND attempts = $3 AND status = 'pending'`,
		l.namespace, c.Hash, c.Attempt, string(status))
	return result.RowsAffected() == 1, err
}
