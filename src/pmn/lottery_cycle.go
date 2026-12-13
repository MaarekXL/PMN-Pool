package pmn

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const lotteryReserveCap = 1_000_000 * 100_000_000

const createLotteryCycles = `
CREATE TABLE IF NOT EXISTS pmn_lottery_cycles (
    ledger text NOT NULL,
    cycle bigint NOT NULL CHECK (cycle > 0),
    reserve_sompi bigint NOT NULL CHECK (reserve_sompi BETWEEN 0 AND 100000000000000),
    reserve_address text NOT NULL DEFAULT '',
    draw_at timestamptz,
    settled_at timestamptz,
    PRIMARY KEY (ledger, cycle),
    CHECK (settled_at IS NULL OR (draw_at IS NOT NULL AND settled_at >= draw_at))
);
DROP INDEX IF EXISTS pmn_one_open_lottery_cycle;
CREATE UNIQUE INDEX IF NOT EXISTS pmn_one_undrawn_lottery_cycle
    ON pmn_lottery_cycles (ledger) WHERE draw_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS pmn_lottery_draw_schedule
    ON pmn_lottery_cycles (ledger, draw_at) WHERE draw_at IS NOT NULL;

ALTER TABLE pmn_lottery_contributions ADD COLUMN IF NOT EXISTS rate_percent smallint NOT NULL DEFAULT 5;
ALTER TABLE pmn_lottery_contributions ADD COLUMN IF NOT EXISTS reserve_sompi numeric(20,0);
ALTER TABLE pmn_lottery_contributions ADD COLUMN IF NOT EXISTS lottery_cycle bigint;
ALTER TABLE pmn_lottery_contributions DROP CONSTRAINT IF EXISTS pmn_lottery_contributions_check;
ALTER TABLE pmn_lottery_contributions DROP CONSTRAINT IF EXISTS pmn_lottery_contributions_contribution_sompi_check;
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid = 'pmn_lottery_contributions'::regclass
                   AND conname = 'pmn_lottery_contribution_split') THEN
        ALTER TABLE pmn_lottery_contributions ADD CONSTRAINT pmn_lottery_contribution_split CHECK (
            contribution_sompi = div(gross_sompi * rate_percent, 100)
            AND ((rate_percent = 5 AND lottery_cycle IS NULL AND reserve_sompi IS NULL) OR
                 (rate_percent = 10 AND lottery_cycle IS NOT NULL AND lottery_cycle > 0 AND
                  reserve_sompi IS NOT NULL AND reserve_sompi BETWEEN 0 AND contribution_sompi)));
    END IF;
END
$$;
ALTER TABLE pmn_lottery_transfers ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT 'reserve'
    CHECK (kind IN ('reserve', 'burn', 'prize'));
ALTER TABLE pmn_lottery_transfers ADD COLUMN IF NOT EXISTS cycle bigint NOT NULL DEFAULT 1 CHECK (cycle > 0);
ALTER TABLE pmn_lottery_transfers ADD COLUMN IF NOT EXISTS source_address text NOT NULL DEFAULT '';
ALTER TABLE pmn_lottery_transfers DROP CONSTRAINT IF EXISTS pmn_lottery_transfers_ledger_through_contribution_key;
CREATE UNIQUE INDEX IF NOT EXISTS pmn_lottery_transfer_cursor
    ON pmn_lottery_transfers (ledger, kind, through_contribution) WHERE kind <> 'prize';
CREATE UNIQUE INDEX IF NOT EXISTS pmn_one_prize_per_cycle
    ON pmn_lottery_transfers (ledger, cycle) WHERE kind = 'prize';`

type lotteryCycle struct {
	number  int64
	reserve uint64
	address string
}

// Call only while holding the accounting lock. The initial cycle adopts the
// existing 5% contributions and previously planned jackpot wallet.
func (l *Ledger) activeLotteryCycle(ctx context.Context, tx pgx.Tx) (lotteryCycle, error) {
	var cycle lotteryCycle
	err := tx.QueryRow(ctx, `
		SELECT cycle, reserve_sompi, reserve_address FROM pmn_lottery_cycles
		WHERE ledger = $1 AND draw_at IS NULL`, l.namespace).Scan(&cycle.number, &cycle.reserve, &cycle.address)
	if !errors.Is(err, pgx.ErrNoRows) {
		return cycle, err
	}
	var total, firstAddress, lastAddress string
	err = tx.QueryRow(ctx, `
		SELECT (SELECT coalesce(sum(contribution_sompi), 0)::text
			FROM pmn_lottery_contributions WHERE ledger = $1 AND lottery_cycle IS NULL),
			coalesce(min(destination), ''), coalesce(max(destination), '')
		FROM pmn_lottery_transfers WHERE ledger = $1 AND kind = 'reserve' AND cycle = 1`, l.namespace).
		Scan(&total, &firstAddress, &lastAddress)
	if err != nil {
		return cycle, err
	}
	amount, err := parseLotteryAmount(total)
	if err != nil || amount > lotteryReserveCap || firstAddress != lastAddress {
		return cycle, errors.New("reconcile historical lottery contributions and destination addresses before activating the cap")
	}
	cycle = lotteryCycle{number: 1, reserve: amount, address: firstAddress}
	_, err = tx.Exec(ctx, `
		INSERT INTO pmn_lottery_cycles (ledger, cycle, reserve_sompi, reserve_address)
		VALUES ($1, 1, $2, $3)`, l.namespace, int64(amount), firstAddress)
	return cycle, err
}

func (l *Ledger) allocateLotteryContribution(ctx context.Context, tx pgx.Tx, contribution uint64) (int64, uint64, error) {
	cycle, err := l.activeLotteryCycle(ctx, tx)
	if err != nil {
		return 0, 0, err
	}
	reserve := min(contribution, lotteryReserveCap-cycle.reserve)
	if reserve != 0 {
		_, err = tx.Exec(ctx, `
			UPDATE pmn_lottery_cycles SET reserve_sompi = reserve_sompi + $3
			WHERE ledger = $1 AND cycle = $2`, l.namespace, cycle.number, int64(reserve))
	}
	return cycle.number, reserve, err
}

// PlanLotteryPrize records the draw and books the whole jackpot to the given
// winner. Booking the prize and opening the next reserve commit together.
func (l *Ledger) PlanLotteryPrize(ctx context.Context, id uuid.UUID, winner string, drawAt time.Time) (LotteryTransfer, error) {
	if id == uuid.Nil || drawAt.IsZero() {
		return LotteryTransfer{}, errors.New("the transfer UUID and scheduled draw time are required")
	}
	if _, err := lotteryAddressScript(l.network, winner, false); err != nil {
		return LotteryTransfer{}, err
	}
	if winner == lotteryBurnAddress(l.network) {
		return LotteryTransfer{}, errors.New("the prize cannot be sent to the burn address")
	}
	drawAt = drawAt.UTC().Truncate(time.Microsecond)
	var out LotteryTransfer
	err := pgx.BeginTxFunc(ctx, l.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := l.lockAccounting(ctx, tx); err != nil {
			return err
		}
		existing, _, err := l.readLotteryTransfer(ctx, tx, id)
		if err == nil {
			var recorded time.Time
			if existing.Kind != "prize" || existing.Destination != winner {
				return errors.New("transfer UUID is already bound to different terms")
			}
			if err := tx.QueryRow(ctx, `SELECT draw_at FROM pmn_lottery_cycles WHERE ledger = $1 AND cycle = $2`,
				l.namespace, existing.Cycle).Scan(&recorded); err != nil {
				return err
			}
			if !recorded.Equal(drawAt) {
				return errors.New("transfer UUID is already bound to a different draw time")
			}
			out = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		cycle, err := l.activeLotteryCycle(ctx, tx)
		if err != nil {
			return err
		}
		if cycle.reserve != lotteryReserveCap || cycle.address == "" {
			return errors.New("the lottery reserve has not reached the jackpot cap")
		}
		if err := validateLotteryAddresses(l.network, cycle.address, winner); err != nil {
			return err
		}
		var due, newer, pending bool
		var confirmed int64
		err = tx.QueryRow(ctx, `
			SELECT clock_timestamp() >= $3,
			       NOT EXISTS (SELECT FROM pmn_lottery_cycles WHERE ledger = $1 AND draw_at >= $3),
			       EXISTS (SELECT FROM pmn_lottery_transfers WHERE ledger = $1 AND confirmed_at IS NULL),
			       coalesce(sum(amount_sompi) FILTER (WHERE kind = 'reserve' AND cycle = $2 AND confirmed_at IS NOT NULL), 0)::bigint
			FROM pmn_lottery_transfers WHERE ledger = $1`, l.namespace, cycle.number, drawAt).Scan(&due, &newer, &pending, &confirmed)
		if err != nil {
			return err
		}
		if !newer {
			return errors.New("the scheduled draw must be later than all recorded draws")
		}
		if !due || pending || confirmed != lotteryReserveCap {
			return errors.New("prize requires a due draw, a fully confirmed jackpot and no pending transfer")
		}
		if _, err := tx.Exec(ctx, `UPDATE pmn_lottery_cycles SET draw_at = $3 WHERE ledger = $1 AND cycle = $2`,
			l.namespace, cycle.number, drawAt); err != nil {
			return err
		}
		out = LotteryTransfer{
			ID: id.String(), Network: l.network, Pool: l.lotteryPoolAddress(),
			Source: cycle.address, Destination: winner, Amount: lotteryReserveCap, Status: "planned",
			Kind: "prize", Cycle: cycle.number,
		}
		if err := l.insertLotteryTransfer(ctx, tx, out, id, 1); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO pmn_lottery_cycles (ledger, cycle, reserve_sompi, reserve_address)
			VALUES ($1, $2, 0, $3)`, l.namespace, cycle.number+1, cycle.address)
		return err
	})
	return out, err
}

func (l *Ledger) settleLotteryCycle(ctx context.Context, tx pgx.Tx, cycleNumber int64) error {
	tag, err := tx.Exec(ctx, `
		UPDATE pmn_lottery_cycles SET settled_at = coalesce(settled_at, clock_timestamp())
		WHERE ledger = $1 AND cycle = $2 AND draw_at IS NOT NULL`, l.namespace, cycleNumber)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("the prize has no matching recorded draw")
	}
	return nil
}

type LotteryReserveStatus struct {
	Cycle         int64      `json:"cycle"`
	Cap           uint64     `json:"cap_sompi,string"`
	Allocated     uint64     `json:"allocated_sompi,string"`
	Funded        uint64     `json:"confirmed_funding_sompi,string"`
	UnburnedSompi string     `json:"unburned_sompi"`
	Address       string     `json:"reserve_address,omitempty"`
	BurnAddress   string     `json:"burn_address"`
	LastDrawAt    *time.Time `json:"last_draw_at,omitempty"`
}

// LotteryReserveStatus reports allocation and on-chain funding separately.
// The burn backlog includes overflow from earlier draws awaiting confirmation.
func (l *Ledger) LotteryReserveStatus(ctx context.Context) (LotteryReserveStatus, error) {
	out := LotteryReserveStatus{Cap: lotteryReserveCap, BurnAddress: lotteryBurnAddress(l.network)}
	var allocated string
	err := l.db.QueryRow(ctx, `
		WITH active AS (
			SELECT cycle, reserve_sompi, reserve_address FROM pmn_lottery_cycles
			WHERE ledger = $1 AND draw_at IS NULL
		), totals AS (
			SELECT sum(amount_sompi) FILTER (WHERE confirmed_at IS NOT NULL AND kind = 'reserve'
			          AND cycle = coalesce((SELECT cycle FROM active), 1)) AS funded,
			       sum(amount_sompi) FILTER (WHERE confirmed_at IS NOT NULL AND kind = 'burn') AS burned
			FROM pmn_lottery_transfers WHERE ledger = $1
		)
		SELECT coalesce(a.cycle, 1),
		       coalesce(a.reserve_sompi, (SELECT sum(contribution_sompi) FROM pmn_lottery_contributions
		           WHERE ledger = $1 AND lottery_cycle IS NULL), 0)::text,
		       coalesce(t.funded, 0)::bigint, coalesce(a.reserve_address, ''),
		       (SELECT max(draw_at) FROM pmn_lottery_cycles WHERE ledger = $1),
		       (coalesce((SELECT sum(contribution_sompi - reserve_sompi) FROM pmn_lottery_contributions
		           WHERE ledger = $1 AND lottery_cycle IS NOT NULL), 0) - coalesce(t.burned, 0))::text
		FROM totals t LEFT JOIN active a ON true`, l.namespace).
		Scan(&out.Cycle, &allocated, &out.Funded, &out.Address, &out.LastDrawAt, &out.UnburnedSompi)
	if err != nil {
		return LotteryReserveStatus{}, err
	}
	out.Allocated, err = parseLotteryAmount(allocated)
	if err != nil || out.Allocated > out.Cap {
		return LotteryReserveStatus{}, errors.New("historical lottery balance requires reconciliation before the cap can be activated")
	}
	if out.LastDrawAt != nil {
		utc := out.LastDrawAt.UTC()
		out.LastDrawAt = &utc
	}
	return out, nil
}
