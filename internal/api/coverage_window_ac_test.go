package api

import (
	"fmt"
	"testing"
	"time"
)

// A backend run that reports per acceptance criterion (test run
// metadata.ac_results, coverage=per_ac, no spec runs of its own: the
// servicing-dev-20261226-1 shape) decides those criteria in the window view
// the overview reads, exactly as a UI run does: newest result wins, and only
// for a criterion whose entry names a test the registry links to it (a test
// that asserts it). Owner decision 2026-12-29.
const windowACRegistry = `{"source":"t","git_sha":"abc","specs":[{"key":"ENG-9","title":"Servicing","criteria":[
 {"id":"QSL-ENG9-01","aliases":["S01"],"state":"decided","quote":"q1"},
 {"id":"QSL-ENG9-02","state":"decided","quote":"q2"},
 {"id":"QSL-ENG9-03","state":"decided","quote":"q3"},
 {"id":"QSL-ENG9-04","state":"decided","quote":"q4"},
 {"id":"QSL-ENG9-05","state":"decided","quote":"q5"},
 {"id":"QSL-ENG9-06","state":"decided","quote":"q6"}]}],
 "tests":[
  {"key":"olly:e2e/b_test.go:TestB","repo":"olly","framework":"go","file":"e2e/b_test.go","name":"TestB",
   "fern_project":"olly-platform-e2e","match_name":"TestB","match_mode":"exact","links":[{"spec":"ENG-9","criteria":[]}]},
  {"key":"olly:e2e/b_test.go:TestB/sub_a","repo":"olly","framework":"go","file":"e2e/b_test.go","name":"TestB/sub_a","parent":"olly:e2e/b_test.go:TestB",
   "fern_project":"olly-platform-e2e","match_name":"TestB/sub_a","match_mode":"exact","links":[{"spec":"ENG-9","criteria":["QSL-ENG9-01"]}]},
  {"key":"olly:e2e/b_test.go:TestB/sub_b","repo":"olly","framework":"go","file":"e2e/b_test.go","name":"TestB/sub_b","parent":"olly:e2e/b_test.go:TestB",
   "fern_project":"olly-platform-e2e","match_name":"TestB/sub_b","match_mode":"exact","links":[{"spec":"ENG-9","criteria":["QSL-ENG9-02"]}]},
  {"key":"olly:e2e/b_test.go:TestB/sub_c","repo":"olly","framework":"go","file":"e2e/b_test.go","name":"TestB/sub_c","parent":"olly:e2e/b_test.go:TestB",
   "fern_project":"olly-platform-e2e","match_name":"TestB/sub_c","match_mode":"exact","links":[{"spec":"ENG-9","criteria":["QSL-ENG9-03"]}]},
  {"key":"olly:e2e/b_test.go:TestB/sub_d","repo":"olly","framework":"go","file":"e2e/b_test.go","name":"TestB/sub_d","parent":"olly:e2e/b_test.go:TestB",
   "fern_project":"olly-platform-e2e","match_name":"TestB/sub_d","match_mode":"exact","links":[{"spec":"ENG-9","criteria":["QSL-ENG9-04"]}]},
  {"key":"olly:e2e/b_test.go:TestB/sub_f","repo":"olly","framework":"go","file":"e2e/b_test.go","name":"TestB/sub_f","parent":"olly:e2e/b_test.go:TestB",
   "fern_project":"olly-platform-e2e","match_name":"TestB/sub_f","match_mode":"exact","links":[{"spec":"ENG-9","criteria":["QSL-ENG9-06"]}]}]}`

type windowCov struct {
	Summary coverageSummary `json:"summary"`
	Specs   []struct {
		Key      string `json:"key"`
		Criteria []struct {
			ID          string         `json:"id"`
			Verdict     string         `json:"verdict"`
			VerdictFrom *verdictSource `json:"verdict_from"`
			DecidedBy   []string       `json:"decided_by"`
		} `json:"criteria"`
	} `json:"specs"`
}

func TestCoverageWindowCountsBackendPerACRuns(t *testing.T) {
	e := newCovEnv(t)
	e.do("PUT", "/api/v1/requirements", windowACRegistry, 200, nil)
	for _, q := range runTestDDL {
		if err := e.db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	at := func(h int) string {
		return time.Now().UTC().Add(-time.Duration(h) * time.Hour).Format("2006-01-02 15:04:05")
	}
	// Run 1 (3 days ago) and run 2 (1 day ago): backend per-AC runs posted
	// to olly-journeys with no spec runs. Run 3 is on another branch.
	r1 := `{"ci_run_id":"servicing-1","coverage":"per_ac","ac_results":[
		{"spec":"ENG-9","ac_id":"QSL-ENG9-03","status":"pass","test":"TestB"},
		{"spec":"ENG-9","ac_id":"QSL-ENG9-04","status":"pass","test":"TestB"}]}`
	r2 := `{"ci_run_id":"servicing-2","coverage":"per_ac","ac_results":[
		{"spec":"ENG-9","ac_id":"S01","status":"pass","test":"TestB"},
		{"spec":"ENG-9","ac_id":"QSL-ENG9-02","status":"pass","test":"TestSomethingElse"},
		{"spec":"ENG-9","ac_id":"QSL-ENG9-03","status":"fail","reason":"refused with 500","test":"TestB"},
		{"spec":"ENG-9","ac_id":"QSL-ENG9-05","status":"pass","test":"TestB"}]}`
	r3 := `{"ci_run_id":"servicing-feat","coverage":"per_ac","ac_results":[{"spec":"ENG-9","ac_id":"QSL-ENG9-06","status":"pass","test":"TestB"}]}`
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO test_runs (id, project_id, run_id, branch, start_time, metadata) VALUES
			(1, 'olly-journeys', 'a1', 'main', '%s', '%s'),
			(2, 'olly-journeys', 'a2', 'main', '%s', '%s'),
			(3, 'olly-journeys', 'a3', 'feat', '%s', '%s'),
			(4, 'olly-platform-e2e', 'g4', 'main', '%s', '{}')`, at(72), r1, at(24), r2, at(20), r3, at(48)),
		// A gate run of TestB/sub_d two days ago: newer than run 1's pass.
		`INSERT INTO suite_runs (id, test_run_id, suite_name) VALUES (1, 4, 'e2e')`,
		fmt.Sprintf(`INSERT INTO spec_runs (id, suite_run_id, spec_name, status, start_time, error_message) VALUES
			(1, 1, 'TestB/sub_d', 'failed', '%s', 'expected 403, got 200')`, at(48)),
	} {
		if err := e.db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}

	var cov windowCov
	e.do("GET", "/api/v1/requirements/coverage?branch=main&days=30", "", 200, &cov)
	if len(cov.Specs) != 1 {
		t.Fatalf("specs %d", len(cov.Specs))
	}
	got := map[string]string{}
	for _, c := range cov.Specs[0].Criteria {
		got[c.ID] = c.Verdict
		if c.ID == "QSL-ENG9-01" {
			if c.VerdictFrom == nil || c.VerdictFrom.TestKey != "olly:e2e/b_test.go:TestB/sub_a" || c.VerdictFrom.RunID != "servicing-2" {
				t.Errorf("QSL-ENG9-01 verdict_from = %+v, want the linked subtest from run servicing-2", c.VerdictFrom)
			}
		}
	}
	want := map[string]string{
		"QSL-ENG9-01": VerdictPassing,  // by alias, linked test's parent ran it
		"QSL-ENG9-02": VerdictNotRun,   // the entry names a test not linked to it: proves nothing
		"QSL-ENG9-03": VerdictFailing,  // newest per-AC result wins over the older pass
		"QSL-ENG9-04": VerdictFailing,  // the newer gate run wins over the older per-AC pass
		"QSL-ENG9-05": VerdictUntested, // no linked test asserts it
		"QSL-ENG9-06": VerdictNotRun,   // only another branch ran it
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s verdict = %q, want %q", id, got[id], w)
		}
	}
	if p := cov.Summary.Verdicts[VerdictPassing]; p != 1 {
		t.Errorf("passing = %d, want 1 (counted once)", p)
	}
	if f := cov.Summary.Verdicts[VerdictFailing]; f != 2 {
		t.Errorf("failing = %d, want 2", f)
	}
}
