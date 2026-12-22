package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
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

func TestOpenAddsRepoMigrationColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TABLE repos (
		repo TEXT PRIMARY KEY,
		owner TEXT NOT NULL,
		name TEXT NOT NULL,
		installation_id BIGINT NOT NULL,
		default_branch TEXT NOT NULL,
		default_branch_sha TEXT NOT NULL DEFAULT '',
		updated_at BIGINT NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO repos (repo, owner, name, installation_id, default_branch, updated_at) VALUES ('o/r', 'o', 'r', 7, 'master', 10)`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open old schema: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo, err := st.GetRepo(ctx, "o/r")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	repo.MigrationState = "not_created"
	repo.MigrationPRNumber = 12
	repo.MigrationPRURL = "https://github.com/o/r/pull/12"
	repo.MigrationBranch = "ci/maintenance-bot-migrate-config"
	repo.MigrationLegacySHA = "legacy-sha"
	repo.MigrationNextAttemptAt = 100
	repo.MigrationCreatedAt = 90
	repo.MigrationLastCheckedAt = 95
	repo.MigrationError = "retry later"
	if err := st.UpdateRepoMigration(ctx, *repo); err != nil {
		t.Fatalf("UpdateRepoMigration: %v", err)
	}
	got, err := st.GetRepo(ctx, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != "not_created" || got.MigrationPRNumber != 12 || got.MigrationPRURL != repo.MigrationPRURL ||
		got.MigrationBranch != repo.MigrationBranch || got.MigrationLegacySHA != "legacy-sha" ||
		got.MigrationNextAttemptAt != 100 || got.MigrationCreatedAt != 90 || got.MigrationLastCheckedAt != 95 ||
		got.MigrationError != "retry later" {
		t.Fatalf("migration fields = %+v", got)
	}
	due, err := st.ListReposDueForMigrationCreate(ctx, 100)
	if err != nil || len(due) != 1 || due[0].FullName != "o/r" {
		t.Fatalf("due create = %+v, %v", due, err)
	}
	if latest, err := st.LatestMigrationCreatedAt(ctx); err != nil || latest != 90 {
		t.Fatalf("latest created = %d, %v", latest, err)
	}
	got.MigrationState = "open"
	got.MigrationNextAttemptAt = 200
	if err := st.UpdateRepoMigration(ctx, *got); err != nil {
		t.Fatal(err)
	}
	checks, err := st.ListReposDueForMigrationCheck(ctx, 200, 10)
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
	if _, err := st.db.ExecContext(ctx, st.rebind(`UPDATE repo_locks SET expires_at = ? WHERE repo = ?`), time.Now().Add(-time.Minute).Unix(), "trim21/demo"); err != nil {
		t.Fatal(err)
	}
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
	old := time.Now().Add(-3 * time.Hour).Unix()
	if _, err := st.db.ExecContext(ctx, st.rebind(`UPDATE repos SET updated_at = ? WHERE repo = ?`), old, "trim21/demo"); err != nil {
		t.Fatal(err)
	}
	idle, err := st.ListIdleRepos(ctx, time.Now().Add(-2*time.Hour).Unix())
	if err != nil || len(idle) != 1 || idle[0].FullName != "trim21/demo" {
		t.Fatalf("idle repos = %+v, %v", idle, err)
	}
	if err := st.TouchRepo(ctx, "trim21/demo"); err != nil {
		t.Fatal(err)
	}
	idle, err = st.ListIdleRepos(ctx, time.Now().Add(-2*time.Hour).Unix())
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
	if _, err := st.db.ExecContext(ctx, st.rebind(`UPDATE check_runs SET updated_at = ? WHERE repo = ?`), time.Now().Add(-48*time.Hour).Unix(), "trim21/demo"); err != nil {
		t.Fatal(err)
	}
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
