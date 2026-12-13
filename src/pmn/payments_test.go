package pmn

import (
	"context"
	"math"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLotteryContributionRoundsDownInSompi(t *testing.T) {
	for _, tc := range []struct{ gross, miners, lottery uint64 }{
		{1, 1, 0},
		{9, 9, 0},
		{10, 9, 1},
		{19, 18, 1},
		{20, 18, 2},
		{99, 90, 9},
		{100, 90, 10},
		{10_000_000_000, 9_000_000_000, 1_000_000_000},
		{math.MaxUint64, 16_602_069_666_338_596_454, 1_844_674_407_370_955_161},
	} {
		miners, lottery := splitMiningReward(tc.gross)
		if miners != tc.miners || lottery != tc.lottery || miners+lottery != tc.gross {
			t.Errorf("gross=%d: miners=%d lottery=%d; want miners=%d lottery=%d", tc.gross, miners, lottery, tc.miners, tc.lottery)
		}
	}
}

func TestLotteryContributionIsAtomicAndAppliedOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ledger, err := Open(ctx, retentionTestDSN(t, ctx), "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	block := [32]byte{2}
	for _, share := range []Share{
		{ProofID: [32]byte{1}, Wallet: "alice", WeightedWork: big.NewInt(1)},
		{ProofID: [32]byte{2}, Wallet: "bob", WeightedWork: big.NewInt(2), CandidateHash: block[:], CandidateData: []byte{2}},
	} {
		if seq, err := ledger.Record(ctx, share); err != nil || seq == 0 {
			t.Fatalf("record fixture: %d %v", seq, err)
		}
	}
	// 100 KRX in sompi. Alice and Bob contribute one and two work units.
	reward := ConfirmedReward{BlockHash: block, TxID: [32]byte{3}, Window: big.NewInt(3), Amount: 10_000_000_000}
	if _, err := ledger.CreditConfirmedMiningReward(ctx, reward); err == nil {
		t.Fatal("credited a candidate before node acceptance")
	}
	candidate, err := ledger.ClaimCandidate(ctx)
	if err != nil || candidate == nil {
		t.Fatalf("candidate: %v %v", candidate, err)
	}
	if accepted, err := ledger.CompleteCandidate(ctx, *candidate, CandidateAccepted); err != nil || !accepted {
		t.Fatalf("candidate acceptance: %t %v", accepted, err)
	}
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_payables ADD CONSTRAINT test_reject_alice CHECK (wallet <> 'alice')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.CreditConfirmedMiningReward(ctx, reward); err == nil {
		t.Fatal("fixture did not force a failure while applying the miner balances")
	}
	var rewards, contributions, credits, payables int
	if err := ledger.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM pmn_confirmed_rewards), (SELECT count(*) FROM pmn_lottery_contributions),
		(SELECT count(*) FROM pmn_reward_credits), (SELECT count(*) FROM pmn_payables)`).Scan(&rewards, &contributions, &credits, &payables); err != nil ||
		rewards != 0 || contributions != 0 || credits != 0 || payables != 0 {
		t.Fatalf("failed credit left accounting rows: %d %d %d %d %v", rewards, contributions, credits, payables, err)
	}
	if _, err := ledger.db.Exec(ctx, `ALTER TABLE pmn_payables DROP CONSTRAINT test_reject_alice`); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan MiningRewardCredit, 6)
	var workers sync.WaitGroup
	for range cap(results) {
		workers.Go(func() {
			<-start
			result, err := ledger.CreditConfirmedMiningReward(ctx, reward)
			if err != nil {
				t.Errorf("credit mining reward: %v", err)
			}
			results <- result
		})
	}
	close(start)
	workers.Wait()
	close(results)
	posted := 0
	for result := range results {
		if result.GrossSompi != "10000000000" || result.LotterySompi != "1000000000" || result.MinersSompi != "9000000000" ||
			result.ReserveSompi != "1000000000" || result.BurnSompi != "0" || result.FeeSompi != "" {
			t.Fatalf("wrong 10%% split: %+v", result)
		}
		if result.Credited {
			posted++
		}
	}
	if posted != 1 {
		t.Fatalf("confirmed output credited %d times", posted)
	}
	if _, err := ledger.db.Exec(ctx, `UPDATE pmn_payables SET payable_at = date_trunc('hour', clock_timestamp(), 'UTC')`); err != nil {
		t.Fatal(err)
	}
	run, err := ledger.PlanHourly(ctx, 1)
	if err != nil || len(run.Items) != 2 || run.Items[0] != (PayoutItem{Wallet: "alice", Amount: 3_000_000_000}) ||
		run.Items[1] != (PayoutItem{Wallet: "bob", Amount: 6_000_000_000}) {
		t.Fatalf("miner payout plan: %+v %v", run, err)
	}
	var storedContribution string
	if err := ledger.db.QueryRow(ctx, `SELECT sum(contribution_sompi)::text, count(*) FROM pmn_lottery_contributions`).Scan(&storedContribution, &contributions); err != nil ||
		contributions != 1 || storedContribution != "1000000000" {
		t.Fatalf("lottery ledger after payout planning: %s (%d entries) %v", storedContribution, contributions, err)
	}
	small := reward
	small.OutputIndex, small.Amount = 1, 9
	if got, err := ledger.CreditConfirmedMiningReward(ctx, small); err != nil || !got.Credited || got.LotterySompi != "0" || got.MinersSompi != "9" {
		t.Fatalf("reward smaller than 10 sompi: %+v %v", got, err)
	}
	small.Amount = 10 // Same net amount, different gross amount and contribution.
	if _, err := ledger.CreditConfirmedMiningReward(ctx, small); err == nil {
		t.Fatal("accepted a replay with a different gross reward")
	}
}

func TestLotterySchemaUpgradePreservesPreviouslyCreditedRewards(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dsn := retentionTestDSN(t, ctx)
	ledger, err := Open(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	block := [32]byte{1}
	seq, err := ledger.Record(ctx, Share{ProofID: block, Wallet: "alice", WeightedWork: big.NewInt(1), CandidateHash: block[:], CandidateData: []byte{1}})
	if err != nil || seq == 0 {
		t.Fatalf("record fixture: %d %v", seq, err)
	}
	if err := ledger.EnableRetention(ctx, big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	oldRewardID := [32]byte{2}
	if _, err := ledger.db.Exec(ctx, `DROP TABLE pmn_lottery_contributions`); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.db.Exec(ctx, `UPDATE pmn_block_candidates SET status = 'accepted' WHERE ledger = $1`, ledger.namespace); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.db.Exec(ctx, `WITH reward AS (
		INSERT INTO pmn_confirmed_rewards (ledger, txid, output_index, anchor, window_work, amount_sompi, payable_at)
		VALUES ($1, $2, 0, $3, 1, 100, clock_timestamp()),
			($1, $2, 1, $3, 1, 99, clock_timestamp()), ($1, $2, 2, $3, 1, 95, clock_timestamp())
		RETURNING ledger, txid, output_index, amount_sompi
	), fee AS (
		INSERT INTO pmn_mining_reward_fees (ledger, txid, output_index, gross_sompi, fee_sompi)
		SELECT ledger, txid, output_index, 100, 1 FROM reward WHERE output_index = 1
	)
	INSERT INTO pmn_reward_credits (ledger, txid, output_index, wallet, amount_sompi)
	SELECT ledger, txid, output_index, 'alice', amount_sompi FROM reward`, ledger.namespace, oldRewardID[:], seq); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.db.Exec(ctx, createMiningRewardAccounting+`
		ALTER TABLE pmn_lottery_contributions ADD CONSTRAINT pmn_lottery_contributions_check
		CHECK (contribution_sompi = div(gross_sompi, 20));`); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.db.Exec(ctx, `
		INSERT INTO pmn_lottery_contributions (ledger, txid, output_index, gross_sompi, contribution_sompi)
		VALUES ($1, $2, 2, 100, 5)`, ledger.namespace, oldRewardID[:]); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(ctx, dsn, "testnet", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	reward := ConfirmedReward{BlockHash: block, TxID: oldRewardID, Amount: 100}
	replay, err := upgraded.CreditConfirmedMiningReward(ctx, reward)
	if err != nil || replay != (MiningRewardCredit{MinersSompi: "100"}) {
		t.Fatalf("legacy replay: %+v %v", replay, err)
	}
	reward.OutputIndex = 1
	replay, err = upgraded.CreditConfirmedMiningReward(ctx, reward)
	if err != nil || replay != (MiningRewardCredit{GrossSompi: "100", FeeSompi: "1", MinersSompi: "99"}) {
		t.Fatalf("previous 1%% fee replay: %+v %v", replay, err)
	}
	reward.OutputIndex = 2
	replay, err = upgraded.CreditConfirmedMiningReward(ctx, reward)
	if err != nil || replay != (MiningRewardCredit{GrossSompi: "100", LotterySompi: "5", MinersSompi: "95"}) {
		t.Fatalf("previous 5%% lottery replay: %+v %v", replay, err)
	}
	var feeRows int
	var contributionRows int
	var minerCredits string
	if err := upgraded.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM pmn_mining_reward_fees),
		(SELECT count(*) FROM pmn_lottery_contributions), (SELECT sum(amount_sompi)::text FROM pmn_reward_credits)`).
		Scan(&feeRows, &contributionRows, &minerCredits); err != nil || feeRows != 1 || contributionRows != 1 || minerCredits != "294" {
		t.Fatalf("migration changed previously credited rewards: %d fees, %d lottery contributions, %s sompi %v", feeRows, contributionRows, minerCredits, err)
	}
	reward.OutputIndex = 3
	if credit, err := upgraded.CreditConfirmedMiningReward(ctx, reward); err != nil || credit != (MiningRewardCredit{
		Credited: true, GrossSompi: "100", LotterySompi: "10", ReserveSompi: "10", BurnSompi: "0", MinersSompi: "90",
	}) {
		t.Fatalf("new credit after upgrade: %+v %v", credit, err)
	}
	if state, err := upgraded.LotteryReserveStatus(ctx); err != nil || state.Allocated != 15 {
		t.Fatalf("expected the old 5%% and the new 10%% contribution in the first reserve: %+v %v", state, err)
	}
}

func TestHourlyPlanWithOverlappingPPLNSWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dsn := retentionTestDSN(t, ctx)
	ledger, err := Open(ctx, dsn, "testnet", "hourly-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()

	for i, wallet := range []string{"wallet-a", "wallet-b", "wallet-c"} {
		id := byte(i + 1)
		share := Share{ProofID: [32]byte{id}, Wallet: wallet, WeightedWork: big.NewInt(10)}
		if i > 0 {
			hash := [32]byte{id}
			share.CandidateHash, share.CandidateData = hash[:], []byte{id}
		}
		if _, err := ledger.Record(ctx, share); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		candidate, err := ledger.ClaimCandidate(ctx)
		if err != nil || candidate == nil {
			t.Fatalf("candidate: %v, %v", candidate, err)
		}
		if accepted, err := ledger.CompleteCandidate(ctx, *candidate, CandidateAccepted); err != nil || !accepted {
			t.Fatalf("candidate acceptance: %v, %v", accepted, err)
		}
	}
	first := ConfirmedReward{BlockHash: [32]byte{2}, TxID: [32]byte{4}, Window: big.NewInt(20), Amount: 105}
	second := ConfirmedReward{BlockHash: [32]byte{3}, TxID: [32]byte{5}, Window: big.NewInt(20), Amount: 105}
	for _, reward := range []ConfirmedReward{first, second} {
		if credited, err := ledger.CreditConfirmedPPLNS(ctx, reward); err != nil || !credited {
			t.Fatalf("credit reward: %v, %v", credited, err)
		}
	}
	if credited, err := ledger.CreditConfirmedPPLNS(ctx, second); err != nil || credited {
		t.Fatalf("a replay changed the credits: %v, %v", credited, err)
	}
	changed := second
	changed.Amount++
	if _, err := ledger.CreditConfirmedPPLNS(ctx, changed); err == nil {
		t.Fatal("an existing reward accepted different accounting parameters")
	}
	// Advance the fixture's balances to their first payable cutoff.
	if _, err := ledger.db.Exec(ctx, `UPDATE pmn_payables SET payable_at = date_trunc('hour', clock_timestamp(), 'UTC') - interval '1 hour' WHERE ledger = $1`, ledger.namespace); err != nil {
		t.Fatal(err)
	}

	runs := make(chan PayoutRun, 8)
	var wg sync.WaitGroup
	for range cap(runs) {
		wg.Go(func() {
			run, err := ledger.PlanHourly(ctx, 60)
			if err != nil {
				t.Errorf("plan hourly: %v", err)
				return
			}
			runs <- run
		})
	}
	wg.Wait()
	close(runs)
	var created int
	for run := range runs {
		if run.Created {
			created++
		}
		if len(run.Items) != 1 || run.Items[0] != (PayoutItem{Wallet: "wallet-b", Amount: 95}) {
			t.Fatalf("overlapping windows did not credit the same share for distinct blocks: %+v", run)
		}
	}
	if created != 1 {
		t.Fatalf("%d workers created the hourly plan", created)
	}
	late := second
	late.OutputIndex = 1
	if credited, err := ledger.CreditConfirmedPPLNS(ctx, late); err != nil || !credited {
		t.Fatalf("late but distinct reward: %v, %v", credited, err)
	}
	again, err := ledger.PlanHourly(ctx, 1)
	if err != nil || again.Created || again.Minimum != 60 || len(again.Items) != 1 || again.Items[0].Amount != 95 {
		t.Fatalf("late credit or new threshold changed a closed plan: %+v, %v", again, err)
	}
	var carried, future string
	var olderBuckets int
	if err := ledger.db.QueryRow(ctx, `SELECT
		COALESCE(sum(amount_sompi) FILTER (WHERE payable_at <= $2), 0)::text,
		COALESCE(sum(amount_sompi) FILTER (WHERE payable_at > $2), 0)::text,
		count(*) FILTER (WHERE payable_at < $2)
		FROM pmn_payables WHERE ledger = $1`, ledger.namespace, again.Cutoff).Scan(&carried, &future, &olderBuckets); err != nil {
		t.Fatal(err)
	}
	if carried != "95" || future != "95" || olderBuckets != 0 {
		t.Fatalf("expected 95 carried below threshold and 95 after the cutoff, got %s, %s and %d older buckets", carried, future, olderBuckets)
	}
}
