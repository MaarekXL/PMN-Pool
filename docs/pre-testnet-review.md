# PMN pre-testnet review

This review began on December 12, 2026, from Keryx Stratum Bridge v1.0.0 on the `pmn` branch. The tests used local PostgreSQL, Stratum test sessions and a simulated node in Go. The Go race suite and 17 Rust tests passed during the review. The release verifier also initialized offline with a valid temporary delegation. These runs took place before PMN's public testnet deployment.

## Security and resource limits

| Surface | Current controls | Before public launch |
| --- | --- | --- |
| Stratum and resources | TLS 1.3 for non-loopback listeners, a global connection limit, a PMN default of eight connections per IPv4 address or IPv6 `/64`, and a two-minute idle timeout. Handshake frames are capped at 8 KiB. RPC IDs are bounded and large buffers are released after processing. | Measure connections from shared IPs or proxies. Test certificate renewal and both miner implementations. Set production limits using real verification throughput. |
| Audit identity | Payout addresses identify miners publicly. Audits are tied to session identities. A distinct private random token of at least 32 characters lets a rig resume its audits after reconnecting. Address-only login is available. | Verify audit resumption for each miner with the same token and test a disconnect during an opening. |
| PoM verification and availability | PMN admits at most two concurrent or queued share verifications. It returns a temporary error at saturation, leaving capacity for inference and audit calls. | Measure contention between shares, inference and audits. The shared verifier is a single process, so a slow operation can delay other requests. |
| Share ledger and block candidates | PMN requires PostgreSQL `fsync` and synchronous commits. It stores a share and its candidate block atomically. A dedicated RPC connection submits candidates from PostgreSQL, using recoverable leases and rejecting late results for expired leases. | Measure outage and recovery delays and the rate of stale candidates after recovery. An outage before the database commit can still lose a candidate. Reconcile node acceptance, actual rewards and reorgs before sending payments. |
| Secrets and administration | The simulator, metrics and RPC use local interfaces. Docker examples publish ports on `127.0.0.1`. Grafana disables anonymous access, and PMN removes its database URL from the verifier environment. | Validate service accounts, secret file permissions, certificates, backups and listener bindings on the deployment host. |
| Dependencies | The review used Go `1.26.12` and `golang.org/x/net v0.64.0`. The second `govulncheck` run found no advisories in the Go scope. The verifier lockfile uses `serde_json 1.0.157` to address three advisories. | The second Rust scan reported 20 advisories in 12 transitive dependencies, including two critical advisories in `zip`. Keryx `v1.6.9` pins `candle-core 0.9`, which resolves to `zip 7.4` here. Verify consensus compatibility before updating those dependencies. The local release binary showed no `zip::read` or `zip::stream` symbols in `nm -C`. This check is limited by compiler optimizations. |

[Go vulnerability management](https://go.dev/doc/security/vuln/) · [Go 1.26.12](https://go.dev/doc/devel/release#go1.26.12) · [OSV Scanner](https://github.com/google/osv-scanner) · [Rust advisory for zip](https://osv.dev/vulnerability/RUSTSEC-2026-0369) · [PostgreSQL commit durability](https://www.postgresql.org/docs/17/wal-async-commit.html)

## Local latency

The benchmark used an i5-1335U with 12 logical CPUs and PostgreSQL 17.12 in Docker on the same host, with `fsync=on`. Each concurrency level used 2,000 synthetic writes. A single SQL statement with a transaction lock performed each write and committed synchronously. The final column includes the durable candidate queue.

| Operation | Baseline p95 | Updated p95 |
| --- | ---: | ---: |
| Share write, one client | 5.79 ms | 1.54 ms |
| Share write, eight concurrent clients | 35.61 ms | 8.08 ms |
| Share write, 32 concurrent clients | 136.15 ms | 70.66 ms |
| PPLNS preview of about 1,000 shares, four concurrent requests | 20.94 ms | 9.12 ms |
| PPLNS preview of about 5,000 shares, four concurrent requests | 27.42 ms | 18.04 ms |

TLS 1.3, Stratum subscription and login on loopback took **2.39 ms p50, 3.70 ms p95 and 4.92 ms p99** over 250 sequential connections. Separate tests cover payout address validation and session behavior.

The pilot still needs measurements for real H18 PoM proofs, rig-to-server latency and node response times. A new job currently requests a template for each rig, and the RPC gateway serializes those requests on its connection. Track stale shares, verifier capacity and audit deadlines alongside `pmn_stage_duration_seconds`, `pmn_share_verifier_busy_total` and `pmn_block_candidate_delivery_total`.

### Bounded share batching

The in-memory queue holds metadata for up to **1,024 verified shares**. The writer immediately sends the first available share with others already waiting, up to **32 shares per transaction**. Stratum acknowledges the write after PostgreSQL commits it synchronously. A full queue returns a temporary error. An ordering marker makes the writer commit preceding shares before the candidate. The submitting goroutine retains the candidate payload until PostgreSQL can store it atomically with its share.

The `pmn_share_batch_size` and `pmn_share_queue_full_total` metrics report batch sizes and temporary rejections. An integration test covers share order around a candidate, deduplication across wallets and distribution from the correct anchor.

The local batching benchmark used the same PostgreSQL 17.12 host with `fsync=on`. Each result is the median of three runs of 2,000 synthetic writes at the given concurrency.

| Concurrent clients | Baseline p95 | Batched p95 | Baseline throughput | Batched throughput |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 3.88 ms | 4.07 ms | 405 shares/s | 420 shares/s |
| 8 | 18.03 ms | 10.06 ms | 629 shares/s | 1,560 shares/s |
| 32 | 72.76 ms | 15.30 ms | 535 shares/s | 5,248 shares/s |

At 32 clients, p99 fell from 75.06 to 25.75 ms. The benchmark runs from ledger entry to commit for already verified shares. Field throughput will also depend on PoM verification and inference contention.

## Features and validation

| Feature | Status |
| --- | --- |
| KRX address login and network/checksum validation | Protocol tests cover subscription formats from the official miner and Suprnova. The pilot still needs to exercise the binaries on real GPUs. |
| Share verification and attribution | Go and PostgreSQL integration tests use a simulated verifier. Offline Rust tests cover consensus, delegation, inference and escrow. |
| Share difficulty | Fixed and configurable. The testnet deployment profile starts at `0.001`. Measure PoM capacity before adding VarDiff. |
| Candidate submission | PostgreSQL integration tests cover the durable journal and retry path. The pilot needs to measure real node latency and reconcile acceptance with network state. |
| PPLNS and lottery contribution | Tests cover an anchored weighted window, duplicate and replay handling, exact sompi distribution, six-hour testnet calibration, the 10% mining contribution and hourly reservations. Mainnet window sizing and the payout minimum remain open. |
| Mining time | PostgreSQL tests covered consecutive shares across a month boundary, an offline gap, daily partition retirement, a failed transaction, and replays after restart. |
| Lottery funding, overflow and prize payout | PostgreSQL and a simulated node covered crossing the cap, overflow due across draws, a lost burn acknowledgement, draw booking rollback, prize confirmation rollback and retry, one funded payout per draw and one cycle rollover. The native transaction ID, signature digest and burn address match Keryx references. A forced PostgreSQL crash recovery preserved the staged signed bytes and mining-time total. An isolated official v1.6.9-PoM node previously answered the wallet RPCs. The pilot still needs real testnet transactions. |
| Rewards, escrow and miner payouts | The bridge tracks and claims mature escrow. The operator supplies verified mining outputs. Automatic reward and reorg reconciliation, worker inference credits, and miner payout signing and broadcast remain open. |
| Monitoring and dashboard | Metrics, logs and local health endpoints are available. The site at `pool.parmeton-network.com`, public API, histories and wallet lookup remain to be built. |

Start with a closed testnet pilot using two rigs, two testnet payout addresses and distinct audit tokens. Validate TLS login, shares, audit resumption, candidate submission and the PPLNS split against an observed reward. Stage and confirm a funded transfer to a dedicated testnet lottery wallet. Verify the canonical burn output and a simulated draw settlement workflow with testnet funds before any public payout. A public launch depends on verified funds and payout retries that preserve the transaction ID. [Lottery wallet funding](payments-and-postgresql.md#lottery-wallet-funding)
