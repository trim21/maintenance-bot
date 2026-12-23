package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/trim21/maintenance-bot/internal/store/ent"
)

func ensureNotLegacySQLite(ctx context.Context, db *sql.DB) error {
	tables, err := readSQLiteTables(ctx, db)
	if err != nil {
		return fmt.Errorf("inspect database schema: %w", err)
	}
	if cols, ok := tables["repos"]; ok && !cols["id"] {
		return fmt.Errorf("legacy database schema detected; delete the database file or use the default SQLite path so the one-time migration can run")
	}
	return nil
}

func ensureNotLegacyPostgres(ctx context.Context, db *sql.DB) error {
	var hasTable bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'repos')`).Scan(&hasTable); err != nil {
		return fmt.Errorf("inspect database schema: %w", err)
	}
	if !hasTable {
		return nil
	}
	var hasID bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'repos' AND column_name = 'id')`).Scan(&hasID); err != nil {
		return fmt.Errorf("inspect database schema: %w", err)
	}
	if !hasID {
		return fmt.Errorf("legacy database schema detected; drop or recreate the PostgreSQL schema before upgrading")
	}
	return nil
}

func migrateLegacySQLiteIfNeeded(ctx context.Context, oldPath, newPath string) error {
	if oldPath == newPath {
		return nil
	}
	if _, err := os.Stat(newPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat database %s: %w", newPath, err)
	}
	info, err := os.Stat(oldPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat legacy database %s: %w", oldPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("legacy database path %s is a directory", oldPath)
	}
	oldDB, err := sql.Open("sqlite", oldPath)
	if err != nil {
		return fmt.Errorf("open legacy database %s: %w", oldPath, err)
	}
	defer func() { _ = oldDB.Close() }()
	tables, err := readSQLiteTables(ctx, oldDB)
	if err != nil {
		return fmt.Errorf("inspect legacy database %s: %w", oldPath, err)
	}
	if len(tables) == 0 {
		return nil
	}
	repoCols, ok := tables["repos"]
	if !ok || !repoCols["repo"] || repoCols["id"] {
		return fmt.Errorf("database %s has unrecognized schema; refusing to migrate", oldPath)
	}
	if err := copyLegacySQLite(ctx, oldDB, tables, newPath); err != nil {
		return fmt.Errorf("migrate legacy database %s: %w", oldPath, err)
	}
	return nil
}

func copyLegacySQLite(ctx context.Context, oldDB *sql.DB, tables map[string]map[string]bool, newPath string) error {
	dir := filepath.Dir(newPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	tmpFile, err := os.CreateTemp(dir, ".maintenance-bot-migrate-*.db")
	if err != nil {
		return fmt.Errorf("create migration temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close migration temp file: %w", err)
	}
	defer removeSQLiteFile(tmpPath)

	newDB, err := sql.Open("sqlite", sqliteDSN(tmpPath, "", false))
	if err != nil {
		return fmt.Errorf("open migration database: %w", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, newDB)))
	if err := client.Schema.Create(ctx); err != nil {
		_ = client.Close()
		return fmt.Errorf("create migrated schema: %w", err)
	}
	tx, err := client.Tx(ctx)
	if err != nil {
		_ = client.Close()
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	if err := copyLegacyRows(ctx, oldDB, tables, tx); err != nil {
		_ = tx.Rollback()
		_ = client.Close()
		return err
	}
	if err := tx.Commit(); err != nil {
		_ = client.Close()
		return fmt.Errorf("commit migration transaction: %w", err)
	}
	if err := client.Close(); err != nil {
		return fmt.Errorf("close migrated database: %w", err)
	}
	if err := os.Link(tmpPath, newPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return fmt.Errorf("publish migrated database %s: %w", newPath, err)
	}
	return nil
}

func removeSQLiteFile(path string) {
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		_ = os.Remove(p)
	}
}

func readSQLiteTables(ctx context.Context, db *sql.DB) (map[string]map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	tables := make(map[string]map[string]bool, len(names))
	for _, name := range names {
		cols, err := readSQLiteColumns(ctx, db, name)
		if err != nil {
			return nil, err
		}
		tables[name] = cols
	}
	return tables, nil
}

func readSQLiteColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+quoted+`)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

func legacyColumn(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return name
	}
	return fallback
}

func legacyUnixSeconds(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

func legacyUnixNanos(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(0, v).UTC()
}

func copyLegacyRows(ctx context.Context, oldDB *sql.DB, tables map[string]map[string]bool, tx *ent.Tx) error {
	if cols := tables["deliveries"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s FROM deliveries`,
			legacyColumn(cols, "delivery_id", "''"),
			legacyColumn(cols, "created_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy deliveries: %w", err)
		}
		for rows.Next() {
			var id string
			var createdAt int64
			if err := rows.Scan(&id, &createdAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy delivery: %w", err)
			}
			if _, err := tx.Delivery.Create().
				SetID(id).
				SetCreatedAt(legacyUnixSeconds(createdAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate delivery %s: %w", id, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy deliveries: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["repos"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM repos`,
			legacyColumn(cols, "repo", "''"),
			legacyColumn(cols, "owner", "''"),
			legacyColumn(cols, "name", "''"),
			legacyColumn(cols, "installation_id", "0"),
			legacyColumn(cols, "default_branch", "''"),
			legacyColumn(cols, "default_branch_sha", "''"),
			legacyColumn(cols, "updated_at", "0"),
			legacyColumn(cols, "migration_state", "''"),
			legacyColumn(cols, "migration_pr_number", "0"),
			legacyColumn(cols, "migration_pr_url", "''"),
			legacyColumn(cols, "migration_branch", "''"),
			legacyColumn(cols, "migration_legacy_sha", "''"),
			legacyColumn(cols, "migration_next_attempt_at", "0"),
			legacyColumn(cols, "migration_created_at", "0"),
			legacyColumn(cols, "migration_last_checked_at", "0"),
			legacyColumn(cols, "migration_error", "''"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy repos: %w", err)
		}
		for rows.Next() {
			var (
				fullName, owner, name, defaultBranch, sha                  string
				migrationState, migrationPrURL, migrationBranch, legacySHA string
				migrationError                                             string
				installationID, updatedAt                                  int64
				migrationPrNumber                                          int
				migrationNextAttemptAt, migrationCreatedAt                 int64
				migrationLastCheckedAt                                     int64
			)
			if err := rows.Scan(
				&fullName,
				&owner,
				&name,
				&installationID,
				&defaultBranch,
				&sha,
				&updatedAt,
				&migrationState,
				&migrationPrNumber,
				&migrationPrURL,
				&migrationBranch,
				&legacySHA,
				&migrationNextAttemptAt,
				&migrationCreatedAt,
				&migrationLastCheckedAt,
				&migrationError,
			); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy repo: %w", err)
			}
			if _, err := tx.Repo.Create().
				SetID(fullName).
				SetOwner(owner).
				SetName(name).
				SetInstallationID(installationID).
				SetDefaultBranch(defaultBranch).
				SetDefaultBranchSha(sha).
				SetUpdatedAt(legacyUnixSeconds(updatedAt)).
				SetMigrationState(migrationState).
				SetMigrationPrNumber(migrationPrNumber).
				SetMigrationPrURL(migrationPrURL).
				SetMigrationBranch(migrationBranch).
				SetMigrationLegacySha(legacySHA).
				SetMigrationNextAttemptAt(legacyUnixSeconds(migrationNextAttemptAt)).
				SetMigrationCreatedAt(legacyUnixSeconds(migrationCreatedAt)).
				SetMigrationLastCheckedAt(legacyUnixSeconds(migrationLastCheckedAt)).
				SetMigrationError(migrationError).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate repo %s: %w", fullName, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy repos: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["queue_entries"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s, %s FROM queue_entries`,
			legacyColumn(cols, "repo", "''"),
			legacyColumn(cols, "queue_name", "''"),
			legacyColumn(cols, "pr_number", "0"),
			legacyColumn(cols, "enqueued_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy queue_entries: %w", err)
		}
		for rows.Next() {
			var repoName, queueName string
			var prNumber int
			var enqueuedAt int64
			if err := rows.Scan(&repoName, &queueName, &prNumber, &enqueuedAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy queue entry: %w", err)
			}
			if _, err := tx.QueueEntry.Create().
				SetRepo(repoName).
				SetQueueName(queueName).
				SetPrNumber(prNumber).
				SetEnqueuedAt(legacyUnixNanos(enqueuedAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate queue entry %s/%s#%d: %w", repoName, queueName, prNumber, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy queue_entries: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["repo_configs"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s FROM repo_configs`,
			legacyColumn(cols, "repo", "''"),
			legacyColumn(cols, "commit_sha", "''"),
			legacyColumn(cols, "path", "''"),
			legacyColumn(cols, "content", "''"),
			legacyColumn(cols, "fetched_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy repo_configs: %w", err)
		}
		for rows.Next() {
			var repoName, sha, path, content string
			var fetchedAt int64
			if err := rows.Scan(&repoName, &sha, &path, &content, &fetchedAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy repo config: %w", err)
			}
			if _, err := tx.RepoConfig.Create().
				SetRepo(repoName).
				SetCommitSha(sha).
				SetPath(path).
				SetContent(content).
				SetFetchedAt(legacyUnixSeconds(fetchedAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate repo config %s/%s: %w", repoName, path, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy repo_configs: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["check_runs"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s FROM check_runs`,
			legacyColumn(cols, "repo", "''"),
			legacyColumn(cols, "head_sha", "''"),
			legacyColumn(cols, "name", "''"),
			legacyColumn(cols, "check_run_id", "0"),
			legacyColumn(cols, "updated_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy check_runs: %w", err)
		}
		for rows.Next() {
			var repoName, headSHA, name string
			var checkRunID, updatedAt int64
			if err := rows.Scan(&repoName, &headSHA, &name, &checkRunID, &updatedAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy check run: %w", err)
			}
			if _, err := tx.CheckRun.Create().
				SetRepo(repoName).
				SetHeadSha(headSHA).
				SetName(name).
				SetCheckRunID(checkRunID).
				SetUpdatedAt(legacyUnixSeconds(updatedAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate check run %s/%s/%s: %w", repoName, headSHA, name, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy check_runs: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["queue_blocks"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s FROM queue_blocks`,
			legacyColumn(cols, "repo", "''"),
			legacyColumn(cols, "pr_number", "0"),
			legacyColumn(cols, "head_sha", "''"),
			legacyColumn(cols, "reason", "''"),
			legacyColumn(cols, "updated_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy queue_blocks: %w", err)
		}
		for rows.Next() {
			var repoName, headSHA, reason string
			var prNumber int
			var updatedAt int64
			if err := rows.Scan(&repoName, &prNumber, &headSHA, &reason, &updatedAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy queue block: %w", err)
			}
			if _, err := tx.QueueBlock.Create().
				SetRepo(repoName).
				SetPrNumber(prNumber).
				SetHeadSha(headSHA).
				SetReason(reason).
				SetUpdatedAt(legacyUnixSeconds(updatedAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate queue block %s#%d: %w", repoName, prNumber, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy queue_blocks: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["repo_locks"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s FROM repo_locks`,
			legacyColumn(cols, "repo", "''"),
			legacyColumn(cols, "owner", "''"),
			legacyColumn(cols, "expires_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy repo_locks: %w", err)
		}
		for rows.Next() {
			var repoName, owner string
			var expiresAt int64
			if err := rows.Scan(&repoName, &owner, &expiresAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy repo lock: %w", err)
			}
			if _, err := tx.RepoLock.Create().
				SetID(repoName).
				SetOwner(owner).
				SetExpiresAt(legacyUnixSeconds(expiresAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate repo lock %s: %w", repoName, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy repo_locks: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	if cols := tables["jobs"]; len(cols) > 0 {
		query := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM jobs`,
			legacyColumn(cols, "id", "''"),
			legacyColumn(cols, "kind", "''"),
			legacyColumn(cols, "payload", "''"),
			legacyColumn(cols, "dedup_key", "''"),
			legacyColumn(cols, "status", "''"),
			legacyColumn(cols, "attempts", "0"),
			legacyColumn(cols, "available_at", "0"),
			legacyColumn(cols, "lease_until", "0"),
			legacyColumn(cols, "locked_by", "''"),
			legacyColumn(cols, "last_error", "''"),
			legacyColumn(cols, "created_at", "0"),
			legacyColumn(cols, "updated_at", "0"),
		)
		rows, err := oldDB.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read legacy jobs: %w", err)
		}
		for rows.Next() {
			var (
				id, kind, payload, dedupKey, status, lockedBy, lastError string
				attempts, availableAt, leaseUntil, createdAt, updatedAt  int64
			)
			if err := rows.Scan(
				&id,
				&kind,
				&payload,
				&dedupKey,
				&status,
				&attempts,
				&availableAt,
				&leaseUntil,
				&lockedBy,
				&lastError,
				&createdAt,
				&updatedAt,
			); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy job: %w", err)
			}
			if _, err := tx.Job.Create().
				SetID(id).
				SetKind(kind).
				SetPayload(payload).
				SetDedupKey(dedupKey).
				SetStatus(status).
				SetAttempts(int(attempts)).
				SetAvailableAt(legacyUnixNanos(availableAt)).
				SetLeaseUntil(legacyUnixNanos(leaseUntil)).
				SetLockedBy(lockedBy).
				SetLastError(lastError).
				SetCreatedAt(legacyUnixNanos(createdAt)).
				SetUpdatedAt(legacyUnixNanos(updatedAt)).
				Save(ctx); err != nil {
				_ = rows.Close()
				return fmt.Errorf("migrate job %s: %w", id, err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy jobs: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	return nil
}
