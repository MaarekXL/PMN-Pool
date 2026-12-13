package pmn

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const createShares = `
CREATE TABLE IF NOT EXISTS pmn_shares (
    seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ledger text NOT NULL,
    proof_id bytea NOT NULL CHECK (octet_length(proof_id) = 32),
    wallet text NOT NULL,
    worker text NOT NULL,
    daa bigint NOT NULL CHECK (daa >= 0),
    tier smallint NOT NULL CHECK (tier BETWEEN 0 AND 7),
    share_target bytea NOT NULL CHECK (octet_length(share_target) = 32),
    weighted_work numeric(81, 0) NOT NULL CHECK (weighted_work > 0),
    candidate_hash bytea CHECK (octet_length(candidate_hash) = 32),
    received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (ledger, proof_id)
);
CREATE INDEX IF NOT EXISTS pmn_shares_ledger_seq ON pmn_shares (ledger, seq DESC);
CREATE TABLE IF NOT EXISTS pmn_block_candidates (
    ledger text NOT NULL,
    hash bytea NOT NULL CHECK (octet_length(hash) = 32),
    share_seq bigint NOT NULL REFERENCES pmn_shares (seq),
    block_data bytea NOT NULL CHECK (octet_length(block_data) > 0),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'known', 'rejected')),
    attempts bigint NOT NULL DEFAULT 0,
    next_attempt timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (ledger, hash)
);
CREATE INDEX IF NOT EXISTS pmn_candidates_pending ON pmn_block_candidates (ledger, next_attempt, share_seq)
    WHERE status = 'pending';`

var ErrUnknownAnchor = errors.New("share sequence not found in this ledger")
var ErrPrunedWindow = errors.New("PPLNS window reaches purged share history")

type Share struct {
	ProofID       [32]byte
	Wallet        string
	Worker        string
	DAA           int64
	Tier          uint32
	ShareTarget   [32]byte
	WeightedWork  *big.Int
	CandidateHash []byte
	CandidateData []byte
	TemplateTime  time.Time
}

type Ledger struct {
	db           *pgxpool.Pool
	network      string
	namespace    string
	writes       chan ledgerWrite
	writeContext context.Context
	stopWrites   context.CancelFunc
	writerDone   chan struct{}
	retention    bool
}

// Open opens a development ledger and creates its tables when needed.
func Open(ctx context.Context, dsn, network, poolAddress string) (*Ledger, error) {
	return openLedger(ctx, dsn, network, poolAddress, true, false)
}

// OpenExisting opens a provisioned ledger without issuing database DDL.
func OpenExisting(ctx context.Context, dsn, network, poolAddress string) (*Ledger, error) {
	return openLedger(ctx, dsn, network, poolAddress, false, false)
}

// OpenLocalExisting requires a provisioned schema and Unix-domain sockets for every host.
func OpenLocalExisting(ctx context.Context, dsn, network, poolAddress string) (*Ledger, error) {
	return openLedger(ctx, dsn, network, poolAddress, false, true)
}

func openLedger(ctx context.Context, dsn, network, poolAddress string, initialize, localSocket bool) (*Ledger, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	if localSocket {
		if !filepath.IsAbs(config.ConnConfig.Host) {
			return nil, errors.New("hardened runtime requires a PostgreSQL Unix socket")
		}
		for _, fallback := range config.ConnConfig.Fallbacks {
			if !filepath.IsAbs(fallback.Host) {
				return nil, errors.New("hardened runtime requires Unix sockets for every PostgreSQL host")
			}
		}
	}
	config.MaxConns = min(config.MaxConns, 8)
	if config.MinConns > config.MaxConns || config.MinIdleConns > config.MaxConns {
		return nil, errors.New("PostgreSQL connection minima exceed PMN's eight-connection ceiling")
	}
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	if err = prepareSchema(ctx, db, initialize); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare PMN share ledger: %w", err)
	}
	ledger := &Ledger{db: db, network: network, namespace: network + "/" + poolAddress}
	if poolAddress != "" {
		if err = ledger.loadRetention(ctx); err != nil {
			db.Close()
			return nil, err
		}
	}
	ledger.writes = make(chan ledgerWrite, shareQueueCapacity)
	ledger.writeContext, ledger.stopWrites = context.WithCancel(context.Background())
	ledger.writerDone = make(chan struct{})
	go ledger.writeShares()
	return ledger, nil
}

func prepareSchema(ctx context.Context, db *pgxpool.Pool, initialize bool) error {
	var fsync string
	if err := db.QueryRow(ctx, `SHOW fsync`).Scan(&fsync); err != nil {
		return err
	}
	if fsync != "on" {
		return errors.New("the PMN share ledger requires PostgreSQL fsync")
	}
	if initialize {
		return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			// Serialize first-time schema creation, including simultaneous bridge starts.
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('PMN schema', 0))`); err != nil {
				return err
			}
			var partitioned bool
			if err := tx.QueryRow(ctx, `SELECT to_regclass('pmn_share_retention') IS NOT NULL`).Scan(&partitioned); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `SELECT set_config('search_path', format('%I, pg_catalog, pg_temp', current_schema()), true)`); err != nil {
				return err
			}
			if !partitioned {
				if _, err := tx.Exec(ctx, createShares+createPayments); err != nil {
					return err
				}
			}
			_, err := tx.Exec(ctx, createMiningRewardAccounting+createLotteryTransfers+createLotteryCycles+createMiningTime)
			return err
		})
	}
	var ready bool
	if err := db.QueryRow(ctx, `SELECT bool_and(to_regclass(format('%I.%I', current_schema(), name)) IS NOT NULL)
		FROM unnest(ARRAY['pmn_shares', 'pmn_block_candidates', 'pmn_confirmed_rewards', 'pmn_reward_credits',
			'pmn_mining_reward_fees', 'pmn_lottery_contributions', 'pmn_lottery_transfers', 'pmn_lottery_cycles', 'pmn_mining_time', 'pmn_payables', 'pmn_payout_runs', 'pmn_payout_items']) AS tables(name)`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return errors.New("PMN database schema is incomplete; run pmn-payments init-schema as its owner")
	}
	return nil
}

func (l *Ledger) Close() {
	l.stopWrites()
	<-l.writerDone
	l.db.Close()
}

func (l *Ledger) Ping(ctx context.Context) error { return l.db.Ping(ctx) }

// recordCandidate persists the share and its wire block as one transaction.
func (l *Ledger) recordCandidate(ctx context.Context, s Share) (int64, error) {
	if l.retention {
		entry := newLedgerWrite(ctx, s, s.WeightedWork.String())
		sequences, err := l.insertPartitionedBatch(ctx, []ledgerWrite{entry}, s.CandidateHash, s.CandidateData)
		if err != nil {
			return 0, err
		}
		return shareWriteResult(sequences[s.ProofID])
	}
	var sequence int64
	// The materialized row acquires the transaction lock before the INSERT can
	// allocate a sequence. Autocommit releases it after the WAL flush, in one round trip.
	err := l.db.QueryRow(ctx, `
		WITH locked AS MATERIALIZED (
			SELECT pg_advisory_xact_lock(hashtextextended($1, 0)),
			       set_config('synchronous_commit', 'on', true)
		), inserted AS (
			INSERT INTO pmn_shares (ledger, proof_id, wallet, worker, daa, tier, share_target, weighted_work, candidate_hash)
			SELECT $1::text, $2::bytea, $3::text, $4::text, $5::bigint, $6::smallint, $7::bytea, $8::text::numeric, $9::bytea
			FROM locked
			ON CONFLICT (ledger, proof_id) DO NOTHING RETURNING seq
		), queued AS (
			INSERT INTO pmn_block_candidates (ledger, hash, share_seq, block_data)
			SELECT $1, $9, seq, $10::bytea FROM inserted WHERE $10 IS NOT NULL
		)
		SELECT seq FROM inserted`,
		l.namespace, s.ProofID[:], s.Wallet, s.Worker, s.DAA, int16(s.Tier), s.ShareTarget[:], s.WeightedWork.String(), s.CandidateHash, s.CandidateData,
	).Scan(&sequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return sequence, err
}

func (l *Ledger) Preview(ctx context.Context, anchor int64, window *big.Int, reward uint64) (Preview, error) {
	if !l.retention {
		return l.preview(ctx, l.db, anchor, window, reward)
	}
	// Keep the anchor, purge watermark and all preview pages in the same snapshot.
	var preview Preview
	err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		preview, err = l.preview(ctx, tx, anchor, window, reward)
		return err
	})
	return preview, err
}

func (l *Ledger) preview(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, anchor int64, window *big.Int, reward uint64) (Preview, error) {
	if anchor <= 0 || window == nil || window.Sign() <= 0 {
		return Preview{}, errors.New("a positive anchor and window are required")
	}
	var prunedThrough int64
	if l.retention {
		if _, err := db.Exec(ctx, `LOCK TABLE ONLY pmn_shares IN ACCESS SHARE MODE`); err != nil {
			return Preview{}, err
		}
		if err := db.QueryRow(ctx, `SELECT pruned_through FROM pmn_share_retention WHERE ledger = $1`, l.namespace).Scan(&prunedThrough); err != nil {
			return Preview{}, err
		}
		if anchor <= prunedThrough {
			return Preview{}, ErrPrunedWindow
		}
	}
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pmn_shares WHERE ledger = $1 AND seq = $2)`,
		l.namespace, anchor).Scan(&exists); err != nil {
		return Preview{}, err
	}
	if !exists {
		return Preview{}, ErrUnknownAnchor
	}

	remaining := new(big.Int).Set(window)
	contributions := make(map[string]*big.Int)
	upper := anchor
	for remaining.Sign() > 0 && upper > 0 {
		// Group each bounded page in PostgreSQL. Only the page containing the
		// cutoff needs cumulative weights to prorate its oldest included share.
		rows, err := db.Query(ctx, `
			WITH page AS MATERIALIZED (
				SELECT seq, wallet, weighted_work FROM pmn_shares
				WHERE ledger = $1 AND seq <= $2 AND seq > $3 ORDER BY seq DESC LIMIT 16384
			), page_bounds AS (
				SELECT min(seq) AS oldest, sum(weighted_work) AS total FROM page
			), included AS (
				SELECT p.wallet, p.weighted_work FROM page p CROSS JOIN page_bounds b WHERE b.total <= $4::text::numeric
				UNION ALL
				SELECT wallet, least(weighted_work, $4::text::numeric - preceding_work)
				FROM (
					SELECT p.wallet, p.weighted_work, coalesce(sum(p.weighted_work) OVER (
						ORDER BY p.seq DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS preceding_work
					FROM page p CROSS JOIN page_bounds b WHERE b.total > $4::text::numeric
				) AS final_page WHERE preceding_work < $4::text::numeric
			)
			SELECT b.oldest, i.wallet, sum(i.weighted_work)::text
			FROM included i CROSS JOIN page_bounds b GROUP BY b.oldest, i.wallet`, l.namespace, upper, prunedThrough, remaining.String())
		if err != nil {
			return Preview{}, err
		}
		last := int64(0)
		for rows.Next() {
			var wallet, encoded string
			if err := rows.Scan(&last, &wallet, &encoded); err != nil {
				rows.Close()
				return Preview{}, err
			}
			work, ok := new(big.Int).SetString(encoded, 10)
			if !ok || work.Sign() <= 0 || work.Cmp(remaining) > 0 {
				rows.Close()
				return Preview{}, errors.New("invalid weight in share ledger")
			}
			if contributions[wallet] == nil {
				contributions[wallet] = new(big.Int)
			}
			contributions[wallet].Add(contributions[wallet], work)
			remaining.Sub(remaining, work)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Preview{}, err
		}
		upper = last - 1
	}
	if prunedThrough > 0 && remaining.Sign() > 0 {
		return Preview{}, ErrPrunedWindow
	}

	used := new(big.Int).Sub(window, remaining)
	return Preview{
		Anchor: anchor, WindowWork: window.String(), IncludedWork: used.String(), Reward: reward,
		Credits: allocate(contributions, used, reward),
	}, nil
}
