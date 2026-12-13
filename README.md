# PMN Pool

PMN Pool is an open-source Keryx (KRX) mining pool based on Keryx Stratum Bridge v1.0.0. It combines tier-weighted pay-per-last-N-shares (PPLNS) accounting with durable PostgreSQL storage, per-wallet mining time, and offline-signed reserve transfers. Miners identify themselves by their KRX payout addresses. Blocks pay to the pool address, and PostgreSQL commits each verified share before PMN acknowledges it. [Upstream bridge](https://github.com/Keryx-Labs/keryx-stratum-bridge/tree/v1.0.0)

[Pre-testnet review](docs/pre-testnet-review.md) · [Hourly payouts and PostgreSQL for 1,024 miners](docs/payments-and-postgresql.md) · [DNS setup](docs/dns-parmeton-network.md) · [Hardened single-server deployment](docs/single-server.md)

## Project status

**Pre-testnet.** Local tests cover accounting and transfer recovery. A live testnet pilot with real rigs and testnet transactions is the next milestone.

- Stratum login accepts a `keryx:…` or `keryxtest:…` payout address with an optional worker suffix such as `.rig01`.
- The share ledger records difficulty, verified PoM tier, weighted work, proof identity and the block hash for candidates. Ordinary share writes use batches of up to 32 and an in-memory queue of 1,024 entries.
- Candidate blocks are queued durably in PostgreSQL. PMN retries interrupted submissions and records node responses for subsequent reward reconciliation.
- PPLNS previews use a weighted work window and deterministic rounding in sompi. The testnet window can be calibrated from six hours of recorded work. Raw share retention starts at 72 hours and protects shares needed for accounting.
- An operator supplies confirmed mining outputs. PMN credits 90% through PPLNS and allocates 10% to the jackpot up to 1,000,000 KRX. Further contributions go to the burn queue until the draw is recorded. PMN records each offline-signed transfer before broadcast. [Lottery wallet funding](docs/payments-and-postgresql.md#lottery-wallet-funding)
- Verified shares build a permanent mining-time balance by payout wallet. Raw share retention can expire share history while the accumulated time remains available. [Mining time](docs/payments-and-postgresql.md#mining-time)
- The public launch requires real H18 rig testing, automated reward and reorg reconciliation, miner payout signing and broadcast, and a public dashboard.

The operator verifies the source, finality and gross amount of mining rewards before crediting them. Escrow reconciliation and attribution of inference rewards to individual workers are separate accounting tasks. [Keryx pool accounting](https://keryx-labs.com/whitepaper#pool-accounting)

## Run a local testnet pilot

1. Prepare an H18-compatible Keryx testnet node, the project verifier and a PostgreSQL database with `fsync` enabled. Use Go 1.26.12 and a C compiler to build PMN. The local development process needs permission to create the ledger schema.
2. Copy `cmd/keryxbridge/config.yaml` to `cmd/keryxbridge/config.local.yaml`. Set `network: testnet`, `public_pool: true`, a loopback testnet RPC endpoint and `pool_share_difficulty: 0.001`. Bind Stratum to `127.0.0.1:5555` for the first run. Set a dedicated `keryxtest:…` pool address, its escrow key and delegation certificate, and the path to `verifier_binary`. The private bridge guide below describes the delegation.
3. Set `PMN_DATABASE_URL` in the process environment. Provide a TLS certificate and key for a non-loopback Stratum listener. Give each rig a distinct private random token of at least 32 characters via `--pool-password` so it can resume its audits after reconnecting.

```sh
go build -o bin/pmn ./cmd/keryxbridge
go build -o bin/pmn-payments ./cmd/pmn-payments
cargo build --manifest-path verifier/Cargo.toml --release --locked
install -m 755 verifier/target/release/keryx-bridge-verifier bin/keryx-bridge-verifier
./bin/pmn -config cmd/keryxbridge/config.local.yaml
```

On a rig on the same host, use a valid testnet payout address and select the model for its GPU.

```sh
keryx-miner --testnet -a "${KRX_TEST_ADDRESS}.rig01" -s stratum+tcp://127.0.0.1:5555
```

## Preview a PPLNS distribution

Use a `pmn_shares.seq` value from the correct network and pool as `anchor`, the newest share in the window. Set `window_work` to the amount of weighted work to include and `reward_sompi` to the net amount to distribute. This example previews a distribution of 1 KRX on the local interface configured by `health_check_port`.

```sh
curl -fsS 'http://127.0.0.1:2115/pmn/pplns?anchor=42&window_work=5000000000000&reward_sompi=100000000'
```

Run `go test ./...` for the Go tests. Set `PMN_TEST_DATABASE_URL` to a test database to also cover durable writes, duplicate detection across wallets, PPLNS accounting, reward replay, mining time, lottery transfer recovery and retention.

## Keryx bridge private mode

![Bridge dashboard](docs/dashboard.png)

Connects your Keryx rigs to your own node over Stratum. The bridge mines to one payout address, serves the private inference requests sent to its escrow key through your rigs, and answers their audits.

- One node connection for all your rigs; each rig logs in with its own token.
- Inference: each request goes to one rig as soon as it is seen; answers and audit openings are checked with the official consensus code before they are signed and published.
- Escrow: the escrow outputs of the bridge's blocks are tracked and claimed to the payout address once their lock expires (batches of up to 87 outputs, 0.3 KRX fee per batch).
- Terminal dashboard with hashrate, network hashrate, workers, strikes, escrow and request timing.

Supports the H18 network (eight tiers, decision requests). Works with the official miner (v0.6.3 or later).

## Build

Requirements: Go 1.26.12+, a C compiler, Rust 1.96.1+. On Windows, MinGW GCC on `PATH`.

```sh
./make_release.sh        # Linux
./build.ps1              # Windows
```

This writes `bin/keryxbridge`, `bin/keryx-bridge-verifier` and `bin/SHA256SUMS`.

## Set up

Everything below happens in `cmd/keryxbridge/`. Paths in `config.yaml` are relative to that file.

**1. Escrow key and delegation.** The bridge signs with an escrow key delegated by your payout address. Use the escrow key and certificate your miner already uses for that address, or create a dedicated one:

```sh
mkdir -p secrets state && chmod 700 secrets
openssl rand -hex 32 > secrets/escrow.key && chmod 600 secrets/escrow.key
(cd ../../verifier && cargo run --release --example escrow_pubkey -- ../cmd/keryxbridge/secrets/escrow.key)
```

Then sign the delegation in `keryx-cli`, with the wallet that holds the payout address:

```
delegate-escrow <escrow_pubkey> <payout_address>
```

**2. Worker tokens.** One token per rig:

```sh
openssl rand -hex 32 > secrets/rig01.token && chmod 600 secrets/rig01.token
echo "{\"rig01\":\"$(tr -d '\n' < secrets/rig01.token | sha256sum | cut -d' ' -f1)\"}" > secrets/worker-tokens.json
```

**3. Configuration.** In `config.yaml`:

| Key | Value |
|---|---|
| `network` | `mainnet` or `testnet` |
| `keryxd_address` | your node's gRPC, on loopback (`127.0.0.1:22110` on mainnet) |
| `payout_address` | the address that receives the blocks |
| `escrow_key_file` | the escrow key file |
| `escrow_cert` | the certificate from `delegate-escrow` |
| `worker_auth_file` | `secrets/worker-tokens.json` |
| `stratum_port` | where rigs connect; outside loopback, set `tls_cert_file` and `tls_key_file` |
| `mine_when_not_synced` | `true` only on a test network whose node reports itself unsynced |
| `disable_tui` | `true` for plain logs instead of the dashboard |
| `escrow_backfill_daa` | optional: also look for escrow outputs in chain blocks down to this DAA (e.g. blocks mined before this version) |

The bridge checks the address, the key and the certificate at startup and refuses to start if they do not match.

## Run

```sh
../../bin/keryxbridge -config config.yaml
```

On each rig:

```sh
./keryx-miner --mining-address <payout_address>.rig01 --pool-password <rig01 token> -s stratum+tcp://<bridge_host>:5555
```

Add your tier flag as usual (`--light`, `--high`, …). Use `stratum+ssl://` when the bridge listens with TLS; see [docs/stratum-tls.md](docs/stratum-tls.md).

Do not mine the same payout address in solo while the bridge runs: both would use the same escrow key and share the same strike history.

## Monitor

- **Dashboard**: shown when the bridge runs in a terminal. `-tui=false` prints the plain worker table instead.
- **`bridge.log`** (with `log_to_file: true`): full JSON log, including when each request was seen, sent and answered, and each audit step.
- **Health endpoints** on `health_check_port` (loopback):
  - `GET /readyz`: 200 when the node, verifier and service are ready
  - `GET /bridge/strikes`: strikes, pending burns and suspension of the payout identity
  - `GET /bridge/service`: requests, audits and unpublished transactions
  - `GET /bridge/pubkey`: escrow public key and service identity
- **Prometheus** on `prom_port`.

## License

See [LICENSE](LICENSE).
