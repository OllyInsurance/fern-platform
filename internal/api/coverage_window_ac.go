package api

import (
	"strings"
	"time"
)

// --- per-AC runs in the window view --------------------------------------------
//
// A per-AC run (coverage=per_ac, see coverage_run.go) may carry no spec runs at
// all: a backend run reports each criterion it decided in test run
// metadata.ac_results, naming the Go test that asserted it. The window view
// (GET /requirements/coverage, the overview) reads results through registry
// tests matched to spec runs, so without this such a run decided nothing there
// and its criteria read "not run" (owner decision 2026-12-29: they count).
//
// An entry decides a criterion only when:
//   - its ac_id (or an alias) is the criterion, within the entry's spec;
//   - its test names a registry test linked to that criterion, or the Go
//     parent of one (a run of TestX runs TestX/sub). An entry naming any other
//     test, or none, proves nothing: only a test that asserts the criterion
//     may move it;
//   - it is the newest such entry, and newer than the result that set the
//     criterion's verdict from its tests. Newest wins, as it does between UI
//     runs; in one run a fail beats a pass beats a not_run.
//
// The verdict stays one value per criterion, so nothing is counted twice, and
// verdict_from names the linked test so the backend/frontend split places it.

// loadWindowACResults reads every ac_result of the per-AC runs in the window.
func (h *CoverageHandler) loadWindowACResults(branch string, days int) ([]acEntry, error) {
	q := `SELECT id FROM test_runs WHERE metadata->>'coverage' = 'per_ac' AND deleted_at IS NULL AND start_time > ?`
	args := []interface{}{time.Now().Add(-time.Duration(days) * 24 * time.Hour)}
	if branch != "any" {
		q += ` AND branch = ?`
		args = append(args, branch)
	}
	var ids []uint
	if err := h.db.Raw(q, args...).Scan(&ids).Error; err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return h.loadACResults(ids)
}

// namesLinkedTest returns the key of the criterion's linked test that the
// entry's test name is, or is the parent of; "" when none.
func namesLinkedTest(name string, cr *coverageCriterion, byKey map[string]*coverageTest) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for _, k := range cr.Tests {
		t := byKey[k]
		if t == nil {
			continue
		}
		if name == t.Key || name == t.Name || (t.matchMode == "exact" && name == t.matchName) ||
			isDescendant(t.Name, name) || (t.Framework == "go" && isDescendant(t.matchName, name)) {
			return k
		}
	}
	return ""
}

func (cr *coverageCriterion) hasID(id string) bool {
	id = strings.TrimSpace(id)
	if id == cr.ID {
		return true
	}
	for _, a := range cr.Aliases {
		if a == id {
			return true
		}
	}
	return false
}

// applyWindowAC lets the newest qualifying per-AC entry decide cr when it is
// newer than the test result that decided it.
func applyWindowAC(specKey string, cr *coverageCriterion, byKey map[string]*coverageTest, entries []acEntry) {
	var best *acEntry
	var bestKey, bestStatus string
	for i := range entries {
		e := &entries[i]
		if (e.Spec != "" && e.Spec != specKey) || !cr.hasID(e.ACID) {
			continue
		}
		key := namesLinkedTest(e.Test, cr, byKey)
		if key == "" {
			continue
		}
		st := e.Status
		if st == "" {
			st = e.runStatus
		}
		st = normRunStatus(st)
		if best == nil || e.startTime.After(best.startTime) ||
			(e.startTime.Equal(best.startTime) && runRank[st] > runRank[bestStatus]) {
			best, bestKey, bestStatus = e, key, st
		}
	}
	if best == nil {
		return
	}
	if f := cr.VerdictFrom; f != nil && f.StartTime != nil && !best.startTime.After(*f.StartTime) {
		return
	}
	verdict, status := VerdictNotRun, "skipped"
	switch bestStatus {
	case RunPass:
		verdict, status = VerdictPassing, "passed"
	case RunFail:
		verdict, status = VerdictFailing, "failed"
	}
	st := best.startTime
	cr.Verdict, cr.DecidedBy = verdict, []string{bestKey}
	cr.VerdictFrom = &verdictSource{TestKey: bestKey, SpecName: best.Test, Status: status, RunID: best.ciRunID, StartTime: &st}
}
