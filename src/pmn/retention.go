package pmn

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

//go:embed retention.sql
var retentionSchema string

var (
	ErrExpiredTemplate    = errors.New("mining template is outside the share replay window")
	ErrCalibrationHistory = errors.New("PMN testnet needs at least six hours of recorded share history to calibrate its PPLNS window")
)

func (l *Ledger) loadRetention(ctx context.Context) error {
	if err := l.db.QueryRow(ctx, `SELECT to_regclass('pmn_share_retention') IS NOT NULL`).Scan(&l.retention); err != nil || !l.retention {
		return err
	}
	var namespace string
	if err := l.db.QueryRow(ctx, `SELECT ledger FROM pmn_share_retention`).Scan(&namespace); err != nil {
		return err
	}
	if namespace != l.namespace {
		return errors.New("the retention schema belongs to a different PMN pool or network")
	}
	return nil
}

// EnableRetention migrates an existing ledger in place. Run as the schema
// owner during a maintenance stop, then reopen the ledger with the new schema.
func (l *Ledger) EnableRetention(ctx context.Context, window *big.Int) error {
	if window == nil || window.Sign() <= 0 || window.BitLen() > 270 || len(window.String()) > 81 {
		return errors.New("retention requires a positive PPLNS window of up to 81 digits")
	}
	return l.enableRetention(ctx, window.String(), nil)
}

type TestnetWindowCalibration struct {
	Start      time.Time `json:"sample_start_utc"`
	End        time.Time `json:"sample_end_utc"`
	ShareCount int64     `json:"share_count"`
	WindowWork string    `json:"window_work"`
}

// EnableTestnetRetention fixes the PPLNS window at the work received during
// the six hours ending at the last committed testnet share.
func (l *Ledger) EnableTestnetRetention(ctx context.Context) (TestnetWindowCalibration, error) {
	if l.network != "testnet" {
		return TestnetWindowCalibration{}, errors.New("six-hour window calibration is only available for testnet")
	}
	var calibration TestnetWindowCalibration
	if err := l.enableRetention(ctx, "", &calibration); err != nil {
		return TestnetWindowCalibration{}, err
	}
	calibration.Start, calibration.End = calibration.Start.UTC(), calibration.End.UTC()
	return calibration, nil
}

func (l *Ledger) enableRetention(ctx context.Context, window string, calibration *TestnetWindowCalibration) error {
	return pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('PMN schema', 0))`); err != nil {
			return err
		}
		var configured bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('pmn_share_retention') IS NOT NULL`).Scan(&configured); err != nil {
			return err
		}
		if configured {
			if calibration != nil {
				return l.readTestnetCalibration(ctx, tx, calibration)
			}
			var existingWindow string
			if err := tx.QueryRow(ctx, `SELECT window_work::text FROM pmn_share_retention WHERE ledger = $1`, l.namespace).Scan(&existingWindow); err != nil {
				return err
			}
			if existingWindow != window {
				return errors.New("this ledger already has a fixed retention PPLNS window")
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE pmn_shares, pmn_block_candidates, pmn_confirmed_rewards,
			pmn_reward_credits, pmn_payables, pmn_payout_runs, pmn_payout_items IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		var otherPool bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pmn_shares WHERE ledger <> $1 UNION ALL SELECT FROM pmn_block_candidates WHERE ledger <> $1
			UNION ALL SELECT FROM pmn_confirmed_rewards WHERE ledger <> $1 UNION ALL SELECT FROM pmn_payables WHERE ledger <> $1
			UNION ALL SELECT FROM pmn_payout_runs WHERE ledger <> $1)`, l.namespace).Scan(&otherPool); err != nil {
			return err
		}
		if otherPool {
			return errors.New("share retention requires a database schema dedicated to this pool and network")
		}
		if calibration != nil {
			if err := l.measureTestnetWindow(ctx, tx, calibration); err != nil {
				return err
			}
			window = calibration.WindowWork
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('search_path', format('%I, pg_catalog, pg_temp', current_schema()), true),
			set_config('synchronous_commit', 'on', true)`); err != nil {
			return err
		}
		var lastSeq int64
		if err := tx.QueryRow(ctx, `SELECT greatest(coalesce(pg_sequence_last_value(pg_get_serial_sequence('pmn_shares', 'seq')::regclass), 0),
			coalesce((SELECT seq FROM pmn_shares ORDER BY seq DESC LIMIT 1), 0))`).Scan(&lastSeq); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, retentionSchema); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO pmn_share_retention (ledger, window_work) VALUES ($1, $2::text::numeric)`, l.namespace, window); err != nil {
			return err
		}
		if calibration != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO pmn_testnet_window_calibration (sample_start, sample_end, share_count) VALUES ($1, $2, $3)`,
				calibration.Start, calibration.End, calibration.ShareCount); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `SELECT pmn_prepare_share_day(day) FROM (
			SELECT DISTINCT (received_at AT TIME ZONE 'UTC')::date AS day FROM pmn_shares_legacy) AS historical;
			SELECT pmn_prepare_share_days();
			INSERT INTO pmn_shares SELECT * FROM pmn_shares_legacy;
			DROP TABLE pmn_shares_legacy;
			ALTER TABLE pmn_shares ALTER COLUMN seq ADD GENERATED ALWAYS AS IDENTITY;
			ANALYZE pmn_shares;`+attachMiningTime); err != nil {
			return err
		}
		if lastSeq > 0 {
			_, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence('pmn_shares', 'seq'), $1)`, lastSeq)
			return err
		}
		return nil
	})
}

func (l *Ledger) measureTestnetWindow(ctx context.Context, tx pgx.Tx, calibration *TestnetWindowCalibration) error {
	err := tx.QueryRow(ctx, `
		WITH bounds AS (
			SELECT max(received_at) - interval '6 hours' AS start_at, max(received_at) AS end_at
			FROM pmn_shares WHERE ledger = $1
			HAVING min(received_at) <= max(received_at) - interval '6 hours'
		)
		SELECT b.start_at, b.end_at, count(*), sum(s.weighted_work)::text
		FROM bounds b JOIN pmn_shares s ON s.ledger = $1 AND s.received_at > b.start_at AND s.received_at <= b.end_at
		GROUP BY b.start_at, b.end_at`, l.namespace).Scan(&calibration.Start, &calibration.End, &calibration.ShareCount, &calibration.WindowWork)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCalibrationHistory
	}
	if err == nil && len(calibration.WindowWork) > 81 {
		return errors.New("the calibrated PPLNS window exceeds the range supported by the ledger")
	}
	return err
}

func (l *Ledger) readTestnetCalibration(ctx context.Context, tx pgx.Tx, calibration *TestnetWindowCalibration) error {
	var recorded bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('pmn_testnet_window_calibration') IS NOT NULL`).Scan(&recorded); err != nil {
		return err
	}
	if recorded {
		err := tx.QueryRow(ctx, `SELECT c.sample_start, c.sample_end, c.share_count, r.window_work::text
			FROM pmn_testnet_window_calibration c JOIN pmn_share_retention r USING (singleton) WHERE r.ledger = $1`,
			l.namespace).Scan(&calibration.Start, &calibration.End, &calibration.ShareCount, &calibration.WindowWork)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return errors.New("this ledger already has a fixed PPLNS window without a six-hour calibration")
}

type ShareRetentionRun struct {
	Retired []string `json:"retired_utc_days"`
	Oldest  string   `json:"oldest_utc_day,omitempty"`
	Result  string   `json:"result"`
}

// MaintainShareRetention prepares seven days ahead and retires at most seven
// old partitions per run, each in its own transaction.
func (l *Ledger) MaintainShareRetention(ctx context.Context, dryRun bool) (ShareRetentionRun, error) {
	run := ShareRetentionRun{Retired: []string{}}
	if !l.retention {
		return run, errors.New("share retention has not been initialized")
	}
	if !dryRun {
		if _, err := l.db.Exec(ctx, `SELECT pmn_prepare_share_days()`); err != nil {
			return run, err
		}
	}
	for range 7 {
		var day pgtype.Date
		err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT day, result FROM pmn_retire_share_day($1)`, dryRun).Scan(&day, &run.Result)
		})
		if err != nil {
			return run, err
		}
		run.Oldest = ""
		if day.Valid {
			run.Oldest = day.Time.Format(time.DateOnly)
		}
		if run.Result != "retired" {
			return run, nil
		}
		run.Retired = append(run.Retired, run.Oldest)
	}
	run.Result = "batch-limit"
	run.Oldest = ""
	return run, nil
}

// OldestShareDay reports the oldest partition for the disk monitor.
func (l *Ledger) OldestShareDay(ctx context.Context) (time.Time, error) {
	if !l.retention {
		return time.Time{}, nil
	}
	var day pgtype.Date
	err := l.db.QueryRow(ctx, `SELECT min(day) FROM pmn_share_partitions`).Scan(&day)
	return day.Time, err
}

// FinalizeBlockAccounting records that all reward outputs have been handled,
// or that the block is orphaned. The block hash and credit entries remain.
func (l *Ledger) FinalizeBlockAccounting(ctx context.Context, block [32]byte, outcome string) error {
	if !l.retention || (outcome != "credited" && outcome != "orphaned") {
		return errors.New("block finalization requires share retention and a credited or orphaned outcome")
	}
	return pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `UPDATE pmn_block_candidates c SET accounting_resolution = $3, block_data = NULL
			WHERE c.ledger = $1 AND c.hash = $2 AND c.status IN ('accepted', 'known')
			AND (c.accounting_resolution IS NULL OR c.accounting_resolution = $3)
			AND ($3 = 'credited') = EXISTS (SELECT FROM pmn_confirmed_rewards r WHERE r.ledger = c.ledger AND r.anchor = c.share_seq)`,
			l.namespace, block[:], outcome)
		if err == nil && result.RowsAffected() == 0 {
			return fmt.Errorf("candidate is unavailable or its credits do not match outcome %q", outcome)
		}
		return err
	})
}
