package store

import (
	"context"
	"testing"
	"time"
)

func TestDashboardQueriesByOwner(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	for _, repo := range []Repo{
		{FullName: "alice/one", Owner: "alice", Name: "one", InstallationID: 1},
		{FullName: "alice/two", Owner: "alice", Name: "two", InstallationID: 1},
		{FullName: "bob/one", Owner: "bob", Name: "one", InstallationID: 2},
	} {
		if err := st.UpsertRepo(ctx, repo); err != nil {
			t.Fatalf("UpsertRepo: %v", err)
		}
	}

	base := time.Unix(1000, 0)
	if _, err := st.Enqueue(ctx, "alice/one", "default", 2, base.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "alice/one", "default", 1, base); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "bob/one", "default", 9, base); err != nil {
		t.Fatal(err)
	}
	if err := st.SetQueueBlock(ctx, "alice/one", 2, "sha-a", "tests failed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetQueueBlock(ctx, "alice/two", 3, "sha-b", "review required"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetQueueBlock(ctx, "bob/one", 9, "sha-c", "bob blocked"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueJob(ctx, "webhook", `{"Repo":{"FullName":"alice/one","Owner":"alice"}}`, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueJob(ctx, "webhook", `{"Repo":{"FullName":"bob/one","Owner":"bob"}}`, "", time.Time{}); err != nil {
		t.Fatal(err)
	}

	repos, err := st.ListReposByOwner(ctx, "ALICE")
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || repos[0].FullName != "alice/one" || repos[1].FullName != "alice/two" {
		t.Fatalf("repos = %+v", repos)
	}

	entries, err := st.ListQueueEntriesByOwner(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].PRNumber != 1 || entries[1].PRNumber != 2 || entries[0].Repo != "alice/one" {
		t.Fatalf("queue entries = %+v", entries)
	}

	blocks, err := st.ListQueueBlocksByOwner(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %+v", blocks)
	}
	for _, block := range blocks {
		if block.Repo == "bob/one" {
			t.Fatalf("bob block leaked to alice: %+v", block)
		}
	}

	jobs, err := st.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs = %+v", jobs)
	}
}
