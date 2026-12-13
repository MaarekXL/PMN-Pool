package pmn

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const createPayments = `
CREATE TABLE IF NOT EXISTS pmn_confirmed_rewards (
    ledger text NOT NULL,
    txid bytea NOT NULL CHECK (octet_length(txid) = 32),
    output_index bigint NOT NULL CHECK (output_index BETWEEN 0 AND 4294967295),
    anchor bigint NOT NULL REFERENCES pmn_shares(seq),
    window_work numeric(81, 0) NOT NULL CHECK (window_work > 0),
    amount_sompi numeric(20, 0) NOT NULL CHECK (amount_sompi BETWEEN 1 AND 18446744073709551615),
    payable_at timestamptz NOT NULL,
    PRIMARY KEY (ledger, txid, output_index)
);
CREATE TABLE IF NOT EXISTS pmn_reward_credits (
    ledger text NOT NULL,
    txid bytea NOT NULL,
    output_index bigint NOT NULL,
    wallet text NOT NULL,
    amount_sompi numeric(20, 0) NOT NULL CHECK (amount_sompi BETWEEN 1 AND 18446744073709551615),
    PRIMARY KEY (ledger, txid, output_index, wallet),
    FOREIGN KEY (ledger, txid, output_index) REFERENCES pmn_confirmed_rewards(ledger, txid, output_index)
);
CREATE TABLE IF NOT EXISTS pmn_payables (
    ledger text NOT NULL,
    payable_at timestamptz NOT NULL,
    wallet text NOT NULL,
    amount_sompi numeric(30, 0) NOT NULL CHECK (amount_sompi > 0),
    PRIMARY KEY (ledger, payable_at, wallet)
);
CREATE TABLE IF NOT EXISTS pmn_payout_runs (
    ledger text NOT NULL,
    cutoff timestamptz NOT NULL,
    minimum_sompi numeric(20, 0) NOT NULL CHECK (minimum_sompi BETWEEN 1 AND 18446744073709551615),
    PRIMARY KEY (ledger, cutoff)
);
CREATE TABLE IF NOT EXISTS pmn_payout_items (
    ledger text NOT NULL,
    cutoff timestamptz NOT NULL,
    wallet text NOT NULL,
    amount_sompi numeric(20, 0) NOT NULL CHECK (amount_sompi BETWEEN 1 AND 18446744073709551615),
    PRIMARY KEY (ledger, cutoff, wallet),
    FOREIGN KEY (ledger, cutoff) REFERENCES pmn_payout_runs(ledger, cutoff)
);`

const createMiningRewardAccounting = `
CREATE TABLE IF NOT EXISTS pmn_mining_reward_fees (
    ledger text NOT NULL,
    txid bytea NOT NULL,
    output_index bigint NOT NULL,
    gross_sompi numeric(20, 0) NOT NULL CHECK (gross_sompi BETWEEN 1 AND 18446744073709551615),
    fee_sompi numeric(20, 0) NOT NULL CHECK (fee_sompi = div(gross_sompi, 100)),
    PRIMARY KEY (ledger, txid, output_index),
    FOREIGN KEY (ledger, txid, output_index) REFERENCES pmn_confirmed_rewards(ledger, txid, output_index)
);
CREATE TABLE IF NOT EXISTS pmn_lottery_contributions (
    ledger text NOT NULL,
    txid bytea NOT NULL,
    output_index bigint NOT NULL,
    gross_sompi numeric(20, 0) NOT NULL CHECK (gross_sompi BETWEEN 1 AND 18446744073709551615),
    contribution_sompi numeric(20, 0) NOT NULL,
    credited_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (ledger, txid, output_index),
    FOREIGN KEY (ledger, txid, output_index) REFERENCES pmn_confirmed_rewards(ledger, txid, output_index)
);`

// ConfirmedReward identifies a mining output whose finality and gross amount
// have been independently confirmed by the caller. A nil Window uses the fixed
// window of a retained ledger.
type ConfirmedReward struct {
	BlockHash   [32]byte
	TxID        [32]byte
	OutputIndex uint32
	Window      *big.Int
	Amount      uint64
}

type MiningRewardCredit struct {
	Credited     bool   `json:"credited"`
	GrossSompi   string `json:"gross_mining_sompi,omitempty"`
	FeeSompi     string `json:"pool_fee_sompi,omitempty"`
	LotterySompi string `json:"lottery_sompi,omitempty"`
	ReserveSompi string `json:"reserve_sompi,omitempty"`
	BurnSompi    string `json:"burn_sompi,omitempty"`
	MinersSompi  string `json:"miners_sompi"`
}

func splitMiningReward(gross uint64) (miners, lottery uint64) {
	// Integer division rounds the 10% contribution down without overflow.
	lottery = gross / 10
	return gross - lottery, lottery
}

type PayoutRun struct {
	Cutoff  time.Time    `json:"cutoff_utc"`
	Created bool         `json:"created"`
	Minimum uint64       `json:"minimum_sompi,string"`
	Items   []PayoutItem `json:"reserved"`
}

type PayoutItem struct {
	Wallet string `json:"wallet"`
	Amount uint64 `json:"amount_sompi,string"`
}

// Accounting uses its own lock. The Stratum writer can keep committing shares
// while a reward is posted or a payout plan is closed.
func (l *Ledger) lockAccounting(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0)), set_config('synchronous_commit', 'on', true)`, "PMN accounting/"+l.namespace)
	return err
}

// CreditConfirmedPPLNS records a confirmed mining output once and reports
// whether this call added a credit.
func (l *Ledger) CreditConfirmedPPLNS(ctx context.Context, reward ConfirmedReward) (bool, error) {
	credit, err := l.CreditConfirmedMiningReward(ctx, reward)
	return credit.Credited, err
}

// CreditConfirmedMiningReward records the lottery contribution and credits the PPLNS
// window in one transaction. Neighbouring block windows may overlap.
func (l *Ledger) CreditConfirmedMiningReward(ctx context.Context, reward ConfirmedReward) (MiningRewardCredit, error) {
	var result MiningRewardCredit
	if reward.Window == nil && l.retention {
		var configured string
		if err := l.db.QueryRow(ctx, `SELECT window_work::text FROM pmn_share_retention WHERE ledger = $1`, l.namespace).Scan(&configured); err != nil {
			return result, err
		}
		reward.Window, _ = new(big.Int).SetString(configured, 10)
	}
	if reward.Window == nil || reward.Window.Sign() <= 0 || reward.Window.BitLen() > 270 || reward.Amount == 0 {
		return result, errors.New("a positive work window and gross mining reward are required")
	}
	window := reward.Window.String()
	if len(window) > 81 {
		return result, errors.New("reward window exceeds the ledger range")
	}
	var anchor int64
	if err := l.db.QueryRow(ctx, `
		SELECT share_seq FROM pmn_block_candidates
		WHERE ledger = $1 AND hash = $2 AND status IN ('accepted', 'known')`,
		l.namespace, reward.BlockHash[:]).Scan(&anchor); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, errors.New("reward has no accepted or known PMN candidate")
		}
		return result, err
	}
	gross := strconv.FormatUint(reward.Amount, 10)
	previous, err := l.checkReward(ctx, l.db, reward, anchor, window, gross)
	if err != nil {
		return result, err
	}
	if previous != nil {
		return *previous, nil
	}
	if l.retention {
		var configured, resolution string
		if err := l.db.QueryRow(ctx, `SELECT r.window_work::text, coalesce(c.accounting_resolution, '')
			FROM pmn_share_retention r JOIN pmn_block_candidates c ON c.ledger = r.ledger
			WHERE r.ledger = $1 AND c.hash = $2`, l.namespace, reward.BlockHash[:]).Scan(&configured, &resolution); err != nil {
			return result, err
		}
		if configured != window || resolution != "" {
			return result, errors.New("credit requires the configured PPLNS window and an open candidate")
		}
	}
	miners, lottery := splitMiningReward(reward.Amount)
	preview, err := l.Preview(ctx, anchor, reward.Window, miners)
	if err != nil {
		return result, err
	}
	wallets := make([]string, 0, len(preview.Credits))
	amounts := make([]string, 0, len(preview.Credits))
	for _, credit := range preview.Credits {
		if credit.Amount > 0 {
			wallets = append(wallets, credit.Wallet)
			amounts = append(amounts, strconv.FormatUint(credit.Amount, 10))
		}
	}
	err = pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		previous, err := l.checkReward(ctx, tx, reward, anchor, window, gross)
		if err != nil {
			return err
		}
		if previous != nil {
			result = *previous
			return nil
		}
		if l.retention {
			var open bool
			if err := tx.QueryRow(ctx, `SELECT accounting_resolution IS NULL FROM pmn_block_candidates
				WHERE ledger = $1 AND hash = $2`, l.namespace, reward.BlockHash[:]).Scan(&open); err != nil {
				return err
			}
			if !open {
				return errors.New("candidate accounting was finalized while the reward was calculated")
			}
		}
		cycle, reserve, err := l.allocateLotteryContribution(ctx, tx, lottery)
		if err != nil {
			return err
		}
		minersText, lotteryText := strconv.FormatUint(miners, 10), strconv.FormatUint(lottery, 10)
		reserveText := strconv.FormatUint(reserve, 10)
		_, err = tx.Exec(ctx, `
			WITH reward AS (
				INSERT INTO pmn_confirmed_rewards (ledger, txid, output_index, anchor, window_work, amount_sompi, payable_at)
				VALUES ($1, $2, $3, $4, $5::text::numeric, $6::text::numeric, GREATEST(
					date_trunc('hour', clock_timestamp(), 'UTC'),
					(SELECT max(cutoff) FROM pmn_payout_runs WHERE ledger = $1)
				) + interval '1 hour')
				RETURNING payable_at
			), lottery AS (
				INSERT INTO pmn_lottery_contributions
					(ledger, txid, output_index, gross_sompi, contribution_sompi, rate_percent, reserve_sompi, lottery_cycle)
				SELECT $1, $2, $3, $9::text::numeric, $10::text::numeric, 10, $11::text::numeric, $12 FROM reward
			), credits AS (
				INSERT INTO pmn_reward_credits (ledger, txid, output_index, wallet, amount_sompi)
				SELECT $1, $2, $3, c.wallet, c.amount::numeric
				FROM unnest($7::text[], $8::text[]) AS c(wallet, amount) CROSS JOIN reward
				RETURNING wallet, amount_sompi
			)
			INSERT INTO pmn_payables (ledger, payable_at, wallet, amount_sompi)
			SELECT $1, reward.payable_at, credits.wallet, credits.amount_sompi FROM credits CROSS JOIN reward
			ON CONFLICT (ledger, payable_at, wallet) DO UPDATE
			SET amount_sompi = pmn_payables.amount_sompi + excluded.amount_sompi`,
			l.namespace, reward.TxID[:], int64(reward.OutputIndex), anchor, window, minersText, wallets, amounts, gross, lotteryText, reserveText, cycle)
		if err != nil {
			return err
		}
		result = MiningRewardCredit{Credited: true, GrossSompi: gross, LotterySompi: lotteryText, MinersSompi: minersText,
			ReserveSompi: reserveText, BurnSompi: strconv.FormatUint(lottery-reserve, 10)}
		return nil
	})
	if err != nil {
		return MiningRewardCredit{}, err
	}
	return result, nil
}

func (l *Ledger) checkReward(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, reward ConfirmedReward, anchor int64, window, gross string) (*MiningRewardCredit, error) {
	var previousAnchor int64
	var previousWindow string
	var previous MiningRewardCredit
	err := db.QueryRow(ctx, `SELECT r.anchor, r.window_work::text, r.amount_sompi::text,
			coalesce(l.gross_sompi::text, f.gross_sompi::text, ''), coalesce(f.fee_sompi::text, ''),
			coalesce(l.contribution_sompi::text, ''), coalesce(l.reserve_sompi::text, ''),
			coalesce((l.contribution_sompi - l.reserve_sompi)::text, '')
		FROM pmn_confirmed_rewards r
		LEFT JOIN pmn_mining_reward_fees f USING (ledger, txid, output_index)
		LEFT JOIN pmn_lottery_contributions l USING (ledger, txid, output_index)
		WHERE r.ledger = $1 AND r.txid = $2 AND r.output_index = $3`, l.namespace, reward.TxID[:], int64(reward.OutputIndex)).
		Scan(&previousAnchor, &previousWindow, &previous.MinersSompi, &previous.GrossSompi, &previous.FeeSompi, &previous.LotterySompi, &previous.ReserveSompi, &previous.BurnSompi)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	previousAmount := previous.GrossSompi
	if previousAmount == "" {
		// Outputs credited before fees were added only have their net amount.
		previousAmount = previous.MinersSompi
	}
	if previousAnchor != anchor || previousWindow != window || previousAmount != gross {
		return nil, errors.New("this confirmed output already has different accounting parameters")
	}
	return &previous, nil
}

// PlanHourly retrieves or creates the current UTC hour's durable payout plan.
// Reserving a balance here precedes signing and broadcasting transactions.
func (l *Ledger) PlanHourly(ctx context.Context, minimum uint64) (PayoutRun, error) {
	if minimum == 0 {
		return PayoutRun{}, errors.New("a positive payout minimum is required")
	}
	var run PayoutRun
	minText := strconv.FormatUint(minimum, 10)
	err := pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT date_trunc('hour', clock_timestamp(), 'UTC')`).Scan(&run.Cutoff); err != nil {
			return err
		}
		run.Cutoff = run.Cutoff.UTC()
		result, err := tx.Exec(ctx, `INSERT INTO pmn_payout_runs (ledger, cutoff, minimum_sompi)
			VALUES ($1, $2, $3::text::numeric) ON CONFLICT DO NOTHING`, l.namespace, run.Cutoff, minText)
		if err != nil {
			return err
		}
		run.Created = result.RowsAffected() == 1
		if run.Created {
			_, err := tx.Exec(ctx, `
				WITH eligible AS (
					SELECT wallet, sum(amount_sompi) AS amount
					FROM pmn_payables WHERE ledger = $1 AND payable_at <= $2
					GROUP BY wallet HAVING sum(amount_sompi) >= $3::text::numeric
				), reserved AS (
					INSERT INTO pmn_payout_items (ledger, cutoff, wallet, amount_sompi)
					SELECT $1, $2, wallet, amount FROM eligible RETURNING wallet
				)
				DELETE FROM pmn_payables p USING reserved r
				WHERE p.ledger = $1 AND p.payable_at <= $2 AND p.wallet = r.wallet`, l.namespace, run.Cutoff, minText)
			if err != nil {
				return err
			}
			// Roll below-threshold balances forward without accumulating a full
			// history of overdue buckets in the hourly planning query.
			_, err = tx.Exec(ctx, `
				WITH carried AS (
					DELETE FROM pmn_payables WHERE ledger = $1 AND payable_at < $2
					RETURNING wallet, amount_sompi
				)
				INSERT INTO pmn_payables (ledger, payable_at, wallet, amount_sompi)
				SELECT $1, $2, wallet, sum(amount_sompi) FROM carried GROUP BY wallet
				ON CONFLICT (ledger, payable_at, wallet) DO UPDATE
				SET amount_sompi = pmn_payables.amount_sompi + excluded.amount_sompi`, l.namespace, run.Cutoff)
			if err != nil {
				return err
			}
		} else if err := tx.QueryRow(ctx, `SELECT minimum_sompi::text FROM pmn_payout_runs WHERE ledger = $1 AND cutoff = $2`,
			l.namespace, run.Cutoff).Scan(&minText); err != nil {
			return err
		}
		run.Minimum, err = strconv.ParseUint(minText, 10, 64)
		return err
	})
	if err != nil {
		return PayoutRun{}, err
	}
	rows, err := l.db.Query(ctx, `SELECT wallet, amount_sompi::text FROM pmn_payout_items
		WHERE ledger = $1 AND cutoff = $2 ORDER BY wallet`, l.namespace, run.Cutoff)
	if err != nil {
		return PayoutRun{}, err
	}
	defer rows.Close()
	run.Items = []PayoutItem{}
	for rows.Next() {
		var item PayoutItem
		var amount string
		if err := rows.Scan(&item.Wallet, &amount); err != nil {
			return PayoutRun{}, err
		}
		item.Amount, err = strconv.ParseUint(amount, 10, 64)
		if err != nil {
			return PayoutRun{}, err
		}
		run.Items = append(run.Items, item)
	}
	return run, rows.Err()
}

// RunHourly plans the latest closed UTC hour at startup and each following hour.
// A transient database failure is retried using the same persisted cutoff key.
func (l *Ledger) RunHourly(ctx context.Context, minimum uint64, report func(PayoutRun, error)) {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		run, err := l.PlanHourly(attempt, minimum)
		cancel()
		if ctx.Err() != nil {
			return
		}
		report(run, err)
		wait := 15 * time.Second
		if err == nil {
			if until := time.Until(run.Cutoff.Add(time.Hour)); until > 0 {
				wait = until
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}
