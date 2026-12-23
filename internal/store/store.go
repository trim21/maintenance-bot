package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"

	"github.com/trim21/maintenance-bot/internal/store/ent"
	"github.com/trim21/maintenance-bot/internal/store/ent/checkrun"
	"github.com/trim21/maintenance-bot/internal/store/ent/delivery"
	"github.com/trim21/maintenance-bot/internal/store/ent/queueblock"
	"github.com/trim21/maintenance-bot/internal/store/ent/queueentry"
	"github.com/trim21/maintenance-bot/internal/store/ent/repo"
	"github.com/trim21/maintenance-bot/internal/store/ent/repoconfig"
	"github.com/trim21/maintenance-bot/internal/store/ent/repolock"
)

var ErrNotFound = errors.New("not found")

const (
	defaultDatabasePath = "data/maintenance-bot.v2.db"
)

type Store struct {
	client *ent.Client
	driver string
}

type Repo struct {
	FullName               string
	Owner                  string
	Name                   string
	InstallationID         int64
	DefaultBranch          string
	DefaultBranchSHA       string
	UpdatedAt              time.Time
	MigrationState         string
	MigrationPRNumber      int
	MigrationPRURL         string
	MigrationBranch        string
	MigrationLegacySHA     string
	MigrationNextAttemptAt time.Time
	MigrationCreatedAt     time.Time
	MigrationLastCheckedAt time.Time
	MigrationError         string
}

type QueueEntry struct {
	Repo         string
	QueueName    string
	PRNumber     int
	HeadSHA      string
	RollbackSHA  string
	MergeHeadSHA string
	EnqueuedAt   time.Time
}

type QueueBlock struct {
	Repo      string
	PRNumber  int
	HeadSHA   string
	Reason    string
	UpdatedAt time.Time
}

func Open(dsn string) (*Store, error) {
	if dsn == "" {
		dsn = defaultDatabasePath
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return openPostgres(dsn)
	}
	return openSQLite(dsn)
}

func openSQLite(dsn string) (*Store, error) {
	dsn = strings.TrimPrefix(dsn, "sqlite://")
	dsn = strings.TrimPrefix(dsn, "file:")
	path, query, _ := strings.Cut(dsn, "?")
	var connDSN string
	if path == ":memory:" {
		params := make([]string, 0, 3)
		if query != "" {
			params = append(params, query)
		}
		params = append(params, "_fk=1", "_timezone=UTC", "_time_format=sqlite")
		connDSN = "file::memory:?" + strings.Join(params, "&")
	} else {
		if dir := filepath.Dir(path); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create database directory: %w", err)
			}
		}
		connDSN = sqliteDSN(path, query, true)
	}

	db, err := sql.Open("sqlite", connDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	if err := client.Schema.Create(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{client: client, driver: "sqlite"}, nil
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

func openPostgres(dsn string) (*Store, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres database: %w", err)
	}
	db.SetMaxOpenConns(10)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	if err := ensureNotLegacyPostgres(context.Background(), db); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.Schema.Create(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{client: client, driver: "postgres"}, nil
}

func sqliteDSN(path, existingQuery string, wal bool) string {
	q, err := url.ParseQuery(existingQuery)
	if err != nil {
		q = url.Values{}
	}
	q.Set("_fk", "1")
	q.Set("_timezone", "UTC")
	q.Set("_time_format", "sqlite")
	if wal {
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(WAL)")
	}
	return "file:" + path + "?" + q.Encode()
}

func (s *Store) Close() error {
	return s.client.Close()
}

func (s *Store) rebind(query string) string {
	if s.driver != "postgres" {
		return query
	}
	var b strings.Builder
	n := 1
	for _, r := range query {
		if r == '?' {
			fmt.Fprintf(&b, "$%d", n)
			n++
		} else {
			_, _ = b.WriteRune(r)
		}
	}
	return b.String()
}

func repoFromEnt(e *ent.Repo) Repo {
	return Repo{
		FullName:               e.ID,
		Owner:                  e.Owner,
		Name:                   e.Name,
		InstallationID:         e.InstallationID,
		DefaultBranch:          e.DefaultBranch,
		DefaultBranchSHA:       e.DefaultBranchSha,
		UpdatedAt:              e.UpdatedAt,
		MigrationState:         e.MigrationState,
		MigrationPRNumber:      e.MigrationPrNumber,
		MigrationPRURL:         e.MigrationPrURL,
		MigrationBranch:        e.MigrationBranch,
		MigrationLegacySHA:     e.MigrationLegacySha,
		MigrationNextAttemptAt: e.MigrationNextAttemptAt,
		MigrationCreatedAt:     e.MigrationCreatedAt,
		MigrationLastCheckedAt: e.MigrationLastCheckedAt,
		MigrationError:         e.MigrationError,
	}
}

func reposFromEnt(entities []*ent.Repo) []Repo {
	repos := make([]Repo, 0, len(entities))
	for _, e := range entities {
		repos = append(repos, repoFromEnt(e))
	}
	return repos
}

func queueEntryFromEnt(e *ent.QueueEntry) QueueEntry {
	return QueueEntry{
		Repo:         e.Repo,
		QueueName:    e.QueueName,
		PRNumber:     e.PrNumber,
		HeadSHA:      e.HeadSha,
		RollbackSHA:  e.RollbackSha,
		MergeHeadSHA: e.MergeHeadSha,
		EnqueuedAt:   e.EnqueuedAt,
	}
}

func queueBlockFromEnt(e *ent.QueueBlock) QueueBlock {
	return QueueBlock{
		Repo:      e.Repo,
		PRNumber:  e.PrNumber,
		HeadSHA:   e.HeadSha,
		Reason:    e.Reason,
		UpdatedAt: e.UpdatedAt,
	}
}

func (s *Store) MarkDelivery(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return true, nil
	}
	res, err := s.client.ExecContext(ctx, s.rebind(
		`INSERT INTO deliveries (id, created_at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`,
	), id, time.Now())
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
	cutoff := time.Now().Add(-olderThan)
	if _, err := s.client.Delivery.Delete().Where(delivery.CreatedAtLT(cutoff)).Exec(ctx); err != nil {
		return fmt.Errorf("cleanup deliveries: %w", err)
	}
	return nil
}

func (s *Store) UpsertRepo(ctx context.Context, r Repo) error {
	return upsertRepo(ctx, s.client.Repo, r)
}

func upsertRepo(ctx context.Context, c *ent.RepoClient, r Repo) error {
	if r.FullName == "" || r.Owner == "" || r.Name == "" {
		return fmt.Errorf("invalid repo %+v", r)
	}
	if r.DefaultBranch == "" {
		r.DefaultBranch = "master"
	}
	r.UpdatedAt = time.Now()
	err := c.Create().
		SetID(r.FullName).
		SetOwner(r.Owner).
		SetName(r.Name).
		SetInstallationID(r.InstallationID).
		SetDefaultBranch(r.DefaultBranch).
		SetDefaultBranchSha(r.DefaultBranchSHA).
		SetUpdatedAt(r.UpdatedAt).
		SetMigrationNextAttemptAt(time.Time{}).
		SetMigrationCreatedAt(time.Time{}).
		SetMigrationLastCheckedAt(time.Time{}).
		OnConflictColumns(repo.FieldID).
		Update(func(u *ent.RepoUpsert) {
			u.UpdateOwner()
			u.UpdateName()
			u.UpdateInstallationID()
			u.UpdateDefaultBranch()
			u.Set(repo.FieldDefaultBranchSha, entsql.Expr("CASE WHEN excluded.default_branch_sha <> '' THEN excluded.default_branch_sha ELSE default_branch_sha END"))
			u.UpdateUpdatedAt()
		}).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("upsert repo: %w", err)
	}
	return nil
}

func (s *Store) UpdateRepoDefaultBranchSHA(ctx context.Context, fullName, sha string) error {
	if _, err := s.client.Repo.Update().
		Where(repo.IDEQ(fullName)).
		SetDefaultBranchSha(sha).
		SetUpdatedAt(time.Now()).
		Save(ctx); err != nil {
		return fmt.Errorf("update repo default branch sha: %w", err)
	}
	return nil
}

func (s *Store) GetRepo(ctx context.Context, fullName string) (*Repo, error) {
	e, err := s.client.Repo.Query().Where(repo.IDEQ(fullName)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get repo: %w", err)
	}
	r := repoFromEnt(e)
	return &r, nil
}

func (s *Store) ListRepos(ctx context.Context) ([]Repo, error) {
	entities, err := s.client.Repo.Query().All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	return reposFromEnt(entities), nil
}

func (s *Store) ListIdleRepos(ctx context.Context, cutoff time.Time) ([]Repo, error) {
	entities, err := s.client.Repo.Query().Where(repo.UpdatedAtLTE(cutoff)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list idle repos: %w", err)
	}
	return reposFromEnt(entities), nil
}

func (s *Store) UpdateRepoMigration(ctx context.Context, r Repo) error {
	if _, err := s.client.Repo.Update().
		Where(repo.IDEQ(r.FullName)).
		SetMigrationState(r.MigrationState).
		SetMigrationPrNumber(r.MigrationPRNumber).
		SetMigrationPrURL(r.MigrationPRURL).
		SetMigrationBranch(r.MigrationBranch).
		SetMigrationLegacySha(r.MigrationLegacySHA).
		SetMigrationNextAttemptAt(r.MigrationNextAttemptAt).
		SetMigrationCreatedAt(r.MigrationCreatedAt).
		SetMigrationLastCheckedAt(r.MigrationLastCheckedAt).
		SetMigrationError(r.MigrationError).
		Save(ctx); err != nil {
		return fmt.Errorf("update repo migration: %w", err)
	}
	return nil
}

func (s *Store) ListReposForMigrationCreate(ctx context.Context) ([]Repo, error) {
	entities, err := s.client.Repo.Query().
		Where(repo.MigrationStateIn("", "not_created", "creating")).
		Order(repo.ByID()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repos for migration create: %w", err)
	}
	return reposFromEnt(entities), nil
}

func (s *Store) ListReposDueForMigrationCheck(ctx context.Context, now time.Time, limit int) ([]Repo, error) {
	if limit <= 0 {
		limit = 10
	}
	entities, err := s.client.Repo.Query().
		Where(repo.MigrationStateEQ("open"), repo.MigrationNextAttemptAtLTE(now)).
		Order(repo.ByMigrationNextAttemptAt(), repo.ByID()).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repos due for migration check: %w", err)
	}
	return reposFromEnt(entities), nil
}

func (s *Store) LatestMigrationCreatedAt(ctx context.Context) (time.Time, error) {
	e, err := s.client.Repo.Query().
		Order(repo.ByMigrationCreatedAt(entsql.OrderDesc())).
		First(ctx)
	if ent.IsNotFound(err) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("latest migration created at: %w", err)
	}
	return e.MigrationCreatedAt, nil
}

func (s *Store) TouchRepo(ctx context.Context, fullName string) error {
	if _, err := s.client.Repo.Update().
		Where(repo.IDEQ(fullName)).
		SetUpdatedAt(time.Now()).
		Save(ctx); err != nil {
		return fmt.Errorf("touch repo: %w", err)
	}
	return nil
}

func (s *Store) GetQueueBlock(ctx context.Context, repoName string, pr int) (*QueueBlock, bool, error) {
	e, err := s.client.QueueBlock.Query().
		Where(queueblock.RepoEQ(repoName), queueblock.PrNumberEQ(pr)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get queue block: %w", err)
	}
	block := queueBlockFromEnt(e)
	return &block, true, nil
}

func (s *Store) SetQueueBlock(ctx context.Context, repoName string, pr int, headSHA, reason string) error {
	now := time.Now()
	err := s.client.QueueBlock.Create().
		SetRepo(repoName).
		SetPrNumber(pr).
		SetHeadSha(headSHA).
		SetReason(reason).
		SetUpdatedAt(now).
		OnConflictColumns(queueblock.FieldRepo, queueblock.FieldPrNumber).
		Update(func(u *ent.QueueBlockUpsert) {
			u.SetHeadSha(headSHA)
			u.SetReason(reason)
			u.SetUpdatedAt(now)
		}).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("set queue block: %w", err)
	}
	return nil
}

func (s *Store) ClearQueueBlock(ctx context.Context, repoName string, pr int) error {
	if _, err := s.client.QueueBlock.Delete().
		Where(queueblock.RepoEQ(repoName), queueblock.PrNumberEQ(pr)).
		Exec(ctx); err != nil {
		return fmt.Errorf("clear queue block: %w", err)
	}
	return nil
}

func (s *Store) AcquireRepoLock(ctx context.Context, repoName, owner string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = time.Minute
	}
	now := time.Now()
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, fmt.Errorf("begin acquire repo lock tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.RepoLock.Delete().
		Where(repolock.IDEQ(repoName), repolock.ExpiresAtLTE(now)).
		Exec(ctx); err != nil {
		return false, fmt.Errorf("delete expired repo lock: %w", err)
	}
	res, err := tx.ExecContext(ctx, s.rebind(
		`INSERT INTO repo_locks (id, owner, expires_at) VALUES (?, ?, ?) ON CONFLICT (id) DO NOTHING`,
	), repoName, owner, now.Add(ttl))
	if err != nil {
		return false, fmt.Errorf("acquire repo lock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit acquire repo lock: %w", err)
	}
	return n > 0, nil
}

func (s *Store) ReleaseRepoLock(ctx context.Context, repoName, owner string) error {
	if _, err := s.client.RepoLock.Delete().
		Where(repolock.IDEQ(repoName), repolock.OwnerEQ(owner)).
		Exec(ctx); err != nil {
		return fmt.Errorf("release repo lock: %w", err)
	}
	return nil
}

func (s *Store) Enqueue(ctx context.Context, repoName, queue string, pr int, at time.Time, headSHA ...string) (bool, error) {
	if at.IsZero() {
		at = time.Now()
	}
	head := ""
	if len(headSHA) > 0 {
		head = headSHA[0]
	}
	res, err := s.client.ExecContext(ctx, s.rebind(
		`INSERT INTO queue_entries (repo, queue_name, pr_number, head_sha, enqueued_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (repo, queue_name, pr_number) DO NOTHING`,
	), repoName, queue, pr, head, at)
	if err != nil {
		return false, fmt.Errorf("enqueue: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) SetQueueEntryRollback(ctx context.Context, repoName, queue string, pr int, rollbackSHA, mergeHeadSHA string) error {
	if _, err := s.client.QueueEntry.Update().
		Where(queueentry.RepoEQ(repoName), queueentry.QueueNameEQ(queue), queueentry.PrNumberEQ(pr)).
		SetRollbackSha(rollbackSHA).
		SetMergeHeadSha(mergeHeadSHA).
		Save(ctx); err != nil {
		return fmt.Errorf("update queue entry rollback: %w", err)
	}
	return nil
}

func (s *Store) Dequeue(ctx context.Context, repoName, queue string, pr int) error {
	if _, err := s.client.QueueEntry.Delete().
		Where(queueentry.RepoEQ(repoName), queueentry.QueueNameEQ(queue), queueentry.PrNumberEQ(pr)).
		Exec(ctx); err != nil {
		return fmt.Errorf("dequeue: %w", err)
	}
	return nil
}

func (s *Store) RemovePR(ctx context.Context, repoName string, pr int) error {
	if _, err := s.client.QueueEntry.Delete().
		Where(queueentry.RepoEQ(repoName), queueentry.PrNumberEQ(pr)).
		Exec(ctx); err != nil {
		return fmt.Errorf("remove PR from queues: %w", err)
	}
	return nil
}

func (s *Store) ListPRQueueEntries(ctx context.Context, repoName string, pr int) ([]QueueEntry, error) {
	entities, err := s.client.QueueEntry.Query().
		Where(queueentry.RepoEQ(repoName), queueentry.PrNumberEQ(pr)).
		Order(queueentry.ByQueueName()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list PR queue entries: %w", err)
	}
	entries := make([]QueueEntry, 0, len(entities))
	for _, e := range entities {
		entries = append(entries, queueEntryFromEnt(e))
	}
	return entries, nil
}

func (s *Store) DeleteRepos(ctx context.Context, fullNames []string) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin delete repos tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, fullName := range fullNames {
		if fullName == "" {
			continue
		}
		if _, err := tx.QueueEntry.Delete().Where(queueentry.RepoEQ(fullName)).Exec(ctx); err != nil {
			return fmt.Errorf("delete queue_entries rows for %s: %w", fullName, err)
		}
		if _, err := tx.QueueBlock.Delete().Where(queueblock.RepoEQ(fullName)).Exec(ctx); err != nil {
			return fmt.Errorf("delete queue_blocks rows for %s: %w", fullName, err)
		}
		if _, err := tx.RepoConfig.Delete().Where(repoconfig.RepoEQ(fullName)).Exec(ctx); err != nil {
			return fmt.Errorf("delete repo_configs rows for %s: %w", fullName, err)
		}
		if _, err := tx.CheckRun.Delete().Where(checkrun.RepoEQ(fullName)).Exec(ctx); err != nil {
			return fmt.Errorf("delete check_runs rows for %s: %w", fullName, err)
		}
		if _, err := tx.RepoLock.Delete().Where(repolock.IDEQ(fullName)).Exec(ctx); err != nil {
			return fmt.Errorf("delete repo_locks rows for %s: %w", fullName, err)
		}
		if _, err := tx.Repo.Delete().Where(repo.IDEQ(fullName)).Exec(ctx); err != nil {
			return fmt.Errorf("delete repo %s: %w", fullName, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete repos: %w", err)
	}
	return nil
}

func (s *Store) DeleteReposByInstallation(ctx context.Context, installationID int64) error {
	entities, err := s.client.Repo.Query().Where(repo.InstallationIDEQ(installationID)).All(ctx)
	if err != nil {
		return fmt.Errorf("list repos for installation %d: %w", installationID, err)
	}
	names := make([]string, 0, len(entities))
	for _, e := range entities {
		names = append(names, e.ID)
	}
	return s.DeleteRepos(ctx, names)
}

func (s *Store) GetCheckRunID(ctx context.Context, repoName, headSHA, name string) (int64, bool, error) {
	e, err := s.client.CheckRun.Query().
		Where(checkrun.RepoEQ(repoName), checkrun.HeadShaEQ(headSHA), checkrun.NameEQ(name)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get check run id: %w", err)
	}
	return e.CheckRunID, true, nil
}

func (s *Store) CleanupCheckRuns(ctx context.Context, olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan)
	if _, err := s.client.CheckRun.Delete().Where(checkrun.UpdatedAtLT(cutoff)).Exec(ctx); err != nil {
		return fmt.Errorf("cleanup check runs: %w", err)
	}
	return nil
}

func (s *Store) SaveCheckRunID(ctx context.Context, repoName, headSHA, name string, id int64) error {
	now := time.Now()
	err := s.client.CheckRun.Create().
		SetRepo(repoName).
		SetHeadSha(headSHA).
		SetName(name).
		SetCheckRunID(id).
		SetUpdatedAt(now).
		OnConflictColumns(checkrun.FieldRepo, checkrun.FieldHeadSha, checkrun.FieldName).
		Update(func(u *ent.CheckRunUpsert) {
			u.SetCheckRunID(id)
			u.SetUpdatedAt(now)
		}).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("save check run id: %w", err)
	}
	return nil
}

func (s *Store) ListQueueEntries(ctx context.Context, repoName, queue string) ([]QueueEntry, error) {
	entities, err := s.client.QueueEntry.Query().
		Where(queueentry.RepoEQ(repoName), queueentry.QueueNameEQ(queue)).
		Order(queueentry.ByEnqueuedAt(), queueentry.ByPrNumber()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list queue entries: %w", err)
	}
	entries := make([]QueueEntry, 0, len(entities))
	for _, e := range entities {
		entries = append(entries, queueEntryFromEnt(e))
	}
	return entries, nil
}

func (s *Store) ListQueueHeads(ctx context.Context, repoName string) ([]QueueEntry, error) {
	entities, err := s.client.QueueEntry.Query().
		Where(queueentry.RepoEQ(repoName)).
		Order(queueentry.ByQueueName(), queueentry.ByEnqueuedAt(), queueentry.ByPrNumber()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list queue heads: %w", err)
	}
	heads := make([]QueueEntry, 0)
	seen := make(map[string]struct{})
	for _, e := range entities {
		if _, ok := seen[e.QueueName]; ok {
			continue
		}
		seen[e.QueueName] = struct{}{}
		heads = append(heads, queueEntryFromEnt(e))
	}
	return heads, nil
}

func (s *Store) ListQueueNames(ctx context.Context, repoName string) ([]string, error) {
	entities, err := s.client.QueueEntry.Query().
		Where(queueentry.RepoEQ(repoName)).
		Order(queueentry.ByQueueName()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list queue names: %w", err)
	}
	names := make([]string, 0)
	seen := make(map[string]struct{})
	for _, e := range entities {
		if _, ok := seen[e.QueueName]; ok {
			continue
		}
		seen[e.QueueName] = struct{}{}
		names = append(names, e.QueueName)
	}
	return names, nil
}

func (s *Store) GetConfigCache(ctx context.Context, repoName, sha, path string) (string, bool, error) {
	e, err := s.client.RepoConfig.Query().
		Where(repoconfig.RepoEQ(repoName), repoconfig.CommitShaEQ(sha), repoconfig.PathEQ(path)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get config cache: %w", err)
	}
	return e.Content, true, nil
}

func (s *Store) PutConfigCache(ctx context.Context, repoName, sha, path, content string) error {
	now := time.Now()
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin config cache tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.RepoConfig.Create().
		SetRepo(repoName).
		SetCommitSha(sha).
		SetPath(path).
		SetContent(content).
		SetFetchedAt(now).
		OnConflictColumns(repoconfig.FieldRepo, repoconfig.FieldCommitSha, repoconfig.FieldPath).
		Update(func(u *ent.RepoConfigUpsert) {
			u.SetContent(content)
			u.SetFetchedAt(now)
		}).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("put config cache: %w", err)
	}
	if _, err := tx.RepoConfig.Delete().
		Where(repoconfig.RepoEQ(repoName), repoconfig.PathEQ(path), repoconfig.CommitShaNEQ(sha)).
		Exec(ctx); err != nil {
		return fmt.Errorf("prune config cache: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit config cache: %w", err)
	}
	return nil
}
