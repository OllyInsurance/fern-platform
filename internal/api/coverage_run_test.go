package api

import (
	"encoding/json"
	"strings"
	"testing"
)

// The tables a per-AC run reads, in the SQLite dialect (Postgres has them
// from the earlier migrations).
var runTestDDL = []string{
	`CREATE TABLE test_runs (id INTEGER PRIMARY KEY, project_id TEXT NOT NULL, run_id TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '',
		commit_sha TEXT NOT NULL DEFAULT '', start_time DATETIME NOT NULL, metadata TEXT, deleted_at DATETIME)`,
	`CREATE TABLE suite_runs (id INTEGER PRIMARY KEY, test_run_id INTEGER NOT NULL, suite_name TEXT NOT NULL DEFAULT '', deleted_at DATETIME)`,
	`CREATE TABLE spec_runs (id INTEGER PRIMARY KEY, suite_run_id INTEGER NOT NULL, spec_name TEXT NOT NULL, status TEXT NOT NULL,
		start_time DATETIME, error_message TEXT, description TEXT, stack_trace TEXT, video_url TEXT, metadata TEXT, deleted_at DATETIME)`,
}

// Spec ENG-1 holds one criterion per state the master list knows, plus
// criteria proven by a per-AC result (by id and by alias), by a linked test,
// and by nothing.
const runRegistry = `{"source":"t","git_sha":"abc","specs":[{"key":"ENG-1","title":"Quote","criteria":[
 {"id":"QSL-ENG1-01","aliases":["S01"],"state":"decided","quote":"q1"},
 {"id":"QSL-ENG1-02","aliases":["S02"],"state":"decided","quote":"q2"},
 {"id":"QSL-ENG1-03","state":"decided","quote":"q3"},
 {"id":"QSL-ENG1-04","state":"decided","quote":"q4"},
 {"id":"QSL-ENG1-05","state":"blocked:olly#3085","quote":"q5"},
 {"id":"QSL-ENG1-06","state":"needs_decision","quote":"q6"},
 {"id":"QSL-ENG1-07","state":"not_built","quote":"q7"},
 {"id":"QSL-ENG1-08","state":"no_live_spec","quote":"q8"},
 {"id":"QSL-ENG1-09","state":"decided","quote":"q9"},
 {"id":"QSL-ENG1-10","state":"decided","quote":"q10"},
 {"id":"QSL-ENG1-11","state":"decided","build_status":"not_built","quote":"q11"},
 {"id":"NFR-09","state":"retired","quote":"old"}]}],
 "tests":[{"key":"app:e2e/q.spec.ts:buys a plan","repo":"app","framework":"playwright","file":"e2e/q.spec.ts","name":"buys a plan",
   "fern_project":"olly-journeys","match_name":"buys a plan","match_mode":"suffix","links":[{"spec":"ENG-1","criteria":["QSL-ENG1-03"]}]}]}`

type runCrit struct {
	ID        string          `json:"id"`
	State     string          `json:"state"`
	Aliases   []string        `json:"aliases"`
	Metadata  json.RawMessage `json:"metadata"`
	RunResult *runResult      `json:"run_result"`
}

type runCov struct {
	Run *struct {
		CIRunID   string     `json:"ci_run_id"`
		TestRuns  []uint     `json:"test_runs"`
		Unmatched []string   `json:"unmatched"`
		Summary   runSummary `json:"summary"`
	} `json:"run"`
	Specs []struct {
		Key        string      `json:"key"`
		RunSummary *runSummary `json:"run_summary"`
		Criteria   []runCrit   `json:"criteria"`
	} `json:"specs"`
}

func seedRuns(t *testing.T, e *covEnv) {
	t.Helper()
	for _, q := range runTestDDL {
		if err := e.db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	r1 := `{"ci_run_id":"r1","coverage":"per_ac","ac_results":[{"ac_id":"QSL-ENG1-09","status":"pass"}]}`
	r2 := `{"ci_run_id":"r2","coverage":"per_ac","ac_results":[{"ac_id":"QSL-ENG1-10","status":"not_run","reason":"fixme: no selector for the rail"},{"ac_id":"QSL-NOPE-01","status":"pass"},
		{"ac_id":"QSL-ENG1-04","status":"pass","video_url":"https://o/test-media/journeys/r2/ENG-1.mp4","start_s":12.5,"end_s":17}]}`
	sp1 := `{"ac_results":[{"ac_id":"QSL-ENG1-01","status":"pass","clip_url":"/clips/r1/a.mp4","start_ms":1000,"end_ms":4000}]}`
	sp2 := `{"ac_results":[
		{"ac_id":"QSL-ENG1-01","status":"pass","clip_url":"/clips/r2/a.mp4","start_ms":1500,"end_ms":5000,"test":"app:e2e/q.spec.ts:buys a plan"},
		{"ac_id":"S02","spec":"ENG-1","status":"fail","reason":"price shown was 0","clip_url":"/clips/r2/b.mp4","start_ms":6000,"end_ms":9000}]}`
	for _, q := range []string{
		// An unrelated newer run without per-AC results never becomes "latest".
		`INSERT INTO test_runs (id, project_id, run_id, branch, start_time, metadata) VALUES
			(1, 'olly-journeys', '111', 'main', '2026-12-17 10:00:00', '` + r1 + `'),
			(2, 'olly-journeys', '222', 'main', '2026-12-18 10:00:00', '` + r2 + `'),
			(3, 'olly-journeys', '333', 'main', '2026-12-18 11:00:00', '{"ci_run_id":"plain"}')`,
		`INSERT INTO suite_runs (id, test_run_id, suite_name) VALUES (1, 1, 'q.spec.ts'), (2, 2, 'q.spec.ts'), (3, 3, 'q.spec.ts')`,
		`INSERT INTO spec_runs (id, suite_run_id, spec_name, status, start_time, video_url, metadata) VALUES
			(1, 1, 'quote › buys a plan', 'failed', '2026-12-17 10:00:01', '', '` + sp1 + `'),
			(2, 2, 'quote › buys a plan', 'passed', '2026-12-18 10:00:01', 'https://v/full.mp4', '` + sp2 + `'),
			(3, 3, 'quote › buys a plan', 'passed', '2026-12-18 11:00:01', '', NULL)`,
	} {
		if err := e.db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func critByID(t *testing.T, cov runCov) map[string]runCrit {
	t.Helper()
	if len(cov.Specs) != 1 {
		t.Fatalf("specs %d", len(cov.Specs))
	}
	m := map[string]runCrit{}
	for _, c := range cov.Specs[0].Criteria {
		m[c.ID] = c
	}
	return m
}

// With run=latest only the newest per-AC run counts: an AC proven only in an
// older run reads not_run, every AC the run does not prove reads not_run with
// the master-list reason, and an explicit result (by id or alias) carries its
// clip and times.
func TestCoverageLatestRunIsBinary(t *testing.T) {
	e := newCovEnv(t)
	e.do("PUT", "/api/v1/requirements", runRegistry, 200, nil)
	seedRuns(t, e)
	e.do("PUT", "/api/v1/meta/criterion/ENG-1:S01", `{"data":{"closure":{"state":"closed"}}}`, 200, nil)

	var cov runCov
	e.do("GET", "/api/v1/requirements/coverage?run=latest", "", 200, &cov)
	if cov.Run == nil || cov.Run.CIRunID != "r2" || len(cov.Run.TestRuns) != 1 || cov.Run.TestRuns[0] != 2 {
		t.Fatalf("run = %+v, want ci run r2 (test run 2)", cov.Run)
	}
	if len(cov.Run.Unmatched) != 1 || cov.Run.Unmatched[0] != "QSL-NOPE-01" {
		t.Fatalf("unmatched = %v", cov.Run.Unmatched)
	}
	c := critByID(t, cov)
	type want struct{ status, reason, detail, clip string }
	for id, w := range map[string]want{
		"QSL-ENG1-01": {"pass", "", "", "/clips/r2/a.mp4"},
		"QSL-ENG1-02": {"fail", "price shown was 0", "", "/clips/r2/b.mp4"},
		"QSL-ENG1-03": {"pass", "", "", ""},
		"QSL-ENG1-04": {"pass", "", "", ""},
		"QSL-ENG1-05": {"not_run", "blocked", "olly#3085", ""},
		"QSL-ENG1-06": {"not_run", "needs_decision", "", ""},
		"QSL-ENG1-07": {"not_run", "not_built", "", ""},
		"QSL-ENG1-08": {"not_run", "no_live_spec", "", ""},
		"QSL-ENG1-09": {"not_run", "no_test", "", ""},
		"QSL-ENG1-10": {"not_run", "fixme: no selector for the rail", "", ""},
		"QSL-ENG1-11": {"not_run", "not_built", "", ""},
		"NFR-09":      {"not_run", "retired", "", ""},
	} {
		r := c[id].RunResult
		if r == nil {
			t.Fatalf("%s has no run_result", id)
		}
		if r.Status != w.status || r.Reason != w.reason || r.ClipURL != w.clip || (w.detail != "" && r.ReasonDetail != w.detail) {
			t.Errorf("%s = %+v, want %+v", id, *r, w)
		}
	}
	if r := c["QSL-ENG1-01"].RunResult; r.StartMs == nil || *r.StartMs != 1500 || *r.EndMs != 5000 || r.Test != "app:e2e/q.spec.ts:buys a plan" || r.TestRunID != 2 {
		t.Errorf("QSL-ENG1-01 clip window/test = %+v", *r)
	}
	if r := c["QSL-ENG1-04"].RunResult; r.VideoURL != "https://o/test-media/journeys/r2/ENG-1.mp4" || r.StartS == nil || *r.StartS != 12.5 || *r.EndS != 17 {
		t.Errorf("QSL-ENG1-04 journey video segment = %+v", *r)
	}
	if r := c["QSL-ENG1-03"].RunResult; r.Test != "app:e2e/q.spec.ts:buys a plan" || r.VideoURL != "https://v/full.mp4" {
		t.Errorf("QSL-ENG1-03 should come from its linked test's run result: %+v", *r)
	}
	// State and aliases come back, and metadata kept under an alias key still joins.
	if c["QSL-ENG1-05"].State != "blocked:olly#3085" || len(c["QSL-ENG1-01"].Aliases) != 1 || c["QSL-ENG1-01"].Aliases[0] != "S01" {
		t.Errorf("state/aliases lost: %+v %+v", c["QSL-ENG1-05"], c["QSL-ENG1-01"])
	}
	if _, ok := dataOf(t, c["QSL-ENG1-01"].Metadata)["closure"]; !ok {
		t.Errorf("metadata under alias ENG-1:S01 not joined: %s", c["QSL-ENG1-01"].Metadata)
	}
	// Decided scope: 01 02 03 04 09 10 11 (7), 3 pass, 1 fail, 3 not run; all: 11, 3 pass, 1 fail, 7 not run.
	// The retired NFR-09 is listed but counts in neither.
	s := cov.Run.Summary
	if s.Criteria != 11 || s.Pass != 3 || s.Fail != 1 || s.NotRun != 7 || s.Decided.Criteria != 7 || s.Decided.Pass != 3 || s.Decided.Fail != 1 || s.Decided.NotRun != 3 {
		t.Errorf("run summary = %+v", s)
	}
	if ss := cov.Specs[0].RunSummary; ss == nil || *ss != s {
		t.Errorf("spec run summary = %+v, want %+v", ss, s)
	}
}

// Naming an older run shows that run alone; its linked test failed there.
func TestCoverageNamedRun(t *testing.T) {
	e := newCovEnv(t)
	e.do("PUT", "/api/v1/requirements", runRegistry, 200, nil)
	seedRuns(t, e)
	var cov runCov
	e.do("GET", "/api/v1/requirements/coverage?run=r1", "", 200, &cov)
	c := critByID(t, cov)
	if r := c["QSL-ENG1-09"].RunResult; r == nil || r.Status != "pass" {
		t.Fatalf("QSL-ENG1-09 in r1 = %+v, want pass", r)
	}
	if r := c["QSL-ENG1-01"].RunResult; r == nil || r.Status != "pass" || r.ClipURL != "/clips/r1/a.mp4" {
		t.Fatalf("QSL-ENG1-01 in r1 = %+v", r)
	}
	if r := c["QSL-ENG1-03"].RunResult; r == nil || r.Status != "fail" {
		t.Fatalf("QSL-ENG1-03 in r1 = %+v, want fail from its test", r)
	}
	if r := c["QSL-ENG1-02"].RunResult; r == nil || r.Status != "not_run" {
		t.Fatalf("QSL-ENG1-02 in r1 = %+v, want not_run", r)
	}
	// A Fern run id (not a ci run id) also selects.
	e.do("GET", "/api/v1/requirements/coverage?run=111", "", 200, &cov)
	if cov.Run == nil || len(cov.Run.TestRuns) != 1 || cov.Run.TestRuns[0] != 1 {
		t.Fatalf("run=111 = %+v", cov.Run)
	}
	e.do("GET", "/api/v1/requirements/coverage?run=nope", "", 404, nil)
}

// Without run= the window view is unchanged: no run block, no run_result.
func TestCoverageWithoutRunHasNoRunResult(t *testing.T) {
	e := newCovEnv(t)
	e.do("PUT", "/api/v1/requirements", runRegistry, 200, nil)
	seedRuns(t, e)
	var cov runCov
	e.do("GET", "/api/v1/requirements/coverage?days=3650", "", 200, &cov)
	if cov.Run != nil || cov.Specs[0].RunSummary != nil || critByID(t, cov)["QSL-ENG1-01"].RunResult != nil {
		t.Fatalf("window view carries run data: %+v", cov)
	}
}

// The run list names every per-AC run, newest first, with its counts.
func TestCoverageRunList(t *testing.T) {
	e := newCovEnv(t)
	e.do("PUT", "/api/v1/requirements", runRegistry, 200, nil)
	seedRuns(t, e)
	var out struct {
		Runs []struct {
			CIRunID   string `json:"ci_run_id"`
			TestRuns  int    `json:"test_runs"`
			ACResults int    `json:"ac_results"`
		} `json:"runs"`
	}
	e.do("GET", "/api/v1/requirements/coverage/runs", "", 200, &out)
	if len(out.Runs) != 2 || out.Runs[0].CIRunID != "r2" || out.Runs[1].CIRunID != "r1" {
		t.Fatalf("runs = %+v", out.Runs)
	}
	if out.Runs[0].ACResults != 5 || out.Runs[1].ACResults != 2 {
		t.Fatalf("ac result counts = %+v", out.Runs)
	}
}

// An alias that repeats a criterion id or another alias in the spec, or an
// unknown state, is refused: it would make a result land on two criteria.
func TestImportRejectsBadAliasesAndStates(t *testing.T) {
	e := newCovEnv(t)
	for body, want := range map[string]string{
		`{"specs":[{"key":"ENG-1","criteria":[{"id":"A","aliases":["B"]},{"id":"B"}]}],"tests":[]}`:                   "alias B of ENG-1 A repeats",
		`{"specs":[{"key":"ENG-1","criteria":[{"id":"A","aliases":["S1"]},{"id":"B","aliases":["S1"]}]}],"tests":[]}`: "alias S1 of ENG-1 B repeats",
		`{"specs":[{"key":"ENG-1","criteria":[{"id":"A","state":"maybe"}]}],"tests":[]}`:                              "unknown state maybe",
	} {
		got := e.do("PUT", "/api/v1/requirements", body, 400, nil)
		if !strings.Contains(got, want) {
			t.Errorf("%s: got %s, want %q", body, got, want)
		}
	}
	// A test may link a criterion by its alias: the link lands on the criterion.
	e.do("PUT", "/api/v1/requirements", `{"specs":[{"key":"ENG-1","criteria":[{"id":"QSL-1","aliases":["S01"]}]}],
		"tests":[{"key":"k","links":[{"spec":"ENG-1","criteria":["S01"]}]}]}`, 200, nil)
	var raw struct {
		Specs []struct {
			Criteria []struct {
				ID    string   `json:"id"`
				Tests []string `json:"tests"`
			} `json:"criteria"`
		} `json:"specs"`
	}
	e.do("GET", "/api/v1/requirements/coverage", "", 200, &raw)
	if len(raw.Specs[0].Criteria[0].Tests) != 1 {
		t.Fatalf("alias link lost: %+v", raw.Specs[0].Criteria)
	}
}
