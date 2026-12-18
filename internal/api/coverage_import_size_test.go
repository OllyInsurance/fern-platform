package api

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// bigRegistry is an import at today's size (2026-12-18: 96 specs, 1,939
// criteria with aliases, 3,583 tests, 4,545 links).
func bigRegistry() string {
	type crit struct {
		ID      string   `json:"id"`
		Quote   string   `json:"quote"`
		State   string   `json:"state,omitempty"`
		Aliases []string `json:"aliases,omitempty"`
	}
	type spec struct {
		Key      string `json:"key"`
		Title    string `json:"title"`
		Criteria []crit `json:"criteria"`
	}
	type link struct {
		Spec     string   `json:"spec"`
		Criteria []string `json:"criteria"`
	}
	type test struct {
		Key         string `json:"key"`
		Repo        string `json:"repo"`
		Framework   string `json:"framework"`
		File        string `json:"file"`
		Name        string `json:"name"`
		FernProject string `json:"fern_project"`
		MatchName   string `json:"match_name"`
		Links       []link `json:"links"`
	}
	var specs []spec
	for s := 0; s < 96; s++ {
		sp := spec{Key: fmt.Sprintf("ENG-%d", 1000+s), Title: "t"}
		for c := 0; c < 20; c++ {
			sp.Criteria = append(sp.Criteria, crit{ID: fmt.Sprintf("QSL-%d-%02d", s, c), Quote: "q", State: "decided", Aliases: []string{fmt.Sprintf("S%02d", c)}})
		}
		specs = append(specs, sp)
	}
	var tests []test
	for i := 0; i < 3583; i++ {
		s := i % 96
		tests = append(tests, test{Key: fmt.Sprintf("olly:t.go:Test%d", i), Repo: "olly", Framework: "go", File: "t.go", Name: fmt.Sprintf("Test%d", i),
			FernProject: "p", MatchName: fmt.Sprintf("Test%d", i), Links: []link{{Spec: specs[s].Key, Criteria: []string{fmt.Sprintf("S%02d", i%20)}}}})
	}
	b, _ := json.Marshal(map[string]interface{}{"source": "t", "git_sha": "x", "specs": specs, "tests": tests})
	return string(b)
}

// statementCounter counts every statement gorm sends (Exec and Raw).
func statementCounter(t *testing.T, db *gorm.DB) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	count := func(*gorm.DB) { n.Add(1) }
	if err := db.Callback().Raw().Before("gorm:raw").Register("test:count", count); err != nil {
		t.Fatal(err)
	}
	return &n
}

// An import at today's size sends a bounded number of statements: row-by-row
// inserts (about 10,000 at this size, 10 s in production) plus the snapshot
// pushed the request past Fern's 30 s write timeout and nginx answered 502
// (2026-12-18 17:05 and 17:12).
func TestImportAtTodaysSizeIsBatched(t *testing.T) {
	e := newCovEnv(t)
	n := statementCounter(t, e.db)
	var out struct{ Criteria, Links, Tests int }
	e.do("PUT", "/api/v1/requirements", bigRegistry(), 200, &out)
	e.h.WaitSnapshots()
	if out.Criteria != 1920 || out.Tests != 3583 || out.Links != 3583 {
		t.Fatalf("import = %+v", out)
	}
	var got int64
	e.db.Raw(`SELECT COUNT(*) FROM requirement_links`).Scan(&got)
	if got != 3583 {
		t.Fatalf("links stored %d", got)
	}
	if c := n.Load(); c > 200 {
		t.Fatalf("import sent %d statements; want a few batched inserts (<= 200)", c)
	}
}

// The import answers without waiting for the day's snapshot (a full coverage
// build, about 20 s in production): the snapshot follows in the background.
func TestImportDoesNotWaitForTheSnapshot(t *testing.T) {
	e := newCovEnv(t)
	release := make(chan struct{})
	e.h.beforeSnapshot = func() { <-release }
	done := make(chan struct{})
	go func() {
		e.do("PUT", "/api/v1/requirements", registrySnapshot, 200, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the import waited for the snapshot")
	}
	close(release)
	e.h.WaitSnapshots()
	if rows := e.snapshotRows(time.Now().UTC().Format("2006-01-02")); len(rows) != 2 {
		t.Fatalf("snapshot after import: %+v", rows)
	}
}
