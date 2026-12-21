package store

import (
	"context"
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

func TestRepoAndQueueStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	repo := Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", InstallationID: 42}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	got, err := st.GetRepo(ctx, "trim21/demo")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if got.InstallationID != 42 || got.DefaultBranch != "master" || got.Owner != "trim21" || got.Name != "demo" {
		t.Fatalf("GetRepo = %+v", got)
	}
	repo.DefaultBranch = "main"
	repo.InstallationID = 43
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo update: %v", err)
	}
	got, _ = st.GetRepo(ctx, "trim21/demo")
	if got.DefaultBranch != "main" || got.InstallationID != 43 {
		t.Fatalf("updated repo = %+v", got)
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
