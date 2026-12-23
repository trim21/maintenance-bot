package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/trim21/maintenance-bot/internal/store/ent/repolock"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func mustExec(t *testing.T, st *Store, query string, args ...any) {
	t.Helper()
	if _, err := st.client.ExecContext(context.Background(), st.rebind(query), args...); err != nil {
		t.Fatal(err)
	}
}

func TestRepoMigrationStateStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 7}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	repo.MigrationState = "not_created"
	repo.MigrationPRNumber = 12
	repo.MigrationPRURL = "https://github.com/o/r/pull/12"
	repo.MigrationBranch = "ci/maintenance-bot-migrate-config"
	repo.MigrationLegacySHA = "legacy-sha"
	repo.MigrationNextAttemptAt = time.Unix(100, 0)
	repo.MigrationCreatedAt = time.Unix(90, 0)
	repo.MigrationLastCheckedAt = time.Unix(95, 0)
	repo.MigrationError = "retry later"
	if err := st.UpdateRepoMigration(ctx, repo); err != nil {
		t.Fatalf("UpdateRepoMigration: %v", err)
	}
	got, err := st.GetRepo(ctx, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != "not_created" || got.MigrationPRNumber != 12 || got.MigrationPRURL != repo.MigrationPRURL ||
		got.MigrationBranch != repo.MigrationBranch || got.MigrationLegacySHA != "legacy-sha" ||
		!got.MigrationNextAttemptAt.Equal(repo.MigrationNextAttemptAt) ||
		!got.MigrationCreatedAt.Equal(repo.MigrationCreatedAt) ||
		!got.MigrationLastCheckedAt.Equal(repo.MigrationLastCheckedAt) ||
		got.MigrationError != "retry later" {
		t.Fatalf("migration fields = %+v", got)
	}
	due, err := st.ListReposForMigrationCreate(ctx)
	if err != nil || len(due) != 1 || due[0].FullName != "o/r" {
		t.Fatalf("create candidates = %+v, %v", due, err)
	}
	latest, err := st.LatestMigrationCreatedAt(ctx)
	if err != nil || !latest.Equal(repo.MigrationCreatedAt) {
		t.Fatalf("latest created = %v, %v", latest, err)
	}
	got.MigrationState = "open"
	got.MigrationNextAttemptAt = time.Unix(200, 0)
	if err := st.UpdateRepoMigration(ctx, *got); err != nil {
		t.Fatal(err)
	}
	checks, err := st.ListReposDueForMigrationCheck(ctx, time.Unix(200, 0), 10)
	if err != nil || len(checks) != 1 || checks[0].MigrationPRNumber != 12 {
		t.Fatalf("due check = %+v, %v", checks, err)
	}
}

func TestRepoAndQueueStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	repo := Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", InstallationID: 42, DefaultBranchSHA: "sha-1"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	got, err := st.GetRepo(ctx, "trim21/demo")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if got.InstallationID != 42 || got.DefaultBranch != "master" || got.DefaultBranchSHA != "sha-1" || got.Owner != "trim21" || got.Name != "demo" {
		t.Fatalf("GetRepo = %+v", got)
	}
	repo.DefaultBranch = "main"
	repo.InstallationID = 43
	repo.DefaultBranchSHA = "" // empty SHA must preserve existing value
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo update: %v", err)
	}
	got, _ = st.GetRepo(ctx, "trim21/demo")
	if got.DefaultBranch != "main" || got.InstallationID != 43 || got.DefaultBranchSHA != "sha-1" {
		t.Fatalf("updated repo = %+v", got)
	}
	if err := st.UpdateRepoDefaultBranchSHA(ctx, "trim21/demo", "sha-2"); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetRepo(ctx, "trim21/demo")
	if got.DefaultBranchSHA != "sha-2" {
		t.Fatalf("default branch sha = %q", got.DefaultBranchSHA)
	}
	repos, err := st.ListRepos(ctx)
	if err != nil || len(repos) != 1 {
		t.Fatalf("ListRepos = %+v, %v", repos, err)
	}
	if err := st.UpsertRepo(ctx, Repo{}); err == nil {
		t.Fatal("expected invalid repo error")
	}
	if _, err := st.GetRepo(ctx, "nope/nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	now := time.Now()
	inserted, err := st.Enqueue(ctx, repo.FullName, "default", 2, now)
	if err != nil || !inserted {
		t.Fatalf("Enqueue = %v, %v", inserted, err)
	}
	inserted, err = st.Enqueue(ctx, repo.FullName, "default", 2, now.Add(time.Second))
	if err != nil || inserted {
		t.Fatalf("duplicate Enqueue = %v, %v", inserted, err)
	}
	if _, err := st.Enqueue(ctx, repo.FullName, "default", 1, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, repo.FullName, "renovate", 3, now); err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListQueueEntries(ctx, repo.FullName, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].PRNumber != 1 || entries[1].PRNumber != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	names, err := st.ListQueueNames(ctx, repo.FullName)
	if err != nil || len(names) != 2 {
		t.Fatalf("names = %v, %v", names, err)
	}
	if err := st.Dequeue(ctx, repo.FullName, "default", 1); err != nil {
		t.Fatal(err)
	}
	if err := st.RemovePR(ctx, repo.FullName, 2); err != nil {
		t.Fatal(err)
	}
	entries, err = st.ListQueueEntries(ctx, repo.FullName, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries after dequeue = %+v", entries)
	}
	if err := st.Dequeue(ctx, repo.FullName, "missing", 99); err != nil {
		t.Fatal(err)
	}
}

func TestQueueEntryOrderSameBatchAndDeletion(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Now()
	if _, err := st.Enqueue(ctx, "trim21/demo", "default", 5, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "trim21/demo", "default", 3, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "trim21/demo", "default", 10, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListQueueEntries(ctx, "trim21/demo", "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0].PRNumber != 3 || entries[1].PRNumber != 5 || entries[2].PRNumber != 10 {
		t.Fatalf("queue order = %+v", entries)
	}

	repo := Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", InstallationID: 42}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCheckRunID(ctx, "trim21/demo", "sha-1", "Summary", 1); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteReposByInstallation(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetRepo(ctx, "trim21/demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repo should be deleted, err=%v", err)
	}
	if entries, err := st.ListQueueEntries(ctx, "trim21/demo", "default"); err != nil || len(entries) != 0 {
		t.Fatalf("queue entries after delete = %+v, %v", entries, err)
	}
	if _, ok, err := st.GetCheckRunID(ctx, "trim21/demo", "sha-1", "Summary"); err != nil || ok {
		t.Fatalf("check run id after delete ok=%v err=%v", ok, err)
	}

	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRepos(ctx, []string{"trim21/demo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetRepo(ctx, "trim21/demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repo should be deleted by name, err=%v", err)
	}
}

func TestQueueBlockAndRepoLock(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.SetQueueBlock(ctx, "trim21/demo", 7, "sha-1", "merge failed"); err != nil {
		t.Fatal(err)
	}
	block, ok, err := st.GetQueueBlock(ctx, "trim21/demo", 7)
	if err != nil || !ok || block.HeadSHA != "sha-1" || block.Reason != "merge failed" {
		t.Fatalf("queue block = %+v, ok=%v err=%v", block, ok, err)
	}
	if err := st.ClearQueueBlock(ctx, "trim21/demo", 7); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.GetQueueBlock(ctx, "trim21/demo", 7); err != nil || ok {
		t.Fatalf("cleared queue block ok=%v err=%v", ok, err)
	}

	acquired, err := st.AcquireRepoLock(ctx, "trim21/demo", "worker-1", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquire worker-1 = %v, %v", acquired, err)
	}
	acquired, err = st.AcquireRepoLock(ctx, "trim21/demo", "worker-2", time.Minute)
	if err != nil || acquired {
		t.Fatalf("acquire worker-2 should fail, got %v, %v", acquired, err)
	}
	if err := st.ReleaseRepoLock(ctx, "trim21/demo", "worker-1"); err != nil {
		t.Fatal(err)
	}
	acquired, err = st.AcquireRepoLock(ctx, "trim21/demo", "worker-2", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquire worker-2 after release = %v, %v", acquired, err)
	}
	mustExec(t, st, `UPDATE repo_locks SET expires_at = ? WHERE id = ?`, time.Now().Add(-time.Minute), "trim21/demo")
	acquired, err = st.AcquireRepoLock(ctx, "trim21/demo", "worker-3", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquire expired lock = %v, %v", acquired, err)
	}
}

func TestIdleReposAndTouch(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", InstallationID: 1}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	mustExec(t, st, `UPDATE repos SET updated_at = ? WHERE id = ?`, old, "trim21/demo")
	idle, err := st.ListIdleRepos(ctx, time.Now().Add(-2*time.Hour))
	if err != nil || len(idle) != 1 || idle[0].FullName != "trim21/demo" {
		t.Fatalf("idle repos = %+v, %v", idle, err)
	}
	if err := st.TouchRepo(ctx, "trim21/demo"); err != nil {
		t.Fatal(err)
	}
	idle, err = st.ListIdleRepos(ctx, time.Now().Add(-2*time.Hour))
	if err != nil || len(idle) != 0 {
		t.Fatalf("idle repos after touch = %+v, %v", idle, err)
	}
}

func TestDeliveryStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	ok, err := st.MarkDelivery(ctx, "d1")
	if err != nil || !ok {
		t.Fatalf("MarkDelivery first = %v, %v", ok, err)
	}
	ok, err = st.MarkDelivery(ctx, "d1")
	if err != nil || ok {
		t.Fatalf("MarkDelivery second = %v, %v", ok, err)
	}
	ok, err = st.MarkDelivery(ctx, "")
	if err != nil || !ok {
		t.Fatalf("MarkDelivery empty = %v, %v", ok, err)
	}
	if err := st.CleanupDeliveries(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func TestConfigCacheStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	content, ok, err := st.GetConfigCache(ctx, "trim21/demo", "sha-1", ".github/maintenance-bot.yaml")
	if err != nil || ok || content != "" {
		t.Fatalf("empty cache = %q, %v, %v", content, ok, err)
	}
	if err := st.PutConfigCache(ctx, "trim21/demo", "sha-1", ".github/maintenance-bot.yaml", "v1"); err != nil {
		t.Fatal(err)
	}
	content, ok, err = st.GetConfigCache(ctx, "trim21/demo", "sha-1", ".github/maintenance-bot.yaml")
	if err != nil || !ok || content != "v1" {
		t.Fatalf("cache = %q, %v, %v", content, ok, err)
	}
	if err := st.PutConfigCache(ctx, "trim21/demo", "sha-2", ".github/maintenance-bot.yaml", "v2"); err != nil {
		t.Fatal(err)
	}
	if content, ok, err := st.GetConfigCache(ctx, "trim21/demo", "sha-2", ".github/maintenance-bot.yaml"); err != nil || !ok || content != "v2" {
		t.Fatalf("new cache = %q, %v, %v", content, ok, err)
	}
	if _, ok, err := st.GetConfigCache(ctx, "trim21/demo", "sha-1", ".github/maintenance-bot.yaml"); err != nil || ok {
		t.Fatalf("old cache should be pruned, ok=%v err=%v", ok, err)
	}
}

func TestCheckRunAndPRQueueStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if id, ok, err := st.GetCheckRunID(ctx, "trim21/demo", "sha-1", "Summary"); err != nil || ok || id != 0 {
		t.Fatalf("empty check run id = %d, %v, %v", id, ok, err)
	}
	if err := st.SaveCheckRunID(ctx, "trim21/demo", "sha-1", "Summary", 11); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := st.GetCheckRunID(ctx, "trim21/demo", "sha-1", "Summary"); err != nil || !ok || id != 11 {
		t.Fatalf("check run id = %d, %v, %v", id, ok, err)
	}
	if err := st.SaveCheckRunID(ctx, "trim21/demo", "sha-1", "Summary", 12); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := st.GetCheckRunID(ctx, "trim21/demo", "sha-1", "Summary"); err != nil || !ok || id != 12 {
		t.Fatalf("updated check run id = %d, %v, %v", id, ok, err)
	}
	if err := st.SaveCheckRunID(ctx, "trim21/demo", "sha-2", "Summary", 21); err != nil {
		t.Fatal(err)
	}
	if id, ok, _ := st.GetCheckRunID(ctx, "trim21/demo", "sha-1", "Summary"); !ok || id != 12 {
		t.Fatalf("old sha id = %d, %v", id, ok)
	}
	mustExec(t, st, `UPDATE check_runs SET updated_at = ? WHERE repo = ?`, time.Now().Add(-48*time.Hour), "trim21/demo")
	if err := st.CleanupCheckRuns(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.GetCheckRunID(ctx, "trim21/demo", "sha-1", "Summary"); err != nil || ok {
		t.Fatalf("check run should be cleaned up, ok=%v err=%v", ok, err)
	}
	if err := st.SaveCheckRunID(ctx, "trim21/demo", "sha-1", "Summary", 12); err != nil {
		t.Fatal(err)
	}

	if _, err := st.Enqueue(ctx, "trim21/demo", "default", 5, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "trim21/demo", "renovate", 5, time.Now()); err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListPRQueueEntries(ctx, "trim21/demo", 5)
	if err != nil || len(entries) != 2 || entries[0].QueueName != "default" || entries[1].QueueName != "renovate" {
		t.Fatalf("PR queue entries = %+v, %v", entries, err)
	}
}

func TestTimeRoundTripKeepsInstant(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	cst := time.FixedZone("CST", 8*3600)
	at := time.Date(2026, 12, 24, 18, 0, 0, 123456789, cst)
	if _, err := st.Enqueue(ctx, "o/r", "default", 1, at); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "o/r", "default", 2, time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListQueueEntries(ctx, "o/r", "default")
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	if entries[0].PRNumber != 2 || entries[1].PRNumber != 1 {
		t.Fatalf("entries order = %+v", entries)
	}
	if !entries[1].EnqueuedAt.Equal(at) {
		t.Fatalf("enqueued at = %v, want instant %v", entries[1].EnqueuedAt, at)
	}

	jobID, _, err := st.EnqueueJob(ctx, "rescan", `{}`, "", at)
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if !job.AvailableAt.Equal(at) || job.CreatedAt.IsZero() || job.UpdatedAt.IsZero() {
		t.Fatalf("job times = %+v", job)
	}
}

func TestLegacySQLiteMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "maintenance-bot.db")
	raw, err := sql.Open("sqlite", oldPath)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE deliveries (delivery_id TEXT PRIMARY KEY, created_at BIGINT NOT NULL)`,
		`CREATE TABLE repos (repo TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL, installation_id BIGINT NOT NULL, default_branch TEXT NOT NULL, default_branch_sha TEXT NOT NULL DEFAULT '', updated_at BIGINT NOT NULL)`,
		`CREATE TABLE queue_entries (repo TEXT NOT NULL, queue_name TEXT NOT NULL, pr_number BIGINT NOT NULL, enqueued_at BIGINT NOT NULL, PRIMARY KEY (repo, queue_name, pr_number))`,
		`CREATE TABLE repo_configs (repo TEXT NOT NULL, commit_sha TEXT NOT NULL, path TEXT NOT NULL, content TEXT NOT NULL, fetched_at BIGINT NOT NULL, PRIMARY KEY (repo, commit_sha, path))`,
		`CREATE TABLE check_runs (repo TEXT NOT NULL, head_sha TEXT NOT NULL, name TEXT NOT NULL, check_run_id BIGINT NOT NULL, updated_at BIGINT NOT NULL, PRIMARY KEY (repo, head_sha, name))`,
		`CREATE TABLE queue_blocks (repo TEXT NOT NULL, pr_number BIGINT NOT NULL, head_sha TEXT NOT NULL, reason TEXT NOT NULL, updated_at BIGINT NOT NULL, PRIMARY KEY (repo, pr_number))`,
		`CREATE TABLE repo_locks (repo TEXT PRIMARY KEY, owner TEXT NOT NULL, expires_at BIGINT NOT NULL)`,
		`CREATE TABLE jobs (id TEXT PRIMARY KEY, kind TEXT NOT NULL, payload TEXT NOT NULL, dedup_key TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, available_at BIGINT NOT NULL, lease_until BIGINT NOT NULL DEFAULT 0, locked_by TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '', created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL)`,
		`INSERT INTO deliveries (delivery_id, created_at) VALUES ('d-old', 100)`,
		`INSERT INTO repos (repo, owner, name, installation_id, default_branch, default_branch_sha, updated_at) VALUES ('o/r', 'o', 'r', 7, 'master', 'sha-old', 100)`,
		`INSERT INTO queue_entries (repo, queue_name, pr_number, enqueued_at) VALUES ('o/r', 'default', 3, 2000000000)`,
		`INSERT INTO repo_configs (repo, commit_sha, path, content, fetched_at) VALUES ('o/r', 'sha-old', '.github/maintenance-bot.yaml', 'content', 200)`,
		`INSERT INTO check_runs (repo, head_sha, name, check_run_id, updated_at) VALUES ('o/r', 'sha-old', 'Summary', 77, 300)`,
		`INSERT INTO queue_blocks (repo, pr_number, head_sha, reason, updated_at) VALUES ('o/r', 3, 'sha-old', 'reason', 400)`,
		`INSERT INTO repo_locks (repo, owner, expires_at) VALUES ('o/r', 'worker', 500)`,
		`INSERT INTO jobs (id, kind, payload, dedup_key, status, attempts, available_at, lease_until, locked_by, last_error, created_at, updated_at) VALUES ('job-1', 'webhook', '{}', '', 'pending', 0, 3000000000, 0, '', '', 1000000000, 1500000000)`,
	}
	for _, stmt := range stmts {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("prepare old db: %v", err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(oldPath)
	if err != nil {
		t.Fatalf("Open legacy database: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	newPath := filepath.Join(dir, "maintenance-bot.v2.db")
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("migrated database missing: %v", err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("legacy database should be kept: %v", err)
	}

	repo, err := st.GetRepo(ctx, "o/r")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if repo.FullName != "o/r" || repo.Owner != "o" || repo.Name != "r" || repo.InstallationID != 7 ||
		repo.DefaultBranch != "master" || repo.DefaultBranchSHA != "sha-old" ||
		!repo.UpdatedAt.Equal(time.Unix(100, 0)) ||
		!repo.MigrationNextAttemptAt.IsZero() || !repo.MigrationCreatedAt.IsZero() || !repo.MigrationLastCheckedAt.IsZero() {
		t.Fatalf("migrated repo = %+v", repo)
	}
	if ok, err := st.MarkDelivery(ctx, "d-old"); err != nil || ok {
		t.Fatalf("existing delivery marked new: ok=%v err=%v", ok, err)
	}
	entries, err := st.ListQueueEntries(ctx, "o/r", "default")
	if err != nil || len(entries) != 1 || entries[0].PRNumber != 3 || !entries[0].EnqueuedAt.Equal(time.Unix(2, 0)) {
		t.Fatalf("migrated queue entries = %+v, %v", entries, err)
	}
	if content, ok, err := st.GetConfigCache(ctx, "o/r", "sha-old", ".github/maintenance-bot.yaml"); err != nil || !ok || content != "content" {
		t.Fatalf("migrated config cache = %q, %v, %v", content, ok, err)
	}
	if id, ok, err := st.GetCheckRunID(ctx, "o/r", "sha-old", "Summary"); err != nil || !ok || id != 77 {
		t.Fatalf("migrated check run = %d, %v, %v", id, ok, err)
	}
	if block, ok, err := st.GetQueueBlock(ctx, "o/r", 3); err != nil || !ok || block.HeadSHA != "sha-old" || block.Reason != "reason" || !block.UpdatedAt.Equal(time.Unix(400, 0)) {
		t.Fatalf("migrated queue block = %+v, %v, %v", block, ok, err)
	}
	lock, err := st.client.RepoLock.Query().Where(repolock.IDEQ("o/r")).Only(ctx)
	if err != nil || lock.Owner != "worker" || !lock.ExpiresAt.Equal(time.Unix(500, 0)) {
		t.Fatalf("migrated repo lock = %+v, %v", lock, err)
	}
	job, err := st.GetJob(ctx, "job-1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Kind != "webhook" || job.Status != "pending" ||
		!job.AvailableAt.Equal(time.Unix(3, 0)) || !job.LeaseUntil.IsZero() ||
		!job.CreatedAt.Equal(time.Unix(1, 0)) || !job.UpdatedAt.Equal(time.Unix(1, 500000000)) {
		t.Fatalf("migrated job = %+v", job)
	}

	st2, err := Open(oldPath)
	if err != nil {
		t.Fatalf("reopen migrated database: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	if repo, err := st2.GetRepo(ctx, "o/r"); err != nil || repo.DefaultBranchSHA != "sha-old" {
		t.Fatalf("reopen repo = %+v, %v", repo, err)
	}
}

func TestLegacyCustomSQLitePathFails(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custom.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TABLE repos (repo TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL, installation_id BIGINT NOT NULL, default_branch TEXT NOT NULL, updated_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("expected legacy schema error for custom sqlite path")
	}
}

func TestRepoJSONLegacyTimestamps(t *testing.T) {
	var repo Repo
	if err := json.Unmarshal([]byte(`{"FullName":"o/r","UpdatedAt":100,"MigrationNextAttemptAt":0,"MigrationCreatedAt":90}`), &repo); err != nil {
		t.Fatal(err)
	}
	if !repo.UpdatedAt.Equal(time.Unix(100, 0)) || !repo.MigrationNextAttemptAt.IsZero() || !repo.MigrationCreatedAt.Equal(time.Unix(90, 0)) {
		t.Fatalf("legacy repo decode = %+v", repo)
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	data, err := json.Marshal(Repo{FullName: "o/r", UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	var decoded Repo
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.UpdatedAt.Equal(now) {
		t.Fatalf("new repo decode = %+v", decoded)
	}
}
