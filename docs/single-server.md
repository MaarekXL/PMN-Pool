# PMN hardened single-server deployment

The Keryx node, PMN bridge and PostgreSQL run on the same host. The profile uses separate accounts and makes accounting available only to local processes. The dedicated database and schema are both named `pmn`. [Deployment files](../deploy/single-server)

| PostgreSQL account | Main permissions |
| --- | --- |
| `pmn_schema` | Owns the schema and tables and has no direct login |
| `pmn_runtime` | Reads and writes shares and block candidates and updates submission status |
| `pmn_operator` | Credits confirmed mining outputs, manages lottery wallet transfers and updates miner balances |
| `pmn_planner` | Reserves eligible balances and carries forward those below the minimum |
| `pmn_retention` | Runs the bounded functions that create and retire share partitions |

With `hardened_runtime: true`, the bridge uses a provisioned PostgreSQL schema over a Unix socket. It checks the verifier's SHA-256 digest and key permissions at startup. The profile sets the bridge's `payout_minimum_sompi` to `0` and uses `pmn-payouts.timer` to reserve payouts every UTC hour under the planner account. Services run as non-root users with a read-only system filesystem and a dedicated PMN state directory. [PostgreSQL privileges](https://www.postgresql.org/docs/17/sql-grant.html) · [systemd isolation](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html)

## Prepare the database

Use a dedicated database for one network and pool address. Create the `pmn_runtime`, `pmn_planner` and `pmn_retention` system accounts without a login shell. Use `pmn_operator` for local credit, block settlement and lottery transfer operations through `sudo`. Install the tested binaries under `/opt/pmn/bin`, owned by root with write access limited to administrators. Run the following in order.

```sh
sudo -u postgres createdb pmn
sudo -u postgres psql -d pmn -f deploy/single-server/postgresql-roles.sql
sudo -u postgres env PMN_DATABASE_URL='postgresql://postgres@/pmn?host=/var/run/postgresql&search_path=pmn&options=-crole%3Dpmn_schema' \
  /opt/pmn/bin/pmn-payments init-schema
sudo -u postgres psql -d pmn -f deploy/single-server/postgresql-grants.sql
```

For an existing PMN database, rerun `init-schema` with the new binary, then reapply `postgresql-grants.sql` before restarting the services. Credit new mining outputs with `-gross-mining-sompi` so PMN can allocate 10% of the gross amount for the lottery.

Place these rules for the PMN database before generic rules in `pg_hba.conf`. Unix socket authentication uses the system account's identity. Check that the local administrator can still connect under the host's configuration. [Peer authentication](https://www.postgresql.org/docs/17/auth-peer.html) · [PostgreSQL authentication rule order](https://www.postgresql.org/docs/17/auth-pg-hba-conf.html)

```conf
local  pmn  pmn_runtime,pmn_planner,pmn_operator,pmn_retention  peer
host   pmn  all  0.0.0.0/0                       reject
host   pmn  all  ::/0                            reject
```

## Configure the services

Use `bridge.yaml.example` as the basis for `/etc/pmn/bridge.yaml`. Set a pool payout address and escrow delegation for the chosen network. Set `verifier_sha256` to the digest reported by `sha256sum /opt/pmn/bin/keryx-bridge-verifier`. Give `pmn_runtime` sole read access to the escrow and TLS keys with mode `0600`. Keep the payout wallet's spending key off the server. Lottery funding uses the offline signer and a local Keryx gRPC endpoint. [Lottery wallet funding](payments-and-postgresql.md#lottery-wallet-funding)

The testnet profile starts with `pool_share_difficulty: 0.001`. Measure the accepted share interval on a real H18 rig before increasing concurrency. Aim for one accepted share every 10 to 15 seconds per rig while measuring PoM latency, verifier saturation and inference deadlines. The value is fixed across all rigs.

| File | Required variables |
| --- | --- |
| `/etc/pmn/bridge.env` | `PMN_DATABASE_URL=host=/var/run/postgresql dbname=pmn user=pmn_runtime` |
| `/etc/pmn/payouts.env` | `PMN_DATABASE_URL=host=/var/run/postgresql dbname=pmn user=pmn_planner`, `PMN_NETWORK`, `PMN_POOL_ADDRESS`, `PMN_PAYOUT_MINIMUM_SOMPI` |
| `/etc/pmn/retention.env` | `PMN_DATABASE_URL=host=/var/run/postgresql dbname=pmn user=pmn_retention`, `PMN_NETWORK`, `PMN_POOL_ADDRESS` |

Use one variable per line and quote the DSN in each `EnvironmentFile`. Restrict administrative environment files to administrators. Install the systemd units and enable each service or timer after validating its configuration. Use `-require-existing-schema` with `pmn-payments plan` and `credit-confirmed` when running under restricted accounts. Hourly miner payout signing and broadcast remain to be implemented.

## Share retention

`init-retention` partitions the share ledger by UTC receipt date. When migrating an existing database, stop PMN, hourly planning and credit operations during the migration. Take a restorable backup and allow temporary space for both copies of the ledger and their indexes. The migration preserves share sequence numbers, blocks, credits and reservations.

On **testnet**, start the bridge after `init-schema` and collect at least six hours of share history. At migration time, `init-retention` adds up the work from the six hours ending with the last recorded share. The command reports the UTC bounds, the share count and the fixed `window_work`. Repeating the command returns the saved calibration.

```sh
sudo -u postgres env PMN_DATABASE_URL='postgresql://postgres@/pmn?host=/var/run/postgresql&search_path=pmn&options=-crole%3Dpmn_schema' \
  /opt/pmn/bin/pmn-payments init-retention -network testnet -pool "$PMN_POOL_ADDRESS"
sudo -u postgres psql -d pmn -f deploy/single-server/postgresql-grants.sql
sudo -u pmn_retention env PMN_DATABASE_URL='host=/var/run/postgresql dbname=pmn user=pmn_retention' \
  /opt/pmn/bin/pmn-payments retain-shares -network "$PMN_NETWORK" -pool "$PMN_POOL_ADDRESS" -dry-run
sudo systemctl enable --now pmn-retention.timer
```

On **mainnet**, explicitly pass `-network mainnet -window-work "$PMN_PPLNS_WINDOW_WORK"`. The value remains fixed for the life of the partitioned ledger. `credit-confirmed` uses it when `-window-work` is omitted. PMN rejects proofs for block templates more than 24 hours old. It checks duplicates across retained partitions in the same transaction that writes the share.

The timer prepares partitions seven days ahead and checks the oldest partitions daily at **00:10 UTC**. A whole partition must be older than **72 hours** and outside the current PPLNS window and any unsettled block windows. `protected-window` means accounting still needs the oldest partition. The service retries transient failures after two minutes within its start limit. Use `-dry-run` to inspect the oldest partition without changing the database.

After crediting all eligible outputs for a block, run `pmn-payments finalize-block -network "$PMN_NETWORK" -pool "$PMN_POOL_ADDRESS" -block "$PMN_BLOCK_HASH" -outcome credited` as `pmn_operator`. Use `-outcome orphaned` after confirming the block was orphaned and verifying that it has no credited outputs. Finalization releases the block's PPLNS window and deletes its stored submission payload. Credits, balances and accumulated mining time remain available. Reserved payouts stay in PostgreSQL pending support for tracking on-chain payment confirmations.

Set `database_disk_path` to a path that `pmn_runtime` can access on the PostgreSQL data filesystem. Keep data and WAL on that volume for this profile. Adjust the example reserve of 8 GiB to suit the server. PMN warns below twice the reserve, pauses new jobs and returns a temporary error on share submissions below the reserve, and resumes when free space recovers. Monitor `pmn_share_storage_free_bytes`, `pmn_share_storage_paused` and `pmn_oldest_share_partition_timestamp_seconds`.

## Network and backups

- Use TCP port `5555` for Stratum with bridge TLS. Keep the node RPC, `/readyz` and Prometheus on their configured local ports. Start the pilot with the loopback Stratum listener in the example profile. Hardened mode caps the combined size of received and in-flight Stratum frames at 64 MiB.
- The web endpoint uses the Cloudflare HTTPS proxy for `pool.parmeton-network.com`. The `stratum` record resolves directly to the host. To restrict web traffic to Cloudflare, scope the change to the PMN virtual host, for example through authenticated origin pulls with a dedicated certificate. [Authenticated Origin Pulls](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/)
- Back up PMN with `pg_dump -Fc` and include the bridge state file and configuration. Store an encrypted copy off the server. Handle the secrets required for a restore under separate permissions. For a coordinated recovery point, briefly stop PMN while capturing the state file and starting the PostgreSQL snapshot. Verify the restore in isolation. [Consistent PostgreSQL dumps](https://www.postgresql.org/docs/17/app-pgdump.html)

## Local validation

PostgreSQL 17 tests covered peer authentication over a Unix socket, role permissions, share persistence, block candidates, reward credits and hourly reservations. A local restore recovered the test reservations. The systemd units and timer calendars were checked with `systemd-analyze`. Startup and network access on the PMN host remain part of deployment validation.
