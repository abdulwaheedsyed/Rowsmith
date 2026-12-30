# Changelog

The changes in each release of Rowsmith™. Versions follow [Semantic Versioning](https://semver.org/). Until 1.0, a new minor version (0.2, 0.3) may change how something works; its notes say what to do when upgrading.

## 0.8.0 - Unreleased

### Engines

- Apache CouchDB 3, signing in with a user and password, or with an IBM Cloud API key for IBM Cloudant, which speaks the same API: databases with their design documents, views and Mango indexes; a grid that pages through documents in `_id` order and turns filters, search and sorting into a Mango query; views as keys and values; edits checked against each document's `_rev`, so a document changed meanwhile is never overwritten; a console for CouchDB's HTTP API that lays replies out as tables; the structure editor for databases and Mango indexes; imports, exports, and migrations into and out of CouchDB.

### Changes

- A migration can be saved as a template and run again without setting it up. The template keeps the source and target connections, the options, and the choices from the plan review: which tables, columns, indexes and foreign keys to copy, their new names and their types. It points to saved connections and never holds a password, so running one takes the same access as any other migration. Opening a template plans it from the source as it is now and lists what changed since it was saved. *Run now* skips the review if nothing changed and nothing needs confirming; otherwise it opens the review. Templates are private or shared with the team, and can be edited, duplicated and deleted.
- The navigator, the database overview, the search bar, the grid's menus, dialogs and the migration plan's target say index, collection or key instead of table for Elasticsearch, OpenSearch, MongoDB, Redis and Valkey, and database for CouchDB.
- The structure diagram's own colours follow Rowsmith's theme when it differs from the system's. Its minimap shows the tables, and tables and relationships focused with the keyboard get a focus ring.

### Fixes

- Built with Go 1.27.5 and golang.org/x/net 0.64.0, which fix six problems that Rowsmith's code reaches. Crafted input could make the server use excessive CPU or memory while it parsed media types (GO-2026-7037), decoded JSON (GO-2026-7038), read multipart uploads (GO-2026-7039), handled internationalized domain names (GO-2026-7051) or handled HTTP/2 trailers (GO-2026-7052). HTTP/2 connections made through an HTTPS proxy were also pooled under the target's address (GO-2026-7049). x/net 0.64.0 needs golang.org/x/crypto 0.60.0, so Rowsmith's copy of Go's SSH library (the one with compression) is rebuilt from that release.
- Tables in a relationship diagram can be dragged and selected; dragging or clicking one did nothing. A moved table stays where you put it while you highlight tables, and the diagram goes back to its computed layout when the schema changes or you turn *Only tables with relationships* on or off. Backspace and Delete don't remove tables from the diagram.
- A migration with *Keep it* and *Replace rows* can be run again when the tables have foreign keys between them. It used to empty a table while others still referenced its rows, so the second run failed. Each table is now emptied together with the tables that reference it, in the transaction that loads its first rows, and if those rows fail, all the old ones come back. A table that fails after the one it references was replaced stays empty until the next run, and the run says so. Tables that reference themselves can be replaced too, and copied into SQLite with their rows in any order. The run stops before it deletes anything if a table it doesn't replace has rows pointing at one it does, whatever the key's `ON DELETE` rule, or if tables reference each other in a loop.
- A migration with *Replace it* can be run again when tables reference each other in a loop. On MySQL, MariaDB, TiDB, SQL Server and SQLite the second run failed, because none of those tables could be dropped before the others. The foreign keys between them are now dropped first (SQLite can't drop a key, so it doesn't check them during the drops). If one of the tables then can't be dropped, the run says which keys it lost. Tables are also dropped in the order that the target's own keys require, so keys that the source doesn't have no longer make a run fail. Tables that reference each other can also be copied into SQLite, which failed even with an empty database; their keys are added after the rows.
- A migration with *Replace it* stops before it drops anything if a table outside the run has a foreign key to one being replaced, even if that table is empty. The error names the table and the key; remove the key or include the table, then run it again. PostgreSQL, CockroachDB, YugabyteDB and Oracle used to remove the key without saying so. SQLite applied the key's `ON DELETE` rule to the other table, so `CASCADE` deleted its rows. MySQL, MariaDB, TiDB and SQL Server failed partway, with some tables already replaced.
- On the page of a migration that stopped early, the table count leaves out the skipped tables. It used to include them.

## 0.7.0 - 2026-11-11

### Changes

- MySQL, MariaDB, TiDB, MongoDB, Cassandra and ScyllaDB connections have a Compression setting under Advanced (zlib for MySQL, MariaDB and TiDB; Zstandard, Snappy or zlib for MongoDB; LZ4 for Cassandra and ScyllaDB). It's off by default; turn it on when large results or migrations go over a slow link such as an SSH tunnel. The server must support it, and connections stay uncompressed when it doesn't. Pasted URLs with `compress=` or `compressors=` fill it in, for ClickHouse too.
- SSH tunnels can compress the traffic they carry, for every engine, PostgreSQL, SQL Server, Oracle and Redis included, whose protocols can't compress. Turn on *Compress traffic through the tunnel* under SSH tunnel. Rowsmith asks the SSH server for zlib (OpenSSH allows it by default), and Test connection says whether the server agreed. On the dev stack, a 21 MB result crossed the tunnel as 5.8 MB. Go's SSH library has no compression, so Rowsmith now carries its own copy of it with compression added, rebuilt from each new golang.org/x/crypto release.

### Fixes

- Built with Go 1.27.4. Go 1.27.3 made certificate checks refuse compromised intermediate certificates (GO-2026-6809), for email sent over TLS among others, and 1.27.4 fixes a crash of the web server when an upload goes over its size limit while the response is being written (GO-2026-6859).
- Databricks sign-in with a service principal verifies tokens with go-jose v4.1.6 instead of go-jose v3, which has no fix for GHSA-mgcc-cww5-fp2q, GHSA-vvm8-gf78-28g4 and GHSA-4w3g-jfj2-cw2q.
- Zstandard data from MongoDB and Trino, and Brotli data from ClickHouse, are decompressed with klauspost/compress 1.20.2 and brotli 1.2.7: crafted data could crash the server (GO-2026-6865) or make it allocate excessive memory (GO-2026-6888).

## 0.6.0 - 2026-10-20

### Engines

- Amazon DynamoDB, in any region or DynamoDB Local, signing in with an access key, the server's own AWS credentials or an assumed role: tables with their item counts, keys, global and local indexes, capacity, time to live, streams and backups; a grid that queries by key (or a global index) when a partition key is filtered with = and scans otherwise; edits saved in one conditional transaction, so an insert never overwrites an item; a console for PartiQL and DynamoDB API calls in DynamoDB JSON; the structure editor; imports, exports, and migrations into and out of DynamoDB.
- Databricks SQL warehouses with Unity Catalog, signing in with a personal access token or a service principal: catalogs, schemas, tables, views, materialized views, streaming tables, volumes and functions; Delta tables with their partitioning or clustering, files, size, version, informational keys and enforced CHECK constraints; nested values (arrays, maps, structs, VARIANT) as JSON; edits checked to match one row each; Spark plans; running queries, session settings and the warehouse's state; the structure editor; imports, exports, and migrations into and out of Databricks.

## 0.5.1 - 2026-10-20

### Changes

- The navigator, console, schedules, migrations and dialogs call each engine's levels by its own names: keyspaces for Cassandra and ScyllaDB, catalogs for Trino, datasets for BigQuery.
- Grid pages on Cassandra, ScyllaDB, Elasticsearch and OpenSearch read only the structure they need, not table statistics and settings, so they load with fewer requests.

### Fixes

- Cassandra and ScyllaDB connections with a local data center could not open a console or explain a query: the driver stopped with an error about a shared routing policy.
- Exports and migrations from Cassandra, ScyllaDB, Elasticsearch, OpenSearch, Redis and Valkey stopped after 128 MB of data, a limit meant only for console results.
- Exporting an Elasticsearch or OpenSearch search with its own size, from or aggregations returned every document instead (or failed, for aggregations), as if the whole index were wanted.
- On OpenSearch, a SQL DELETE sent through the console counted as a read, so read-only users could run it.
- Lines starting with # or // inside Elasticsearch `"""` strings were dropped as comments.
- Sorting a Cassandra table by clustering columns in an order the server refuses now explains the rule instead of passing on the server's error.
- An Elasticsearch export of _id alone failed.
- On Trino, a failed edit that had changed several rows said nothing was saved.

## 0.5.0 - 2026-10-20

### Engines

- Redis Cluster: connecting to any node opens the whole cluster. Keys are listed from every primary, browsing and edits go to the node that owns each key, and processes show every node's clients. The console follows the cluster's redirects, runs `KEYS`, `DBSIZE` and `FLUSHDB` on every primary, and explains why `SELECT`, `SCAN` and transactions aren't available. A command on keys in different slots explains how hash tags keep keys together.
- Apache Cassandra (4.0 and later) and ScyllaDB (6 and later): keyspaces with their tables, materialized views, user types, functions and aggregates; the Structure tab with the partition key, clustering order, static columns, indexes and table options; values in their own types (user types, collections, tuples, vectors, exact decimals). The grid filters as Cassandra allows and sorts within a partition, and each edit is a lightweight transaction on the primary key, so an insert never overwrites a row. A CQL console with batches and cqlsh's USE, CONSISTENCY and TRACING; traced queries as plans; clients, settings and nodes; the structure editor; imports, exports, and migrations into and out of both.
- Elasticsearch (8 and 9) and OpenSearch (2 and 3) over their REST API, with passwords or API keys: indices, data streams and aliases with their mappings and settings; a grid that searches with typed filters, sorts by keyword sub-fields, puts geo fields on the map, and edits documents checked by sequence number; a console in Kibana Dev Tools syntax with hits, aggregations, `_cat`, SQL and ES|QL as tables; search profiles as plans; tasks you can cancel; settings and nodes; the structure editor; bulk imports, scrolled exports, and migrations into and out of both.
- The dev stack adds a three-node Redis Cluster, Cassandra, ScyllaDB, Elasticsearch and OpenSearch.

## 0.4.0 - 2026-10-19

### Engines

- Trino, with the lake tables behind it: catalogs shown with their connectors, Iceberg tables with their partitioning, sort order, snapshots and data files read from metadata (so counts and structure never scan data), Delta Lake tables with their partitions, properties, versions, files and size read from the transaction log, and Hive tables over Parquet, ORC and CSV files. Iceberg and Delta Lake rows are edited by matching all of their values, checked before any change is written, since both take one statement per transaction. Arrays, maps and rows show as JSON with their field names. The structure editor creates and changes tables with their format, partitioning and location. The console keeps `USE` and `SET SESSION`, and reads time travel and metadata tables. Distributed plans show as one tree, and Explain analyze adds rows and CPU time per operator. Running queries can be stopped, and session properties show as variables. Imports, exports, and migrations into Iceberg or Delta Lake or out of any Trino catalog are supported.
- The dev stack adds Trino with an Iceberg REST catalog, a Delta Lake catalog, SeaweedFS as S3 storage, and seeded Iceberg, Delta Lake, Parquet and CSV tables.

### Fixes

- A connection's configured schema (Snowflake, Trino) is now the one the navigator opens on.

## 0.3.0 - 2026-10-19

### Engines

- CockroachDB (24.1 and later, and CockroachDB Cloud), YugabyteDB (2.20 and later, and YugabyteDB Aeon) and TiDB (7.5 and later, and TiDB Cloud), each in the connection form with its own default port, through the PostgreSQL and MySQL drivers.
- CockroachDB: row counts from table statistics, keyless tables edited by their hidden rowid, its own plan tree, cluster sessions you can cancel, jobs, and cluster settings, all without the restricted crdb_internal tables. TLS is on by default.
- TiDB: TiDB's plans, schema changes applied one per statement, CHECK constraints when enforced, and grants read from its own tables.
- Migrations into and out of CockroachDB, YugabyteDB and TiDB, with types translated; TiDB stores spatial columns as GeoJSON.
- Snowflake: sign in with a key pair, a programmatic access token, an OAuth token or a password, through SSH tunnels too. The catalog, keys and DDL come from SHOW commands and GET_DDL, which never wake a warehouse. VARIANT, OBJECT and ARRAY columns are shown and edited as JSON, shapes go on the map, and numbers stay exact. The console handles $$ bodies and scripting blocks and refuses PUT and GET, which would touch files on the Rowsmith server. Plans with partition pruning, running queries you can cancel, session parameters and warehouses, users and roles, the structure editor (clustering keys and transient tables included), imports, exports, and migrations into and out of Snowflake.

### Fixes

- Migrating shapes from MySQL or MariaDB to a server without spatial types (PostgreSQL without PostGIS) stored each one as a quoted JSON string instead of a GeoJSON object.

## 0.2.0 - 2026-10-19

### Engines

- Redis and Valkey. The navigator lists keys by type and finds them on the server by name or pattern (`user:*`), and each numbered database shows its key count. Opening a key shows a grid for its type: string, hash, list, set, sorted set, stream or JSON document. You can filter, search, sort and edit it, and a save is checked first, then applied in one transaction that fails if the key changed meanwhile.
- New keys of any type, and expiry times, from dialogs that show their commands. A key's view shows when it expires.
- A console in redis-cli syntax with replies laid out as tables. `SELECT` and `MULTI` carry between runs, a blocking command can be cancelled, and `FLUSHDB`, `FLUSHALL` and `SHUTDOWN` always ask first.
- Password or ACL user sign-in, TLS, SSH tunnels, `redis://` and `valkey://` URLs, the client list and `INFO`/`CONFIG`.

### Fixes

- Editing a connection uses the dialog's full width again. The form had been squeezed into the narrow column that the database list fills when you create a connection.

## 0.1.0 - 2026-10-19

The first release: a container image for linux/amd64 and linux/arm64, and the server for Linux, macOS and Windows.

### Engines

- MySQL 5.7 to 9.x, MariaDB 10 and 11, PostgreSQL 10+ with PostGIS, SQL Server 2012+ and Azure SQL, Oracle 12c+, ClickHouse 24.8+ and ClickHouse Cloud, SQLite 3, MongoDB 5+ and Google BigQuery. Every driver is pure Go, so no client libraries need installing.

### Working with data

- A data browser with server-side filters, quick search, sorting, paging and row counts.
- Row editing in batches. Each change must match exactly one row, or nothing is saved.
- A SQL console with streamed results, script splitting for each engine's dialect, transactions that stay open across runs, and cancelling.
- Query plans as a tree, spatial columns on a map, and relationship diagrams.
- Import from CSV, TSV, JSON, NDJSON and Excel. Export to the same formats and to SQL dumps.

### Managing databases

- A structure editor for tables and collections that shows the SQL as you edit.
- Database users, roles and privileges, managed without writing GRANT statements.
- Running processes, server variables, and database and table sizes.
- Migration between servers and across engines, with every column type mapped for review and the copy checked value by value.

### Teams

- Owner, admin, member and viewer roles. Connections can be shared with read, write or manage access.
- Connection secrets encrypted at rest, and SSH tunnels through jump hosts.
- Two-step sign-in, an audit log, and confirmations for changes on production connections.
- Saved queries and history, shared query links with line comments, and scheduled queries delivered by email or webhook, or sent only when an alert's condition is met.
- An AI assistant using Anthropic, OpenAI, OpenRouter or a self-hosted model.
