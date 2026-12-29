package api

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// --- per-AC runs ----------------------------------------------------------------
//
// A per-AC run is one pipeline run (every Fern test run sharing metadata
// ci_run_id) whose reporter says, per acceptance criterion, what happened:
//
//	spec run metadata.ac_results = [{ac_id, spec?, status, reason?, clip_url?, start_ms?, end_ms?, test?}]
//	test run metadata.ac_results = the same, for criteria no single test ran
//	test run metadata.coverage   = "per_ac" (marks the run for run=latest and the run list)
//
// GET /requirements/coverage?run=<ci_run_id|run_id|latest> then judges every
// criterion from that run alone, binary: pass, fail or not_run. A criterion
// the run says nothing about is not_run, with the reason the registry gives
// it (its master-list state: blocked, not_built, needs_decision,
// no_live_spec; otherwise no_test).

// Run statuses.
const (
	RunPass   = "pass"
	RunFail   = "fail"
	RunNotRun = "not_run"
)

// CriterionStates are the registry states of a criterion (the master list's).
// "blocked" may carry the blocking ticket: "blocked:olly#3085". "retired": the
// master list no longer holds it; kept so old links resolve, never counted.
var CriterionStates = []string{"decided", "needs_decision", "no_live_spec", "not_built", "blocked", "retired"}

func validCriterionState(s string) bool {
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "blocked:") {
		return strings.TrimSpace(strings.TrimPrefix(s, "blocked:")) != ""
	}
	for _, k := range CriterionStates {
		if k == s {
			return true
		}
	}
	return false
}

// acResult is one entry of a reporter's ac_results.
type acResult struct {
	ACID    string `json:"ac_id"`
	Spec    string `json:"spec"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	ClipURL string `json:"clip_url"`
	// VideoURL, StartS and EndS point at the segment of the journey's one
	// video (one video per spec) that shows this criterion.
	VideoURL string   `json:"video_url"`
	StartS   *float64 `json:"start_s"`
	EndS     *float64 `json:"end_s"`
	StartMs  *int64   `json:"start_ms"`
	EndMs    *int64   `json:"end_ms"`
	Test     string   `json:"test"`
}

// runResult is one criterion's result in the chosen run.
type runResult struct {
	Status string `json:"status"` // pass | fail | not_run
	// Reason: for not_run, why (the reporter's own reason, or blocked,
	// not_built, needs_decision, no_live_spec, no_test); for fail, the
	// reporter's message when it sent one.
	Reason       string `json:"reason,omitempty"`
	ReasonDetail string `json:"reason_detail,omitempty"` // the blocking ticket, or what no_test means here
	ClipURL      string `json:"clip_url,omitempty"`
	StartMs      *int64 `json:"start_ms,omitempty"`
	EndMs        *int64 `json:"end_ms,omitempty"`
	Test         string `json:"test,omitempty"`      // the registry test key, when known
	SpecName     string `json:"spec_name,omitempty"` // the Fern spec run that reported it
	TestRunID    uint   `json:"test_run_id,omitempty"`
	VideoURL     string `json:"video_url,omitempty"` // the journey video the reporter named, else the whole test's recording
	// StartS and EndS: the criterion's segment in VideoURL, in seconds.
	StartS *float64 `json:"start_s,omitempty"`
	EndS   *float64 `json:"end_s,omitempty"`
	From   string   `json:"from"` // ac_result | test | none
}

type runCounts struct {
	Criteria int `json:"criteria"`
	Pass     int `json:"pass"`
	Fail     int `json:"fail"`
	NotRun   int `json:"not_run"`
}

func (c *runCounts) add(status string) {
	c.Criteria++
	switch status {
	case RunPass:
		c.Pass++
	case RunFail:
		c.Fail++
	default:
		c.NotRun++
	}
}

// runSummary counts every criterion, and apart the decided scope (state
// decided, or no state recorded).
type runSummary struct {
	runCounts
	Decided runCounts `json:"decided"`
}

func (s *runSummary) add(cr *coverageCriterion) {
	if cr.State == "retired" {
		return
	}
	s.runCounts.add(cr.RunResult.Status)
	if cr.State == "" || cr.State == "decided" {
		s.Decided.add(cr.RunResult.Status)
	}
}

// runSelection is the test runs a run= query chose.
type runSelection struct {
	CIRunID   string    `json:"ci_run_id"`
	TestRuns  []uint    `json:"test_runs"`
	Projects  []string  `json:"projects"`
	StartedAt time.Time `json:"started_at"`
	Branch    string    `json:"branch"`
	GitSHA    string    `json:"git_sha"`
}

type runRow struct {
	ID        uint
	ProjectID string
	RunID     string
	CIRunID   string
	Branch    string
	GitSHA    string
	StartTime time.Time
	Metadata  string
}

// ciRun is the run's ci_run_id, else its Fern run_id.
func (r runRow) ciRun() string {
	if r.CIRunID != "" {
		return r.CIRunID
	}
	return r.RunID
}

const runRowCols = `id, project_id, COALESCE(run_id, '') AS run_id, COALESCE(metadata->>'ci_run_id', '') AS ci_run_id, COALESCE(branch, '') AS branch,
	COALESCE(commit_sha, '') AS git_sha, start_time, COALESCE(CAST(metadata AS TEXT), '') AS metadata`

// selectRun resolves run= to its test runs: "latest" is the newest run
// marked coverage=per_ac; anything else is a ci_run_id, or a Fern run_id.
// nil when nothing matches.
func (h *CoverageHandler) selectRun(run string) (*runSelection, error) {
	id := run
	if run == "latest" {
		var rows []runRow
		if err := h.db.Raw(`SELECT ` + runRowCols + ` FROM test_runs WHERE metadata->>'coverage' = 'per_ac' AND deleted_at IS NULL
			ORDER BY start_time DESC, id DESC LIMIT 1`).Scan(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, nil
		}
		if id = rows[0].CIRunID; id == "" {
			id = rows[0].RunID
		}
	}
	var rows []runRow
	if err := h.db.Raw(`SELECT `+runRowCols+` FROM test_runs WHERE (metadata->>'ci_run_id' = ? OR run_id = ?) AND deleted_at IS NULL
		ORDER BY start_time, id`, id, id).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	sel := &runSelection{CIRunID: id, StartedAt: rows[0].StartTime, Branch: rows[0].Branch, GitSHA: rows[0].GitSHA}
	seen := map[string]bool{}
	for _, r := range rows {
		sel.TestRuns = append(sel.TestRuns, r.ID)
		if !seen[r.ProjectID] {
			seen[r.ProjectID] = true
			sel.Projects = append(sel.Projects, r.ProjectID)
		}
	}
	return sel, nil
}

// acEntry is an ac_result with where it came from.
type acEntry struct {
	acResult
	specName  string
	testRunID uint
	videoURL  string
	runStatus string    // the spec run's own status, for an entry with none
	startTime time.Time // the test run's start
	ciRunID   string    // the test run's ci_run_id, else its run_id
}

func parseACResults(raw string) []acResult {
	if strings.TrimSpace(raw) == "" || !strings.Contains(raw, "ac_results") {
		return nil
	}
	var m struct {
		ACResults []acResult `json:"ac_results"`
	}
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	return m.ACResults
}

// loadACResults reads every ac_result the selected test runs carry.
func (h *CoverageHandler) loadACResults(testRuns []uint) ([]acEntry, error) {
	var out []acEntry
	var trs []runRow
	if err := h.db.Raw(`SELECT `+runRowCols+` FROM test_runs WHERE id IN ? ORDER BY id`, testRuns).Scan(&trs).Error; err != nil {
		return nil, err
	}
	byID := map[uint]runRow{}
	for _, tr := range trs {
		byID[tr.ID] = tr
		for _, r := range parseACResults(tr.Metadata) {
			out = append(out, acEntry{acResult: r, testRunID: tr.ID, startTime: tr.StartTime, ciRunID: tr.ciRun()})
		}
	}
	var sps []struct {
		SpecName  string
		Status    string
		TestRunID uint
		VideoURL  string
		Metadata  string
	}
	if err := h.db.Raw(`SELECT sp.spec_name, sp.status, sr.test_run_id, COALESCE(sp.video_url, '') AS video_url, COALESCE(CAST(sp.metadata AS TEXT), '') AS metadata
		FROM spec_runs sp JOIN suite_runs sr ON sr.id = sp.suite_run_id
		WHERE sr.test_run_id IN ? AND sp.deleted_at IS NULL AND sr.deleted_at IS NULL ORDER BY sr.id, sp.id`, testRuns).Scan(&sps).Error; err != nil {
		return nil, err
	}
	for _, sp := range sps {
		for _, r := range parseACResults(sp.Metadata) {
			tr := byID[sp.TestRunID]
			out = append(out, acEntry{acResult: r, specName: sp.SpecName, testRunID: sp.TestRunID, videoURL: sp.VideoURL, runStatus: sp.Status,
				startTime: tr.StartTime, ciRunID: tr.ciRun()})
		}
	}
	return out, nil
}

// normRunStatus maps a reported status to pass, fail or not_run.
func normRunStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pass", "passed", "passing":
		return RunPass
	case "fail", "failed", "failing", "broken", "timedout":
		return RunFail
	default:
		return RunNotRun
	}
}

var runRank = map[string]int{RunNotRun: 0, RunPass: 1, RunFail: 2}

// notRunReason is why a criterion the run did not prove is not run, from its
// registry state.
func notRunReason(cr *coverageCriterion) (string, string) {
	switch {
	case strings.HasPrefix(cr.State, "blocked"):
		return "blocked", strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(cr.State, "blocked"), ":"))
	case cr.State == "needs_decision", cr.State == "no_live_spec", cr.State == "not_built", cr.State == "retired":
		return cr.State, ""
	case cr.BuildStatus == "not_built":
		return "not_built", ""
	case len(cr.Tests) > 0:
		return "no_test", "its linked tests did not run in this run"
	default:
		return "no_test", "no test proves it yet"
	}
}

// applyRun sets every criterion's run_result and the run summaries. Results
// are matched by criterion id or alias (within spec, when the entry names
// one); for one criterion a fail beats a pass beats a not_run. A criterion
// with no entry takes its linked tests' result in the run, else not_run.
// It returns the ac_ids that matched no criterion.
func applyRun(specs []coverageSpec, byKey map[string]*coverageTest, entries []acEntry) (runSummary, []string) {
	type pos struct{ i, j int }
	index := map[string][]pos{}
	for i := range specs {
		for j := range specs[i].Criteria {
			cr := &specs[i].Criteria[j]
			for _, id := range append([]string{cr.ID}, cr.Aliases...) {
				index[id] = append(index[id], pos{i, j})
			}
		}
	}
	best := map[pos]*runResult{}
	unmatched := []string{}
	missed := map[string]bool{}
	for _, e := range entries {
		hit := false
		for _, p := range index[strings.TrimSpace(e.ACID)] {
			if e.Spec != "" && specs[p.i].Key != e.Spec {
				continue
			}
			hit = true
			status := e.Status
			if status == "" {
				status = e.runStatus
			}
			video := e.videoURL
			if e.VideoURL != "" {
				video = e.VideoURL
			}
			r := &runResult{Status: normRunStatus(status), Reason: e.Reason, ClipURL: e.ClipURL, StartMs: e.StartMs, EndMs: e.EndMs,
				Test: e.Test, SpecName: e.specName, TestRunID: e.testRunID, VideoURL: video, StartS: e.StartS, EndS: e.EndS, From: "ac_result"}
			cur := best[p]
			// Higher rank wins; at equal rank the first with a clip.
			if cur == nil || runRank[r.Status] > runRank[cur.Status] || (runRank[r.Status] == runRank[cur.Status] && !hasMedia(cur) && hasMedia(r)) {
				best[p] = r
			}
		}
		if !hit && !missed[e.ACID] {
			missed[e.ACID] = true
			unmatched = append(unmatched, e.ACID)
		}
	}
	var sum runSummary
	for i := range specs {
		s := &specs[i]
		var ss runSummary
		for j := range s.Criteria {
			cr := &s.Criteria[j]
			r := best[pos{i, j}]
			if r == nil {
				r = fromTests(cr, byKey)
			}
			if r.Status == RunNotRun && r.Reason == "" {
				r.Reason, r.ReasonDetail = notRunReason(cr)
			}
			cr.RunResult = r
			ss.add(cr)
			sum.add(cr)
		}
		s.RunSummary = &ss
	}
	sort.Strings(unmatched)
	return sum, unmatched
}

// fromTests is a criterion's result from its linked tests' results in the run
// (attachResults read only the run): passing is pass, failing or a defect is
// fail, anything else not run.
func fromTests(cr *coverageCriterion, byKey map[string]*coverageTest) *runResult {
	r := &runResult{Status: RunNotRun, From: "none"}
	switch cr.Verdict {
	case VerdictPassing:
		r.Status = RunPass
	case VerdictFailing, VerdictDefect:
		r.Status = RunFail
	default:
		return r
	}
	r.From = "test"
	if len(cr.DecidedBy) > 0 {
		r.Test = cr.DecidedBy[0]
		if t := byKey[r.Test]; t != nil {
			if _, res := t.outcome(); res != nil {
				r.SpecName, r.TestRunID, r.VideoURL = res.SpecName, res.TestRunID, res.VideoURL
				if r.Status == RunFail {
					r.Reason = res.Message
				}
			}
		}
	}
	return r
}

// runCoverage answers GET /requirements/coverage?run=...
func (h *CoverageHandler) runCoverage(c *gin.Context, run string) {
	sel, err := h.selectRun(run)
	if err != nil {
		h.logger.WithError(err).Error("coverage run lookup failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if sel == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "no run " + run})
		return
	}
	body, err := h.coverageBodyFor(DefaultCoverageBranch, DefaultCoverageDays, sel)
	if err != nil {
		h.logger.WithError(err).Error("coverage lookup failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, body)
}

// listRuns: GET /requirements/coverage/runs?limit=N lists the per-AC runs,
// newest first, for a run picker.
func (h *CoverageHandler) listRuns(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var rows []runRow
	if err := h.db.Raw(`SELECT `+runRowCols+` FROM test_runs WHERE metadata->>'coverage' = 'per_ac' AND deleted_at IS NULL
		ORDER BY start_time DESC, id DESC LIMIT ?`, limit*20).Scan(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	type item struct {
		CIRunID   string    `json:"ci_run_id"`
		StartedAt time.Time `json:"started_at"`
		Branch    string    `json:"branch"`
		GitSHA    string    `json:"git_sha"`
		Projects  []string  `json:"projects"`
		TestRuns  int       `json:"test_runs"`
		ACResults int       `json:"ac_results"`
		ids       []uint
	}
	var out []*item
	byID := map[string]*item{}
	for _, r := range rows {
		id := r.CIRunID
		if id == "" {
			id = r.RunID
		}
		it := byID[id]
		if it == nil {
			if len(out) >= limit {
				continue
			}
			it = &item{CIRunID: id, StartedAt: r.StartTime, Branch: r.Branch, GitSHA: r.GitSHA, Projects: []string{}}
			byID[id] = it
			out = append(out, it)
		}
		if r.StartTime.Before(it.StartedAt) {
			it.StartedAt = r.StartTime
		}
		it.TestRuns++
		it.ids = append(it.ids, r.ID)
		found := false
		for _, p := range it.Projects {
			found = found || p == r.ProjectID
		}
		if !found {
			it.Projects = append(it.Projects, r.ProjectID)
		}
	}
	for _, it := range out {
		entries, err := h.loadACResults(it.ids)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		it.ACResults = len(entries)
	}
	if out == nil {
		out = []*item{}
	}
	c.JSON(http.StatusOK, gin.H{"runs": out})
}

// dbTime scans a timestamp that Postgres returns as a time and SQLite (the
// tests' database) returns as text when it is computed (COALESCE).
type dbTime struct{ time.Time }

func (t *dbTime) Scan(v interface{}) error {
	switch x := v.(type) {
	case nil:
		t.Time = time.Time{}
	case time.Time:
		t.Time = x
	case []byte:
		return t.parse(string(x))
	case string:
		return t.parse(x)
	default:
		return fmt.Errorf("dbTime: cannot scan %T", v)
	}
	return nil
}

func (t *dbTime) parse(s string) error {
	for _, f := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
		if p, err := time.Parse(f, s); err == nil {
			t.Time = p
			return nil
		}
	}
	return fmt.Errorf("dbTime: cannot parse %q", s)
}

// Value lets gorm treat dbTime as a column type.
func (t dbTime) Value() (driver.Value, error) { return t.Time, nil }

// hasMedia: the result points at something a reviewer can watch for it.
func hasMedia(r *runResult) bool { return r.ClipURL != "" || (r.VideoURL != "" && r.StartS != nil) }
