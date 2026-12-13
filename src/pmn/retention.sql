CREATE TABLE pmn_share_retention (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    ledger text NOT NULL,
    window_work numeric(81, 0) NOT NULL CHECK (window_work > 0),
    pruned_through bigint NOT NULL DEFAULT 0,
    pruned_before timestamptz NOT NULL DEFAULT '-infinity'
);

CREATE TABLE pmn_testnet_window_calibration (
    singleton boolean PRIMARY KEY DEFAULT true REFERENCES pmn_share_retention(singleton),
    sample_start timestamptz NOT NULL,
    sample_end timestamptz NOT NULL,
    share_count bigint NOT NULL CHECK (share_count > 0),
    CHECK (sample_end - sample_start = interval '6 hours')
);

CREATE TABLE pmn_share_partitions (day date PRIMARY KEY);

-- Historical accounting references sequence numbers even after raw shares are purged.
ALTER TABLE pmn_confirmed_rewards DROP CONSTRAINT pmn_confirmed_rewards_anchor_fkey;
ALTER TABLE pmn_block_candidates DROP CONSTRAINT pmn_block_candidates_share_seq_fkey,
    ALTER COLUMN block_data DROP NOT NULL,
    ADD COLUMN accounting_resolution text CHECK (accounting_resolution IN ('credited', 'orphaned')),
    ADD CHECK (status <> 'pending' OR block_data IS NOT NULL);
CREATE INDEX pmn_candidates_open_accounting ON pmn_block_candidates (ledger, share_seq)
    WHERE status <> 'rejected' AND accounting_resolution IS NULL;
CREATE INDEX pmn_rewards_anchor ON pmn_confirmed_rewards (ledger, anchor);
UPDATE pmn_block_candidates SET block_data = NULL WHERE status = 'rejected';

CREATE FUNCTION pmn_clear_rejected_candidate_data() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    IF NEW.status = 'rejected' THEN
        NEW.block_data := NULL;
    END IF;
    RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION pmn_clear_rejected_candidate_data() FROM PUBLIC;
CREATE TRIGGER pmn_clear_rejected_candidate_data BEFORE UPDATE OF status ON pmn_block_candidates
    FOR EACH ROW EXECUTE FUNCTION pmn_clear_rejected_candidate_data();

ALTER TABLE pmn_shares RENAME TO pmn_shares_legacy;
CREATE TABLE pmn_shares (LIKE pmn_shares_legacy INCLUDING CONSTRAINTS,
    PRIMARY KEY (received_at, seq)) PARTITION BY RANGE (received_at);
ALTER TABLE pmn_shares ALTER COLUMN received_at SET DEFAULT clock_timestamp();
CREATE INDEX pmn_partitioned_shares_order ON pmn_shares (ledger, seq DESC);
CREATE INDEX pmn_partitioned_shares_proof ON pmn_shares (ledger, proof_id);

CREATE FUNCTION pmn_prepare_share_day(partition_day date) RETURNS void
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO pmn_share_partitions (day) VALUES (partition_day) ON CONFLICT DO NOTHING;
    IF FOUND THEN
        EXECUTE format('CREATE TABLE %I PARTITION OF pmn_shares FOR VALUES FROM (%L) TO (%L)',
            'pmn_shares_' || to_char(partition_day, 'YYYYMMDD'),
            partition_day::timestamp AT TIME ZONE 'UTC', (partition_day + 1)::timestamp AT TIME ZONE 'UTC');
    END IF;
END
$$;
REVOKE ALL ON FUNCTION pmn_prepare_share_day(date) FROM PUBLIC;

CREATE FUNCTION pmn_prepare_share_days() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    today date := (clock_timestamp() AT TIME ZONE 'UTC')::date;
    day_offset integer;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('PMN share retention', 0));
    PERFORM set_config('lock_timeout', '250ms', true);
    FOR day_offset IN 0..7 LOOP
        PERFORM pmn_prepare_share_day(today + day_offset);
    END LOOP;
END
$$;
REVOKE ALL ON FUNCTION pmn_prepare_share_days() FROM PUBLIC;

-- Retire only the oldest closed partition. A protected partition also protects
-- the remaining suffix, which keeps historical PPLNS scans contiguous by sequence.
CREATE FUNCTION pmn_retire_share_day(dry_run boolean)
RETURNS TABLE (day date, result text)
LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    oldest date;
    partition_name text;
    pool text;
    wanted numeric;
    removed_through bigint;
    candidate_anchor bigint;
    last_in_day bigint;
    rechecked bigint;
    upper_seq bigint;
    entry record;
    previous_seq bigint;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('PMN share retention', 0));
    PERFORM set_config('lock_timeout', '250ms', true);
    PERFORM set_config('synchronous_commit', 'on', true);
    SELECT min(p.day) INTO oldest FROM pmn_share_partitions p;
    IF oldest IS NULL OR (oldest + 1)::timestamp AT TIME ZONE 'UTC' > clock_timestamp() - interval '72 hours' THEN
        RETURN QUERY SELECT oldest, 'within-retention'::text;
        RETURN;
    END IF;

    SELECT s.ledger, s.window_work, s.pruned_through INTO STRICT pool, wanted, removed_through FROM pmn_share_retention s;
    partition_name := 'pmn_shares_' || to_char(oldest, 'YYYYMMDD');
    EXECUTE format('SELECT seq FROM %I WHERE ledger = $1 ORDER BY seq DESC LIMIT 1', partition_name)
        INTO last_in_day USING pool;
    IF last_in_day IS NOT NULL THEN
        SELECT share_seq INTO candidate_anchor FROM pmn_block_candidates
            WHERE ledger = pool AND status <> 'rejected' AND accounting_resolution IS NULL ORDER BY share_seq LIMIT 1;

        -- Every later anchor has at least as much work above the proposed purge
        -- boundary. Stop scanning as soon as the oldest protected window is full.
        upper_seq := coalesce(candidate_anchor, 9223372036854775807);
        WHILE wanted > 0 LOOP
            previous_seq := upper_seq;
            FOR entry IN SELECT seq, weighted_work FROM pmn_shares
                WHERE ledger = pool AND seq > greatest(last_in_day, removed_through) AND seq <= upper_seq
                ORDER BY seq DESC LIMIT 512
            LOOP
                wanted := wanted - entry.weighted_work;
                upper_seq := entry.seq - 1;
                EXIT WHEN wanted <= 0;
            END LOOP;
            EXIT WHEN upper_seq = previous_seq;
        END LOOP;
        IF wanted > 0 THEN
            RETURN QUERY SELECT oldest, 'protected-window'::text;
            RETURN;
        END IF;
    END IF;

    IF dry_run THEN
        RETURN QUERY SELECT oldest, 'eligible'::text;
        RETURN;
    END IF;
    -- Take the strong lock only for the metadata change. Recheck the partition
    -- after locking in case a write reached this day while the clock was adjusted.
    LOCK TABLE ONLY pmn_shares IN ACCESS EXCLUSIVE MODE;
    EXECUTE format('SELECT seq FROM %I WHERE ledger = $1 ORDER BY seq DESC LIMIT 1', partition_name)
        INTO rechecked USING pool;
    IF rechecked IS DISTINCT FROM last_in_day THEN
        RAISE EXCEPTION 'shares arrived in the partition during its retention check';
    END IF;
    EXECUTE format('DROP TABLE %I', partition_name);
    DELETE FROM pmn_share_partitions p WHERE p.day = oldest;
    UPDATE pmn_share_retention SET
        pruned_through = greatest(pruned_through, last_in_day),
        pruned_before = greatest(pruned_before, (oldest + 1)::timestamp AT TIME ZONE 'UTC');
    RETURN QUERY SELECT oldest, 'retired'::text;
END
$$;
REVOKE ALL ON FUNCTION pmn_retire_share_day(boolean) FROM PUBLIC;
