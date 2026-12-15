# Contributing to Rowsmith™

Thanks for helping. Bug reports, fixes, documentation and support for new engines are all welcome. For anything bigger than a small fix, open an issue first so we can agree on the approach before you spend time on it.

Everyone taking part in the project follows the [code of conduct](CODE_OF_CONDUCT.md).

## Reporting a bug

[Open an issue](https://github.com/abdulwaheedsyed/Rowsmith/issues/new/choose) with the bug report form. It asks for the Rowsmith version, how you run it, the databases involved, the steps that cause the problem, and what you expected. For ideas, use the feature request form.

Remove passwords, connection strings, host names and data you can't share before you post logs or screenshots.

## Reporting a security problem

Don't open a public issue. Report it privately, as described in the [security policy](SECURITY.md).

## Setting up

You need Docker, Node 22.12 or later, and Python 3 for the dev scripts. Go runs in a container through `dev/go.sh`, so you don't need to install it.

1. Create `dev/.env` with the passwords for the test servers. Git ignores this file.

   ```
   DEV_DB_PASSWORD=choose-a-password
   DEV_SSH_PASSWORD=choose-another
   ```

2. Build the web app and the server into `.bin/rowsmith`:

   ```bash
   ./dev/build.sh
   ```

3. Start Rowsmith with throwaway MySQL, MariaDB, TiDB, PostGIS, CockroachDB, YugabyteDB, ClickHouse, MongoDB, Redis (a single server and a three-node cluster), Valkey, Cassandra, ScyllaDB, Elasticsearch, OpenSearch, DynamoDB Local, CouchDB and Trino (with Iceberg, Delta Lake and Hive tables on S3 storage) servers, an SSH bastion, and a PostgreSQL server reachable only through the bastion:

   ```bash
   docker compose -f dev/compose.yaml --env-file dev/.env up -d
   ```

   Add `--profile full` to also start SQL Server, Oracle and a BigQuery emulator. Oracle takes a few minutes the first time.

4. Open `http://127.0.0.1:18080`. The first-run setup code is in the container's log (`docker logs rowsmith-dev-rowsmith-1`), or let the smoke test create the owner account for you.

After changing code, run `./dev/build.sh` again, then `docker restart rowsmith-dev-rowsmith-1`. For the UI with hot reload, run `npm run dev` in `web/` and open `http://127.0.0.1:5199`; it sends `/api` requests to the dev server.

The [Architecture](README.md#architecture) section of the README explains how the code is laid out, and [Adding a database engine](README.md#adding-a-database-engine) covers new drivers.

## Before you open a pull request

CI runs all of these on every pull request: formatting, vet, tests and a vulnerability check for Go, the type check and build for the web app, the smoke test, and an image build. CodeQL scans for security problems, and a dependency review rejects new dependencies with known vulnerabilities or a license that isn't allowed. Running them locally first saves a round trip:

```bash
dev/go.sh fmt ./...
```

```bash
dev/go.sh vet ./...
```

```bash
dev/go.sh test ./...
```

```bash
cd web && npm run typecheck
```

```bash
python3 dev/smoke.py
```

The smoke test runs end to end against the dev stack on MySQL, MariaDB, TiDB, PostGIS, CockroachDB, YugabyteDB, ClickHouse, MongoDB, Redis, Redis Cluster, Valkey, Cassandra, ScyllaDB, Elasticsearch, OpenSearch, DynamoDB Local, CouchDB and Trino: first-run setup and sign-in, connections and SSH tunnels, browsing, editing, queries and plans, read-only and production safeguards, viewer permissions and the audit log.

### Integration tests

Driver changes need their integration tests, which run against the dev stack's servers (SQL Server, Oracle and BigQuery need `--profile full`). They skip unless their variables are set. For example, for Oracle:

```bash
source dev/.env && NET=rowsmith-dev_dev GO_ENV="-e ROWSMITH_TEST_ORACLE_HOST=oracle -e ROWSMITH_TEST_ORACLE_USER=shop -e ROWSMITH_TEST_ORACLE_PASSWORD=$DEV_DB_PASSWORD" dev/go.sh test ./internal/driver/oracle/
```

| Engine | Variables, with the dev stack's values |
|---|---|
| PostgreSQL | `ROWSMITH_TEST_PG_HOST=postgis`, `ROWSMITH_TEST_PG_DATABASE=city`, `ROWSMITH_TEST_PG_PASSWORD=$DEV_DB_PASSWORD` |
| MySQL, MariaDB, TiDB | `ROWSMITH_TEST_MYSQL_HOST=mysql`, `ROWSMITH_TEST_MARIADB_HOST=mariadb`, `ROWSMITH_TEST_TIDB_HOST=tidb`, `ROWSMITH_TEST_MYSQL_PASSWORD=$DEV_DB_PASSWORD` |
| CockroachDB, YugabyteDB | `ROWSMITH_TEST_COCKROACH_HOST=cockroach`, `ROWSMITH_TEST_COCKROACH_PASSWORD=$DEV_DB_PASSWORD`, `ROWSMITH_TEST_YUGABYTE_HOST=yugabyte`, `ROWSMITH_TEST_YUGABYTE_PASSWORD=$DEV_DB_PASSWORD` |
| ClickHouse | `ROWSMITH_TEST_CLICKHOUSE_HOST=clickhouse`, `ROWSMITH_TEST_CLICKHOUSE_PASSWORD=$DEV_DB_PASSWORD` |
| SQL Server | `ROWSMITH_TEST_MSSQL_HOST=mssql`, `ROWSMITH_TEST_MSSQL_PASSWORD=${DEV_DB_PASSWORD}Aa1!` |
| Oracle | `ROWSMITH_TEST_ORACLE_HOST=oracle`, `ROWSMITH_TEST_ORACLE_USER=shop`, `ROWSMITH_TEST_ORACLE_PASSWORD=$DEV_DB_PASSWORD` |
| MongoDB | `ROWSMITH_TEST_MONGO_HOST=mongo`, `ROWSMITH_TEST_MONGO_PASSWORD=$DEV_DB_PASSWORD` |
| BigQuery | `ROWSMITH_TEST_BQ_ENDPOINT=http://bigquery:9050` |
| Snowflake | `ROWSMITH_TEST_SNOWFLAKE_ACCOUNT`, `_USER`, `_KEY_FILE` (an unencrypted PKCS#8 key), `_WAREHOUSE`, `_ROLE`: an account of your own, as Snowflake has no local server. The test creates a database, loads `dev/seed/snowflake.sql` into it and drops it, using about a minute of an X-Small warehouse. Run it with `go test` on the host, as it needs only the internet. |
| Cassandra, ScyllaDB | `ROWSMITH_TEST_CASSANDRA_HOST=cassandra`, `ROWSMITH_TEST_CASSANDRA_PASSWORD=$DEV_DB_PASSWORD`, `ROWSMITH_TEST_SCYLLA_HOST=scylla`, `ROWSMITH_TEST_SCYLLA_PASSWORD=$DEV_DB_PASSWORD` (user `rowsmith`). The seed containers load `dev/seed/cassandra.cql` into a `shop` keyspace once each server is up, which takes a minute or two. |
| Elasticsearch, OpenSearch | `ROWSMITH_TEST_ELASTIC_HOST=elasticsearch`, `ROWSMITH_TEST_ELASTIC_PASSWORD=$DEV_DB_PASSWORD` (user `elastic`, plain HTTP), `ROWSMITH_TEST_OPENSEARCH_HOST=opensearch`, `ROWSMITH_TEST_OPENSEARCH_PASSWORD=${DEV_DB_PASSWORD}Aa1!` (user `admin`, HTTPS with the demo certificate). `dev/seed/elastic-seed.sh` loads a products index, a catalog alias and an events-app data stream into each. |
| Trino | `ROWSMITH_TEST_TRINO_HOST=trino`. The dev stack runs Trino with an Iceberg REST catalog and SeaweedFS as S3 storage; `trino-seed` loads `dev/seed/trino.sql`: Iceberg tables in `iceberg.shop` (with several snapshots) and Parquet and CSV files under `hive.raw`, and `dev/seed/trino-delta.sql`: a Delta Lake table in `delta.sales` with several versions. |
| DynamoDB | `ROWSMITH_TEST_DYNAMODB_ENDPOINT=http://dynamodb:8000` (any access key). The dev stack runs DynamoDB Local in memory, and `dev/seed/dynamodb-seed.sh` creates Customers (with a global index), Orders (partition and sort key, a local index) and Sessions (provisioned, with TTL) and loads `dev/seed/dynamodb/`. The test creates and deletes its own `it_` tables. |
| CouchDB | `ROWSMITH_TEST_COUCHDB_HOST=couchdb`, `ROWSMITH_TEST_COUCHDB_PASSWORD=$DEV_DB_PASSWORD` (user `admin`, plain HTTP). `dev/seed/couchdb-seed.sh` loads `dev/seed/couchdb/`: customers, products and orders databases, a `reports` design document with three views, a Mango index on orders, and a partitioned events database. The test creates and deletes its own `it_` databases. |
| Databricks | `ROWSMITH_TEST_DATABRICKS_HOST`, `_HTTP_PATH` (a SQL warehouse's), `_TOKEN_FILE` (a file holding a personal access token): a workspace of your own, such as Free Edition. The test reads `samples.tpch` and works in a schema of its own in the `workspace` catalog, which it drops, using a minute or two of the warehouse. Run it with `go test` on the host. |
| SSH compression | `ROWSMITH_TEST_SSH_HOST=bastion`, `ROWSMITH_TEST_SSH_PASSWORD=$DEV_SSH_PASSWORD`: runs compressed sessions against the bastion's OpenSSH, in `./internal/sshx/`. |
| Redis, Valkey | `ROWSMITH_TEST_REDIS_HOST=redis`, `ROWSMITH_TEST_REDIS_PASSWORD=$DEV_DB_PASSWORD`, `ROWSMITH_TEST_VALKEY_HOST=valkey`, `ROWSMITH_TEST_VALKEY_USER=rowsmith`, `ROWSMITH_TEST_VALKEY_PASSWORD=$DEV_DB_PASSWORD`, and for the three-node cluster `ROWSMITH_TEST_REDIS_CLUSTER_HOST=redis-cluster`, `ROWSMITH_TEST_REDIS_CLUSTER_PASSWORD=$DEV_DB_PASSWORD` |

MySQL, MariaDB, TiDB, PostgreSQL, CockroachDB, YugabyteDB, ClickHouse, MongoDB, Redis, Valkey, Cassandra, ScyllaDB, Elasticsearch, OpenSearch, DynamoDB, CouchDB and Trino are also covered by the smoke test.

## Writing code

- **Match the code around you**: its naming, comment density and idioms. Comments explain why, not what.
- **Go**: keep to the standard library where it does the job. Errors that reach people should say what went wrong and what to do about it. Add or extend unit tests with each change.
- **Web app**: TypeScript in strict mode. Use the shared components in `web/src/components/ui.tsx` and the colour tokens in `web/src/styles/tokens.css` rather than fixed colours, so the light and dark themes both work. Check your change in both themes and at phone width, with the keyboard, and with reduced motion turned on.
- **Words in the UI**: use sentence case and plain words. Name controls by what they do ("Save changes", not "Submit"), and keep the same word through a flow. Error messages say what happened and how to fix it, without apologising.
- **Security**: secrets never go back to the browser, and data-changing statements on production connections need confirmation. Changes to sign-in, the vault, sharing or statement checks need tests that show the protection still holds. See the [Security model](README.md#security-model).
- **Documentation**: update the README when you change behaviour, configuration or a command.

## Dependencies

Add a dependency only when it saves real work. Its license must be permissive (MIT, BSD, ISC, Apache 2.0, or MPL 2.0 for libraries used unmodified). GPL, LGPL and AGPL code can't go in, because Rowsmith ships as a single Apache-2.0 binary.

Dependabot opens update pull requests every Monday: minor and patch updates grouped per ecosystem, major updates one at a time, each version at least 14 days after its release.

- The grouped minor and patch pull requests merge by themselves ([dependabot-auto-merge.yml](.github/workflows/dependabot-auto-merge.yml)): a workflow approves each one and turns on auto-merge, so it merges once every required check passes. One with conflicts waits until Dependabot rebases it.
- Major updates and security updates wait for a person. A security update skips the 14-day wait, so accepting a version that new is a decision to make on purpose.
- GitHub starts no workflows for merges made this way, so [main-checks.yml](.github/workflows/main-checks.yml) starts CI and CodeQL every morning for a commit on main that hasn't had them.

After adding, removing or upgrading a dependency, regenerate the third-party notices and commit the result. Pull requests that merged by themselves don't do this, so do it before each release too:

```bash
python3 dev/notices.py
```

Rowsmith's SSH tunnels use `internal/sshx`, a copy of golang.org/x/crypto/ssh with compression added (see its [README](internal/sshx/README.md)). When golang.org/x/crypto changes version, rebuild the copy from the new version and commit it; CI fails until you do:

```bash
dev/sshx-sync.sh
```

## Commits and pull requests

- **`main` is protected**: changes reach it through pull requests that pass every check above, and force pushes and deleting the branch are blocked.
- **Keep each pull request to one change**, so it can be reviewed and reverted on its own.
- **Write commit summaries in the imperative**, in sentence case and without a full stop, saying what changes for the people using Rowsmith. For example: "Add scheduled queries with email, webhook and alert delivery" or "Keep huge values from exhausting server memory". Use the body to explain why, when that isn't obvious.
- **In the pull request**, fill in the template: what changed and why, how you tested it (including which engines), and, for UI changes, screenshots in light and dark.

## Releasing

Releases are cut from `main` by pushing a version tag. The [release workflow](.github/workflows/release.yml) does the rest: it builds the server for Linux, macOS and Windows and the container image for linux/amd64 and linux/arm64, runs each build on its own platform, then publishes the image to `ghcr.io/abdulwaheedsyed/rowsmith` and a GitHub release with the archives, `SHA256SUMS`, a software bill of materials and signed build provenance. Changes to the release files run the same workflow as a dry run, which publishes nothing.

1. Regenerate the third-party notices (`python3 dev/notices.py`), since Dependabot updates merged since the last release leave them behind. In [CHANGELOG.md](CHANGELOG.md), give the version's section its date (`## 0.2.0 - 2026-11-02`). The workflow takes the release notes from it, and stops if the section is missing or still says Unreleased.
2. Tag the commit and push the tag:

   ```bash
   git tag -a v0.2.0 -m "Rowsmith 0.2.0"
   ```

   ```bash
   git push origin v0.2.0
   ```

3. Check that the workflow's last step, which pulls the published image signed out, passes.

Versions follow [Semantic Versioning](https://semver.org/): a patch version for fixes, a minor version for anything else until 1.0. A release candidate (`v0.2.0-rc.1`) is published the same way as a pre-release with the notes of the version it leads to. It doesn't move the `latest` and `0.2` image tags. Builds from a clone are named after the commit (`0.2.0-3-g1a2b3c4`), and the app shows them as development builds.

## License

Rowsmith is licensed under the [Apache License 2.0](LICENSE). Under section 5 of the license, anything you submit for inclusion is licensed under the same terms, and you confirm you have the right to submit it. There's no separate contributor agreement to sign.
