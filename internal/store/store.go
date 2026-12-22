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

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db     *sqlx.DB
	driver string
}

type Repo struct {
	FullName               string `db:"repo"`
	Owner                  string `db:"owner"`
	Name                   string `db:"name"`
	InstallationID         int64  `db:"installation_id"`
	DefaultBranch          string `db:"default_branch"`
	DefaultBranchSHA       string `db:"default_branch_sha"`
	UpdatedAt              int64  `db:"updated_at"`
	MigrationState         string `db:"migration_state"`
	MigrationPRNumber      int    `db:"migration_pr_number"`
	MigrationPRURL         string `db:"migration_pr_url"`
	MigrationBranch        string `db:"migration_branch"`
	MigrationLegacySHA     string `db:"migration_legacy_sha"`
	MigrationNextAttemptAt int64  `db:"migration_next_attempt_at"`
	MigrationCreatedAt     int64  `db:"migration_created_at"`
	MigrationLastCheckedAt int64  `db:"migration_last_checked_at"`
	MigrationError         string `db:"migration_error"`
}

const repoColumns = `repo, owner, name, installation_id, default_branch, default_branch_sha, updated_at,
	migration_state, migration_pr_number, migration_pr_url, migration_branch, migration_legacy_sha,
	migration_next_attempt_at, migration_created_at, migration_last_checked_at, migration_error`

type repoColumnDef struct {
	name string
	ddl  string
}

var repoMigrationColumns = []repoColumnDef{
	{"migration_state", `TEXT NOT NULL DEFAULT ''`},
	{"migration_pr_number", `BIGINT NOT NULL DEFAULT 0`},
	{"migration_pr_url", `TEXT NOT NULL DEFAULT ''`},
	{"migration_branch", `TEXT NOT NULL DEFAULT ''`},
	{"migration_legacy_sha", `TEXT NOT NULL DEFAULT ''`},
	{"migration_next_attempt_at", `BIGINT NOT NULL DEFAULT 0`},
	{"migration_created_at", `BIGINT NOT NULL DEFAULT 0`},
	{"migration_last_checked_at", `BIGINT NOT NULL DEFAULT 0`},
	{"migration_error", `TEXT NOT NULL DEFAULT ''`},
}

type QueueEntry struct {
	Repo       string `db:"repo"`
	QueueName  string `db:"queue_name"`
	PRNumber   int    `db:"pr_number"`
	EnqueuedAt int64  `db:"enqueued_at"`
}

type QueueBlock struct {
	Repo      string `db:"repo"`
	PRNumber  int    `db:"pr_number"`
	HeadSHA   string `db:"head_sha"`
	Reason    string `db:"reason"`
	UpdatedAt int64  `db:"updated_at"`
}

func Open(dsn string) (*Store, error) {
	if dsn == "" {
		dsn = "data/maintenance-bot.db"
	}
	driver := "sqlite"
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		driver = "postgres"
	} else {
		dsn = strings.TrimPrefix(dsn, "sqlite://")
		dsn = strings.TrimPrefix(dsn, "file:")
		if dsn != ":memory:" && !strings.HasPrefix(dsn, "file::memory:") {
			if dir := filepath.Dir(dsn); dir != "." && dir != "" {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return nil, fmt.Errorf("create database directory: %w", err)
				}
			}
			dsn = "file:" + dsn + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		}
	}

	db, err := sqlx.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s database: %w", driver, err)
	}
	if driver == "sqlite" {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(10)
	}
	s := &Store{db: db, driver: driver}
	if err := s.ensureSchema(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) rebind(query string) string {
	if s.driver == "postgres" {
		return sqlx.Rebind(sqlx.DOLLAR, query)
	}
	return query
}

func (s *Store) ensureSchema(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS deliveries (
			delivery_id TEXT PRIMARY KEY,
			created_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS repos (
			repo TEXT PRIMARY KEY,
			owner TEXT NOT NULL,
			name TEXT NOT NULL,
			installation_id BIGINT NOT NULL,
			default_branch TEXT NOT NULL,
			default_branch_sha TEXT NOT NULL DEFAULT '',
			updated_at BIGINT NOT NULL,
			migration_state TEXT NOT NULL DEFAULT '',
			migration_pr_number BIGINT NOT NULL DEFAULT 0,
			migration_pr_url TEXT NOT NULL DEFAULT '',
			migration_branch TEXT NOT NULL DEFAULT '',
			migration_legacy_sha TEXT NOT NULL DEFAULT '',
			migration_next_attempt_at BIGINT NOT NULL DEFAULT 0,
			migration_created_at BIGINT NOT NULL DEFAULT 0,
			migration_last_checked_at BIGINT NOT NULL DEFAULT 0,
			migration_error TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS queue_entries (
			repo TEXT NOT NULL,
			queue_name TEXT NOT NULL,
			pr_number BIGINT NOT NULL,
			enqueued_at BIGINT NOT NULL,
			PRIMARY KEY (repo, queue_name, pr_number)
		)`,
		`CREATE TABLE IF NOT EXISTS repo_configs (
			repo TEXT NOT NULL,
			commit_sha TEXT NOT NULL,
			path TEXT NOT NULL,
			content TEXT NOT NULL,
			fetched_at BIGINT NOT NULL,
			PRIMARY KEY (repo, commit_sha, path)
		)`,
		`CREATE TABLE IF NOT EXISTS check_runs (
			repo TEXT NOT NULL,
			head_sha TEXT NOT NULL,
			name TEXT NOT NULL,
			check_run_id BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			PRIMARY KEY (repo, head_sha, name)
		)`,
		`CREATE TABLE IF NOT EXISTS queue_blocks (
			repo TEXT NOT NULL,
			pr_number BIGINT NOT NULL,
			head_sha TEXT NOT NULL,
			reason TEXT NOT NULL,
			updated_at BIGINT NOT NULL,
			PRIMARY KEY (repo, pr_number)
		)`,
		`CREATE TABLE IF NOT EXISTS repo_locks (
			repo TEXT PRIMARY KEY,
			owner TEXT NOT NULL,
			expires_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS jobs (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			payload TEXT NOT NULL,
			dedup_key TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			available_at BIGINT NOT NULL,
			lease_until BIGINT NOT NULL DEFAULT 0,
			locked_by TEXT NOT NULL DEFAULT '',
			last_error TEXT NOT NULL DEFAULT '',
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS jobs_available_idx ON jobs (status, available_at)`,
		`CREATE INDEX IF NOT EXISTS jobs_dedup_idx ON jobs (dedup_key, status)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
	}
	if err := s.ensureRepoMigrationColumns(ctx); err != nil {
		return err
	}
	return nil
}

func (s *Store) ensureRepoMigrationColumns(ctx context.Context) error {
	existing := make(map[string]bool)
	var rows *sql.Rows
	var err error
	if s.driver == "postgres" {
		rows, err = s.db.QueryContext(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'repos'`)
	} else {
		rows, err = s.db.QueryContext(ctx, `PRAGMA table_info(repos)`)
	}
	if err != nil {
		return fmt.Errorf("inspect repos columns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if s.driver == "postgres" {
			if err := rows.Scan(&name); err != nil {
				return fmt.Errorf("scan repos column: %w", err)
			}
		} else {
			var cid, notNull, pk int
			var columnType string
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
				return fmt.Errorf("scan repos column: %w", err)
			}
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate repos columns: %w", err)
	}
	for _, col := range repoMigrationColumns {
		if existing[col.name] {
			continue
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE repos ADD COLUMN %s %s`, col.name, col.ddl)); err != nil {
			return fmt.Errorf("add repos column %s: %w", col.name, err)
		}
	}
	return nil
}

func (s *Store) MarkDelivery(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return true, nil
	}
	res, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO deliveries (delivery_id, created_at) VALUES (?, ?) ON CONFLICT (delivery_id) DO NOTHING`,
	), id, time.Now().Unix())
	if err != nil {
		return false, fmt.Errorf("insert delivery: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delivery rows affected: %w", err)
	}
	return n > 0, nil
}

func (s *Store) CleanupDeliveries(ctx context.Context, olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan).Unix()
	_, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM deliveries WHERE created_at < ?`), cutoff)
	return err
}

func (s *Store) UpsertRepo(ctx context.Context, r Repo) error {
	if r.FullName == "" || r.Owner == "" || r.Name == "" {
		return fmt.Errorf("invalid repo %+v", r)
	}
	if r.DefaultBranch == "" {
		r.DefaultBranch = "master"
	}
	r.UpdatedAt = time.Now().Unix()
	_, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO repos (repo, owner, name, installation_id, default_branch, default_branch_sha, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (repo) DO UPDATE SET
		   owner = excluded.owner,
		   name = excluded.name,
		   installation_id = excluded.installation_id,
		   default_branch = excluded.default_branch,
		   default_branch_sha = CASE WHEN excluded.default_branch_sha <> '' THEN excluded.default_branch_sha ELSE default_branch_sha END,
		   updated_at = excluded.updated_at`,
	), r.FullName, r.Owner, r.Name, r.InstallationID, r.DefaultBranch, r.DefaultBranchSHA, r.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert repo: %w", err)
	}
	return nil
}

func (s *Store) UpdateRepoDefaultBranchSHA(ctx context.Context, fullName, sha string) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`UPDATE repos SET default_branch_sha = ?, updated_at = ? WHERE repo = ?`,
	), sha, time.Now().Unix(), fullName)
	if err != nil {
		return fmt.Errorf("update repo default branch sha: %w", err)
	}
	return nil
}

func (s *Store) GetRepo(ctx context.Context, fullName string) (*Repo, error) {
	var r Repo
	err := s.db.GetContext(ctx, &r, s.rebind(
		`SELECT `+repoColumns+` FROM repos WHERE repo = ?`,
	), fullName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get repo: %w", err)
	}
	return &r, nil
}

func (s *Store) ListRepos(ctx context.Context) ([]Repo, error) {
	var repos []Repo
	err := s.db.SelectContext(ctx, &repos, `SELECT `+repoColumns+` FROM repos`)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	return repos, nil
}

func (s *Store) ListIdleRepos(ctx context.Context, cutoff int64) ([]Repo, error) {
	var repos []Repo
	err := s.db.SelectContext(ctx, &repos, s.rebind(
		`SELECT `+repoColumns+` FROM repos WHERE updated_at <= ?`,
	), cutoff)
	if err != nil {
		return nil, fmt.Errorf("list idle repos: %w", err)
	}
	return repos, nil
}

func (s *Store) UpdateRepoMigration(ctx context.Context, r Repo) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`UPDATE repos SET
		   migration_state = ?, migration_pr_number = ?, migration_pr_url = ?, migration_branch = ?,
		   migration_legacy_sha = ?, migration_next_attempt_at = ?, migration_created_at = ?,
		   migration_last_checked_at = ?, migration_error = ?
		 WHERE repo = ?`,
	), r.MigrationState, r.MigrationPRNumber, r.MigrationPRURL, r.MigrationBranch,
		r.MigrationLegacySHA, r.MigrationNextAttemptAt, r.MigrationCreatedAt,
		r.MigrationLastCheckedAt, r.MigrationError, r.FullName)
	if err != nil {
		return fmt.Errorf("update repo migration: %w", err)
	}
	return nil
}

func (s *Store) ListReposDueForMigrationCreate(ctx context.Context, now int64) ([]Repo, error) {
	var repos []Repo
	err := s.db.SelectContext(ctx, &repos, s.rebind(
		`SELECT `+repoColumns+` FROM repos
		 WHERE migration_state IN ('not_created', 'creating') AND migration_next_attempt_at <= ?
		 ORDER BY migration_next_attempt_at, repo LIMIT 20`,
	), now)
	if err != nil {
		return nil, fmt.Errorf("list repos due for migration: %w", err)
	}
	return repos, nil
}

func (s *Store) ListReposDueForMigrationCheck(ctx context.Context, now int64, limit int) ([]Repo, error) {
	if limit <= 0 {
		limit = 10
	}
	var repos []Repo
	err := s.db.SelectContext(ctx, &repos, s.rebind(
		`SELECT `+repoColumns+` FROM repos
		 WHERE migration_state = 'open' AND migration_next_attempt_at <= ?
		 ORDER BY migration_next_attempt_at, repo LIMIT ?`,
	), now, limit)
	if err != nil {
		return nil, fmt.Errorf("list repos due for migration check: %w", err)
	}
	return repos, nil
}

func (s *Store) LatestMigrationCreatedAt(ctx context.Context) (int64, error) {
	var latest int64
	err := s.db.GetContext(ctx, &latest, `SELECT COALESCE(MAX(migration_created_at), 0) FROM repos`)
	if err != nil {
		return 0, fmt.Errorf("latest migration created at: %w", err)
	}
	return latest, nil
}

func (s *Store) TouchRepo(ctx context.Context, fullName string) error {
	if _, err := s.db.ExecContext(ctx, s.rebind(
		`UPDATE repos SET updated_at = ? WHERE repo = ?`,
	), time.Now().Unix(), fullName); err != nil {
		return fmt.Errorf("touch repo: %w", err)
	}
	return nil
}

func (s *Store) GetQueueBlock(ctx context.Context, repo string, pr int) (*QueueBlock, bool, error) {
	var block QueueBlock
	err := s.db.GetContext(ctx, &block, s.rebind(
		`SELECT repo, pr_number, head_sha, reason, updated_at FROM queue_blocks WHERE repo = ? AND pr_number = ?`,
	), repo, pr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get queue block: %w", err)
	}
	return &block, true, nil
}

func (s *Store) SetQueueBlock(ctx context.Context, repo string, pr int, headSHA, reason string) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO queue_blocks (repo, pr_number, head_sha, reason, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (repo, pr_number) DO UPDATE SET
		   head_sha = excluded.head_sha,
		   reason = excluded.reason,
		   updated_at = excluded.updated_at`,
	), repo, pr, headSHA, reason, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("set queue block: %w", err)
	}
	return nil
}

func (s *Store) ClearQueueBlock(ctx context.Context, repo string, pr int) error {
	if _, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM queue_blocks WHERE repo = ? AND pr_number = ?`,
	), repo, pr); err != nil {
		return fmt.Errorf("clear queue block: %w", err)
	}
	return nil
}

func (s *Store) AcquireRepoLock(ctx context.Context, repo, owner string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = time.Minute
	}
	now := time.Now()
	if _, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM repo_locks WHERE repo = ? AND expires_at <= ?`,
	), repo, now.Unix()); err != nil {
		return false, fmt.Errorf("delete expired repo lock: %w", err)
	}
	res, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO repo_locks (repo, owner, expires_at) VALUES (?, ?, ?)
		 ON CONFLICT (repo) DO NOTHING`,
	), repo, owner, now.Add(ttl).Unix())
	if err != nil {
		return false, fmt.Errorf("acquire repo lock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) ReleaseRepoLock(ctx context.Context, repo, owner string) error {
	if _, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM repo_locks WHERE repo = ? AND owner = ?`,
	), repo, owner); err != nil {
		return fmt.Errorf("release repo lock: %w", err)
	}
	return nil
}

func (s *Store) Enqueue(ctx context.Context, repo, queue string, pr int, at time.Time) (bool, error) {
	if at.IsZero() {
		at = time.Now()
	}
	res, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO queue_entries (repo, queue_name, pr_number, enqueued_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (repo, queue_name, pr_number) DO NOTHING`,
	), repo, queue, pr, at.UnixNano())
	if err != nil {
		return false, fmt.Errorf("enqueue: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) Dequeue(ctx context.Context, repo, queue string, pr int) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM queue_entries WHERE repo = ? AND queue_name = ? AND pr_number = ?`,
	), repo, queue, pr)
	if err != nil {
		return fmt.Errorf("dequeue: %w", err)
	}
	return nil
}

func (s *Store) RemovePR(ctx context.Context, repo string, pr int) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM queue_entries WHERE repo = ? AND pr_number = ?`,
	), repo, pr)
	if err != nil {
		return fmt.Errorf("remove PR from queues: %w", err)
	}
	return nil
}

func (s *Store) ListPRQueueEntries(ctx context.Context, repo string, pr int) ([]QueueEntry, error) {
	var entries []QueueEntry
	err := s.db.SelectContext(ctx, &entries, s.rebind(
		`SELECT repo, queue_name, pr_number, enqueued_at FROM queue_entries
		 WHERE repo = ? AND pr_number = ? ORDER BY queue_name`,
	), repo, pr)
	if err != nil {
		return nil, fmt.Errorf("list PR queue entries: %w", err)
	}
	return entries, nil
}

func (s *Store) DeleteRepos(ctx context.Context, fullNames []string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete repos tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, fullName := range fullNames {
		if fullName == "" {
			continue
		}
		for _, table := range []string{"queue_entries", "queue_blocks", "repo_configs", "check_runs", "repo_locks"} {
			if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM "+table+" WHERE repo = ?"), fullName); err != nil {
				return fmt.Errorf("delete %s rows for %s: %w", table, fullName, err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM repos WHERE repo = ?"), fullName); err != nil {
			return fmt.Errorf("delete repo %s: %w", fullName, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete repos: %w", err)
	}
	return nil
}

func (s *Store) DeleteReposByInstallation(ctx context.Context, installationID int64) error {
	var names []string
	if err := s.db.SelectContext(ctx, &names, s.rebind("SELECT repo FROM repos WHERE installation_id = ?"), installationID); err != nil {
		return fmt.Errorf("list repos for installation %d: %w", installationID, err)
	}
	return s.DeleteRepos(ctx, names)
}

func (s *Store) GetCheckRunID(ctx context.Context, repo, headSHA, name string) (int64, bool, error) {
	var id int64
	err := s.db.GetContext(ctx, &id, s.rebind(
		`SELECT check_run_id FROM check_runs WHERE repo = ? AND head_sha = ? AND name = ?`,
	), repo, headSHA, name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get check run id: %w", err)
	}
	return id, true, nil
}

func (s *Store) CleanupCheckRuns(ctx context.Context, olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan).Unix()
	if _, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM check_runs WHERE updated_at < ?`), cutoff); err != nil {
		return fmt.Errorf("cleanup check runs: %w", err)
	}
	return nil
}

func (s *Store) SaveCheckRunID(ctx context.Context, repo, headSHA, name string, id int64) error {
	_, err := s.db.ExecContext(ctx, s.rebind(
		`INSERT INTO check_runs (repo, head_sha, name, check_run_id, updated_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (repo, head_sha, name) DO UPDATE SET check_run_id = excluded.check_run_id, updated_at = excluded.updated_at`,
	), repo, headSHA, name, id, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("save check run id: %w", err)
	}
	return nil
}

func (s *Store) ListQueueEntries(ctx context.Context, repo, queue string) ([]QueueEntry, error) {
	var entries []QueueEntry
	err := s.db.SelectContext(ctx, &entries, s.rebind(
		`SELECT repo, queue_name, pr_number, enqueued_at FROM queue_entries
		 WHERE repo = ? AND queue_name = ? ORDER BY enqueued_at ASC, pr_number ASC`,
	), repo, queue)
	if err != nil {
		return nil, fmt.Errorf("list queue entries: %w", err)
	}
	return entries, nil
}

func (s *Store) ListQueueNames(ctx context.Context, repo string) ([]string, error) {
	var names []string
	err := s.db.SelectContext(ctx, &names, s.rebind(
		`SELECT DISTINCT queue_name FROM queue_entries WHERE repo = ? ORDER BY queue_name`,
	), repo)
	if err != nil {
		return nil, fmt.Errorf("list queue names: %w", err)
	}
	return names, nil
}

func (s *Store) GetConfigCache(ctx context.Context, repo, sha, path string) (string, bool, error) {
	var content string
	err := s.db.GetContext(ctx, &content, s.rebind(
		`SELECT content FROM repo_configs WHERE repo = ? AND commit_sha = ? AND path = ?`,
	), repo, sha, path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get config cache: %w", err)
	}
	return content, true, nil
}

func (s *Store) PutConfigCache(ctx context.Context, repo, sha, path, content string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin config cache tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, s.rebind(
		`INSERT INTO repo_configs (repo, commit_sha, path, content, fetched_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (repo, commit_sha, path) DO UPDATE SET content = excluded.content, fetched_at = excluded.fetched_at`,
	), repo, sha, path, content, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("put config cache: %w", err)
	}
	_, err = tx.ExecContext(ctx, s.rebind(
		`DELETE FROM repo_configs WHERE repo = ? AND path = ? AND commit_sha <> ?`,
	), repo, path, sha)
	if err != nil {
		return fmt.Errorf("prune config cache: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit config cache: %w", err)
	}
	return nil
}
