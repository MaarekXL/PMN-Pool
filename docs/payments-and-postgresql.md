# PMN hourly payouts and PostgreSQL sizing for 1,024 miners

## Hourly payout rules

The PMN scheduler runs **once per UTC hour** when `payout_minimum_sompi` is positive. A value of `0` disables the in-process scheduler. The single-server profile runs a separate timer. The minimum uses sompi. **1 KRX equals 100,000,000 sompi.** After a restart, the planner resumes at the latest UTC cutoff and includes balances due from earlier hours. A unique payout run per pool and hour prevents duplicate reservations during retries or concurrent starts.

The PPLNS window is anchored to the sequence of the share that produced the candidate block. An eligible share in overlapping windows can contribute to more than one reward. The transaction ID and output index prevent duplicate credits. Shares received after an anchor are available to later windows. [Keryx pool accounting](https://keryx-labs.com/whitepaper#pool-accounting)

The hourly cutoff reads aggregated balances that have become payable. A reward credited at or after the cutoff becomes payable from the next hour. Balances below the minimum are carried forward and consolidated by wallet. Reserving amounts and deducting them from payable balances happen in a single transaction. The accounting lock is independent of share writes.

## Local use

Use `pmn-payments credit-confirmed` after verifying an eligible mining output's source, finality and gross amount. Node acceptance identifies the share that anchors its PPLNS window. Automated reward and reorg verification remain to be implemented. Inference rewards belong to the rig that performed the service and are outside this credit path. Reconciliation of claimed escrow amounts with their originating blocks is a separate task. [Keryx reward and escrow rules](https://keryx-labs.com/whitepaper#pool-accounting)

PMN reserves **10% of each confirmed mining output for the lottery**, rounded down to the nearest sompi, and allocates the entire remainder to miners through PPLNS. The contribution and miner credits commit together once per transaction ID and output index. A 100 KRX output contributes 10 KRX and leaves 90 KRX for miners. `credit-confirmed` reports the contribution, its `reserve_sompi` and `burn_sompi` allocations, and the miner total. Replays preserve earlier 5% lottery credits and any historical 1% pool fee.

A partitioned ledger applies its configured PPLNS window. On testnet, `init-retention` calibrates it from six hours of weighted work. For a ledger without retention configured, pass `-window-work` explicitly. The planner records miner payout reservations in PostgreSQL. Signing, broadcasting and confirming miner payouts remain open. A run with 1,024 recipients may use several transactions depending on node limits and available funds.

```sh
go build -o bin/pmn-payments ./cmd/pmn-payments
./bin/pmn-payments credit-confirmed -network testnet -pool "$POOL_KRX" \
  -block "$BLOCK_HASH" -txid "$REWARD_TXID" -output-index "$REWARD_VOUT" \
  -gross-mining-sompi "$CONFIRMED_GROSS_MINING_SOMPI"
./bin/pmn-payments plan -network testnet -pool "$POOL_KRX" \
  -minimum-sompi "$PAYOUT_MINIMUM_SOMPI"
```

Both commands use `PMN_DATABASE_URL`. `plan` returns the wallets and amounts reserved for the current UTC hour, including an already existing run. `pmn_payout_items` holds those amounts for future transaction delivery.

## Mining time

PMN accumulates time for a payout wallet between distinct accepted shares no more than two minutes apart. The first accepted share after a longer gap starts a new interval. Rigs that share a payout wallet share one clock. PMN commits the checkpoint and time balance in the same PostgreSQL transaction as the share. Duplicate or rolled-back shares add no time.

The balance survives restarts and share partition retirement. The migration starts time tracking with new accepted shares. `lottery-time -network testnet -pool "$POOL_KRX" -wallet "$MINER_KRX"` reports lifetime activity in microseconds and the number of completed 24-hour units. Ticket sales, debiting units for paid tickets and winner selection are separate features.

## Lottery wallet funding

The operator plans and stages lottery funding separately from the hourly miner payout job. The source is the pool's native Schnorr P2PK address. Reserve funding uses a dedicated Schnorr P2PK wallet on the same network. The first funding plan binds that wallet for the cycle. The source wallet covers a fixed 0.3 KRX network fee under the Keryx v1.6.9-PoM relay rules. PMN batches funding and burn outputs from 0.2 KRX to leave room for a change output within the standard storage-mass limit. Each transfer accepts up to 64 funding inputs. The signer checks the resulting storage mass and rejects dust change. [Keryx v1.6.9-PoM mempool policy](https://github.com/Keryx-Labs/keryx-node/blob/feeeaad8313c4947d9e8b72f1b1dd3414532af57/mining/src/mempool/config.rs)

`lottery-reserve` reports the active cycle, allocated amount, confirmed funding, the last recorded draw and the unburned backlog. Each confirmed mining credit fills only the remaining space up to **1,000,000 KRX**. Any excess is booked to the canonical Keryx burn output on the same transaction that credits the miners. While the cycle is full, subsequent credits go entirely to the burn backlog. Once booked, an overflow stays earmarked for burn even across a draw. [Keryx burn address derivation](https://github.com/Keryx-Labs/keryx-node/blob/feeeaad8313c4947d9e8b72f1b1dd3414532af57/consensus/src/processes/coinbase.rs#L236-L244) · [Keryx explorer burn output](https://keryx-labs.com/tx/c4175352d3566b716e9db6ac69af089526e8146299e0305c857cfaafcc694bf0)

1. Select mature, unspent pool outpoints with enough value to cover the contribution, fee and change. Keep them available for this transfer. Verify their transaction IDs, output indexes and amounts against the wallet or node before signing. With `-max-sompi` the planner selects an ordered prefix of contributions up to that amount.
2. Generate and record one UUID for the funding operation before requesting a plan. The UUID returns the same committed plan on retry. Schedule and record the draw timestamp before settlement. Only one transfer per pool can remain open at a time.
3. Review the plan and sign on the offline machine. Confirm both wallet addresses from a trusted source and check the amount. The key file contains the 32-byte source-wallet Schnorr spending key as exactly 64 hexadecimal characters and has owner-only permissions. Transfer the reviewed plan and funding list to the signer, then return the signed file to the server. Keep the key offline.
4. Stage the signed transaction on the PMN server, then send through the local Keryx gRPC endpoint. Staging commits the signed transaction and its ID to PostgreSQL before any RPC can submit it.

Pool funding inputs are a JSON array with integer output indexes and quoted sompi amounts. Substitute real verified outpoints during the testnet pilot.

```json
[
  {
    "txid": "1212121212121212121212121212121212121212121212121212121212121212",
    "index": 3,
    "amount_sompi": "500000000"
  }
]
```

```sh
# PMN server, with PMN_DATABASE_URL set
pmn-payments lottery-plan -network testnet -pool "$POOL_KRX" \
  -address "$LOTTERY_KRX" -id "$TRANSFER_ID" -max-sompi "$LOTTERY_MAX_SOMPI" > plan.json

# Offline signer
pmn-payments lottery-sign -network testnet -pool "$POOL_KRX" \
  -address "$LOTTERY_KRX" -plan-file plan.json -inputs-file pool-inputs.json \
  -key-file /offline/pool-schnorr.hex > signed.json

# PMN server
pmn-payments lottery-stage -network testnet -pool "$POOL_KRX" \
  -id "$TRANSFER_ID" -signed-file signed.json
pmn-payments lottery-send -network testnet -pool "$POOL_KRX" \
  -id "$TRANSFER_ID" -rpc 127.0.0.1:22210
pmn-payments lottery-status -network testnet -pool "$POOL_KRX" -id "$TRANSFER_ID"
```

Use `lottery-burn-plan -network testnet -pool "$POOL_KRX" -id "$TRANSFER_ID"` to reserve a batch of overflow for burn. The destination comes from the network's canonical burn script. Review it against `lottery-reserve` and use the same offline signing and dispatch flow. Small overflow stays due for burn until enough accumulates for a standard transfer.

After the scheduled draw, use `lottery-prize-plan -network testnet -pool "$POOL_KRX" -id "$TRANSFER_ID" -address "$WINNER_KRX" -draw-at "$DRAW_AT_UTC"` with the winner and an RFC3339 draw timestamp. This requires the full reserve to be confirmed on-chain. For offline signing, supply `-source "$LOTTERY_KRX"` and the reserve's key, and select reserve-wallet inputs covering the full prize and the operator-funded fee. The cycle stays capped until the draw is recorded. Booking the prize and opening the next reserve happen in one database transaction. New credits then fund the new cycle while the old prize awaits settlement. A reused or earlier draw timestamp cannot start another prize payment.

Repeat `lottery-send` with the **same UUID** until the status is `confirmed`. A timeout, RPC rejection or interrupted acknowledgement keeps the signed transaction reserved. PMN looks up the exact transfer output before submitting, verifies the source outpoints if it needs to submit, and can resend only the stored transaction. Concurrent attempts can submit the same signed transaction ID. Keryx can accept that transfer only once. If PMN cannot find the transfer output or its funding inputs, the transfer remains held for reconciliation.

Keep the funding and prize outputs unspent until PMN records confirmation. PMN checks the output's amount and script in the node's virtual UTXO set. It waits for at least 6,000 DAA score units on testnet-10 or 432,000 on mainnet before marking it confirmed. The check uses the synchronized local node and the Keryx v1.6.9-PoM network parameters. A later plan picks up additional contributions once the pending transfer is confirmed. [Keryx network parameters](https://github.com/Keryx-Labs/keryx-node/blob/feeeaad8313c4947d9e8b72f1b1dd3414532af57/consensus/core/src/config/params.rs)

Back up the accounting database and its WAL. Preserve each signed file and transfer UUID with the wallet records. When recovering from a backup that may predate a send, reconcile those records against the chain and restore the transfer journal before planning or sending more funds. A normal process restart can resume from the committed journal.

## PostgreSQL profile

The starting profile was tested with 4 GiB reserved for PostgreSQL. It sets 32 server connections, 512 MiB of `shared_buffers`, 8 MiB of `work_mem` per query operation and 2 GiB of `max_wal_size`. Each PMN process uses at most **eight PostgreSQL connections**. Stratum clients connect to PMN and use that shared database pool. Keep `fsync=on` and `synchronous_commit=on` to protect acknowledged writes. [PMN configuration](../deploy/postgresql-1024.conf) · [PostgreSQL connections](https://www.postgresql.org/docs/17/runtime-config-connection.html) · [Memory settings](https://www.postgresql.org/docs/17/runtime-config-resource.html) · [Commit durability](https://www.postgresql.org/docs/17/wal-async-commit.html)

A larger Stratum pilot still needs separate measurements for PoM verification and job dispatch. Size `max_connections` independently of the PostgreSQL pool. The initial deployment profile binds Stratum to loopback while verifying real proof throughput and on-chain payouts.

## Local measurements with 1,024 miners

PostgreSQL 17.12 ran in a container limited to 4 GiB on an i5-1335U using the profile above. Each run started with 100,000 historical shares and simulated 1,024 miners submitting over 20 seconds. An hourly payout run was triggered halfway through. Write latency starts at the ledger call, after PoM verification.

| Rate per miner | Mean throughput | Write p95 | Write p99 | Simulated UTC payout run | Write errors |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 share every 15 s | 68 shares/s | 5.22 ms | 13.63 ms | 177 ms | 0 |
| 1 share every 5 s | 205 shares/s | 5.03 ms | 19.58 ms | 170 ms | 0 |

Each run reserved payments for 1,024 wallets and conserved the simulated reward. The ledger and its indexes used about **502 bytes per share** on that dataset. At a constant rate, that is about **3 GB per day** at one share per 15 seconds and **9 GB per day** at one per five seconds. Budget separately for WAL, backups and reward records. Address length and retention can change these estimates.

The single-server profile uses daily UTC partitions with at least 72 hours of retention. A separate local run started with 300,000 historic shares. At 205 shares/s, all 4,096 simulated submissions succeeded during a test that retired one partition and reserved payments for 1,024 wallets. Write p95 was 21 ms and p99 was 29 ms. After retirement, partitions and indexes used about 511 bytes per share on this sample. [Retention setup](single-server.md#share-retention)

A local testnet HTTP preview covered a calibrated window of 4,428,000 simulated shares. It allocated the full reward among all 1,024 wallets in 8.3 seconds on PostgreSQL 17.

A follow-up synthetic run with permanent mining-time accounting and the 90/10 split modeled 1,024 miners at 205 shares/s. All 4,096 share writes succeeded. Ledger write latency was 7.57 ms p95 and 21.23 ms p99, and the hourly plan conserved the exact 90% miner share. This was one local run with synthetic shares.

A third run at 205 shares/s measured writes during hourly reservation. For the **30 shares submitted during the 148 ms payout run**, p95 was **16.13 ms** and the maximum was **24.44 ms**. All 4,096 submissions succeeded. The latency sample covers that payout run.
