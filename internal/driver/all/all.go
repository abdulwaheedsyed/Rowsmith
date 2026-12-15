// Package all links every built-in driver into the binary.
package all

import (
	_ "rowsmith/internal/driver/bigquery"
	_ "rowsmith/internal/driver/cassandra"
	_ "rowsmith/internal/driver/clickhouse"
	_ "rowsmith/internal/driver/couchdb"
	_ "rowsmith/internal/driver/databricks"
	_ "rowsmith/internal/driver/dynamodb"
	_ "rowsmith/internal/driver/elastic"
	_ "rowsmith/internal/driver/mongodb"
	_ "rowsmith/internal/driver/mssql"
	_ "rowsmith/internal/driver/mysql"
	_ "rowsmith/internal/driver/oracle"
	_ "rowsmith/internal/driver/postgres"
	_ "rowsmith/internal/driver/redis"
	_ "rowsmith/internal/driver/snowflake"
	_ "rowsmith/internal/driver/sqlite"
	_ "rowsmith/internal/driver/trino"
)
