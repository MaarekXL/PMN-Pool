\set ON_ERROR_STOP on
BEGIN;
DO $$
BEGIN
    IF current_database() <> 'pmn' THEN
        RAISE EXCEPTION 'Run this profile in the dedicated pmn database';
    END IF;
    IF NOT EXISTS (SELECT FROM pg_namespace WHERE nspname = 'pmn' AND nspowner = 'pmn_schema'::regrole) THEN
        RAISE EXCEPTION 'The pmn schema must be owned by pmn_schema';
    END IF;
END
$$;
REVOKE ALL ON ALL TABLES IN SCHEMA pmn FROM PUBLIC, pmn_runtime, pmn_planner, pmn_operator, pmn_retention;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA pmn FROM PUBLIC, pmn_runtime, pmn_planner, pmn_operator, pmn_retention;

GRANT SELECT, INSERT ON pmn.pmn_shares, pmn.pmn_block_candidates TO pmn_runtime;
GRANT UPDATE (status, attempts, next_attempt) ON pmn.pmn_block_candidates TO pmn_runtime;
GRANT USAGE ON SEQUENCE pmn.pmn_shares_seq_seq TO pmn_runtime;

GRANT SELECT, INSERT ON pmn.pmn_payout_runs, pmn.pmn_payout_items TO pmn_planner;
GRANT SELECT, INSERT, DELETE ON pmn.pmn_payables TO pmn_planner;
GRANT UPDATE (amount_sompi) ON pmn.pmn_payables TO pmn_planner;

GRANT SELECT ON pmn.pmn_shares, pmn.pmn_block_candidates, pmn.pmn_payout_runs TO pmn_operator;
GRANT SELECT ON pmn.pmn_mining_reward_fees, pmn.pmn_mining_time TO pmn_operator;
GRANT SELECT, INSERT ON pmn.pmn_confirmed_rewards, pmn.pmn_reward_credits, pmn.pmn_lottery_contributions TO pmn_operator;
GRANT SELECT, INSERT ON pmn.pmn_payables TO pmn_operator;
GRANT SELECT, INSERT ON pmn.pmn_lottery_transfers, pmn.pmn_lottery_cycles TO pmn_operator;
GRANT UPDATE (reserve_sompi, reserve_address, draw_at, settled_at) ON pmn.pmn_lottery_cycles TO pmn_operator;
GRANT UPDATE (signed_transfer, txid, submitted_at, confirmed_at) ON pmn.pmn_lottery_transfers TO pmn_operator;
GRANT UPDATE (amount_sompi) ON pmn.pmn_payables TO pmn_operator;

DO $$
BEGIN
    IF to_regclass('pmn.pmn_share_retention') IS NOT NULL THEN
        GRANT SELECT (ledger) ON pmn.pmn_share_retention TO pmn_planner, pmn_retention;
        GRANT SELECT ON pmn.pmn_share_retention TO pmn_runtime, pmn_operator;
        GRANT SELECT ON pmn.pmn_share_partitions TO pmn_runtime;
        GRANT EXECUTE ON FUNCTION pmn.pmn_prepare_share_days(), pmn.pmn_retire_share_day(boolean) TO pmn_retention;
        GRANT UPDATE (accounting_resolution, block_data) ON pmn.pmn_block_candidates TO pmn_operator;
    END IF;
END
$$;
COMMIT;
