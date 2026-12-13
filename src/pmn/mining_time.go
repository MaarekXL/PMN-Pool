package pmn

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const createMiningTime = `
CREATE TABLE IF NOT EXISTS pmn_mining_time (
    ledger text NOT NULL,
    wallet text NOT NULL,
    last_share_at timestamptz NOT NULL,
    active_micros bigint NOT NULL CHECK (active_micros >= 0),
    PRIMARY KEY (ledger, wallet)
);

CREATE OR REPLACE FUNCTION pmn_record_mining_time() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO pmn_mining_time AS activity (ledger, wallet, last_share_at, active_micros)
    SELECT ledger, wallet, max(received_at), 0
    FROM accepted_shares GROUP BY ledger, wallet ORDER BY ledger, wallet
    ON CONFLICT (ledger, wallet) DO UPDATE SET
        active_micros = activity.active_micros + CASE
            WHEN excluded.last_share_at - activity.last_share_at <= interval '2 minutes'
            THEN (extract(epoch FROM excluded.last_share_at - activity.last_share_at) * 1000000)::bigint
            ELSE 0 END,
        last_share_at = excluded.last_share_at
    WHERE excluded.last_share_at > activity.last_share_at;
    RETURN NULL;
END
$$;
REVOKE ALL ON FUNCTION pmn_record_mining_time() FROM PUBLIC;
` + attachMiningTime

// Attach after the retention migration copies old shares. These shares already
// passed through the old table and must not extend mining time a second time.
const attachMiningTime = `
CREATE OR REPLACE TRIGGER pmn_record_mining_time AFTER INSERT ON pmn_shares
REFERENCING NEW TABLE AS accepted_shares FOR EACH STATEMENT
EXECUTE FUNCTION pmn_record_mining_time();`

type MiningTime struct {
	Wallet               string     `json:"wallet"`
	ActiveMicros         int64      `json:"active_microseconds"`
	Completed24HourUnits int64      `json:"completed_24h_units"`
	LastShareAt          *time.Time `json:"last_accepted_share_utc,omitempty"`
}

// WalletMiningTime reports the permanent mining-time balance derived from
// committed shares. The first share starts a session and gaps over two minutes
// add no time. Multiple rigs for one wallet share the same clock.
func (l *Ledger) WalletMiningTime(ctx context.Context, wallet string) (MiningTime, error) {
	if _, err := lotteryAddressScript(l.network, wallet, false); err != nil {
		return MiningTime{}, err
	}
	out := MiningTime{Wallet: wallet}
	err := l.db.QueryRow(ctx, `
		SELECT active_micros, last_share_at FROM pmn_mining_time
		WHERE ledger = $1 AND wallet = $2`, l.namespace, wallet).Scan(&out.ActiveMicros, &out.LastShareAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return MiningTime{}, err
	}
	utc := out.LastShareAt.UTC()
	out.LastShareAt = &utc
	out.Completed24HourUnits = out.ActiveMicros / (24 * time.Hour).Microseconds()
	return out, nil
}
