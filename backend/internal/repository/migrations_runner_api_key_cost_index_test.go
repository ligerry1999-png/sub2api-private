package repository

import (
	"context"
	"database/sql"
	"testing"
	"testing/fstest"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestApplyMigrationsFS_NonTransactionalMigration_APIKeyCostIndexDropsInvalidIndexBeforeRetry(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	prepareMigrationsBootstrapExpectations(mock)
	mock.ExpectQuery("SELECT checksum FROM schema_migrations WHERE filename = \\$1").
		WithArgs(usageLogsAPIKeyCostIndexMigration).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT EXISTS.*FROM pg_partitioned_table").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery("SELECT ns.nspname.*WHERE i.indrelid = to_regclass\\('usage_logs'\\).*NOT i.indisvalid").
		WithArgs(usageLogsAPIKeyCostIndex).
		WillReturnRows(sqlmock.NewRows([]string{"nspname"}).AddRow("private_usage"))
	mock.ExpectExec(`DROP INDEX CONCURRENTLY IF EXISTS "private_usage"\."idx_usage_logs_api_key_created_cost"`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_logs_api_key_created_cost").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO schema_migrations \\(filename, checksum\\) VALUES \\(\\$1, \\$2\\)").
		WithArgs(usageLogsAPIKeyCostIndexMigration, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("SELECT pg_advisory_unlock\\(\\$1\\)").
		WithArgs(migrationsAdvisoryLockID).
		WillReturnResult(sqlmock.NewResult(0, 1))

	fsys := fstest.MapFS{
		usageLogsAPIKeyCostIndexMigration: &fstest.MapFile{
			Data: []byte(`
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_logs_api_key_created_cost
    ON usage_logs (api_key_id, created_at)
    INCLUDE (actual_cost);
`),
		},
	}

	err = applyMigrationsFS(context.Background(), db, fsys)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestApplyMigrationsFS_APIKeyCostIndexSupportsPartitionedUsageLogs(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	prepareMigrationsBootstrapExpectations(mock)
	mock.ExpectQuery("SELECT checksum FROM schema_migrations WHERE filename = \\$1").
		WithArgs(usageLogsAPIKeyCostIndexMigration).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT EXISTS.*FROM pg_partitioned_table").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery("SELECT ns.nspname.*WHERE i.indrelid = to_regclass\\('usage_logs'\\).*NOT i.indisvalid").
		WithArgs(usageLogsAPIKeyCostIndex).
		WillReturnRows(sqlmock.NewRows([]string{"nspname"}).AddRow("public"))
	mock.ExpectExec(`DROP INDEX IF EXISTS "public"\."idx_usage_logs_api_key_created_cost"`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT child.oid.*FROM pg_partition_tree").
		WillReturnRows(sqlmock.NewRows([]string{"oid", "nspname", "relname"}).
			AddRow(101, "public", "usage_logs_202611").
			AddRow(102, "public", "usage_logs_202612").
			AddRow(103, "public", "usage_logs_202610"))
	mock.ExpectQuery("SELECT i.indisvalid").
		WithArgs(uint32(101), "idx_usage_logs_api_key_created_cost_101").
		WillReturnRows(sqlmock.NewRows([]string{"indisvalid"}).AddRow(false))
	mock.ExpectExec(`DROP INDEX CONCURRENTLY IF EXISTS "public"\."idx_usage_logs_api_key_created_cost_101"`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`CREATE INDEX CONCURRENTLY "idx_usage_logs_api_key_created_cost_101" ON "public"\."usage_logs_202611"`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT i.indisvalid").
		WithArgs(uint32(102), "idx_usage_logs_api_key_created_cost_102").
		WillReturnRows(sqlmock.NewRows([]string{"indisvalid"}).AddRow(true))
	mock.ExpectQuery("SELECT i.indisvalid").
		WithArgs(uint32(103), "idx_usage_logs_api_key_created_cost_103").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(`CREATE INDEX CONCURRENTLY "idx_usage_logs_api_key_created_cost_103" ON "public"\."usage_logs_202610"`).
		WillReturnError(&pq.Error{Code: "42P01"})
	mock.ExpectExec("CREATE INDEX IF NOT EXISTS idx_usage_logs_api_key_created_cost").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO schema_migrations \\(filename, checksum\\) VALUES \\(\\$1, \\$2\\)").
		WithArgs(usageLogsAPIKeyCostIndexMigration, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("SELECT pg_advisory_unlock\\(\\$1\\)").
		WithArgs(migrationsAdvisoryLockID).
		WillReturnResult(sqlmock.NewResult(0, 1))

	fsys := fstest.MapFS{
		usageLogsAPIKeyCostIndexMigration: &fstest.MapFile{Data: []byte(`
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_logs_api_key_created_cost
    ON usage_logs (api_key_id, created_at)
    INCLUDE (actual_cost);
`)},
	}
	require.NoError(t, applyMigrationsFS(context.Background(), db, fsys))
	require.NoError(t, mock.ExpectationsWereMet())
}
