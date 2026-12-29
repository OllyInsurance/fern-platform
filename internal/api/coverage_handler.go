// Package api provides domain-based REST API handlers
package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/guidewire-oss/fern-platform/pkg/logging"
)

// CoverageHandler serves requirements coverage: which spec (a Linear ticket)
// and which of its acceptance criteria each test proves, what the test does
// and how it is judged, joined to the latest result Fern holds for that test.
//
// The registry (specs, verbatim criteria, test cases, links) is imported as a
// whole snapshot from the repo that owns it (PUT /requirements); results are
// the spec_runs every reporter already sends, matched by name.
type CoverageHandler struct {
	*BaseHandler
	db     *gorm.DB
	snapMu sync.Mutex     // one snapshot write at a time
	cache  *coverageCache // built responses, nil when off (see EnableCache)
	// faults keeps each classified failed spec run's environment fault
	// across builds (a stored result does not change).
	faultMu sync.Mutex
	faults  map[int64]string
	// snapWG tracks snapshots running in the background (WaitSnapshots);
	// beforeSnapshot, when set (tests), runs first in each one.
	snapWG         sync.WaitGroup
	beforeSnapshot func()
}

// NewCoverageHandler creates a new requirements coverage handler.
func NewCoverageHandler(db *gorm.DB, logger *logging.Logger) *CoverageHandler {
	return &CoverageHandler{BaseHandler: NewBaseHandler(logger), db: db}
}

// RegisterRoutes registers the coverage routes on the user group: reading is
// what every viewer does, and importing is what CI does with the same token
// it already uses to submit test runs.
func (h *CoverageHandler) RegisterRoutes(userGroup *gin.RouterGroup) {
	userGroup.PUT("/requirements", h.importRegistry)
	userGroup.GET("/requirements/coverage", h.getCoverage)
	userGroup.GET("/requirements/coverage/snapshots", h.listSnapshots)
	userGroup.GET("/requirements/coverage/runs", h.listRuns)
	userGroup.POST("/requirements/coverage/snapshots", h.postSnapshot)
	h.registerMetaRoutes(userGroup)
	h.registerBoardRoutes(userGroup)
}

// --- import -------------------------------------------------------------------

type registryCriterion struct {
	ID            string `json:"id" binding:"required"`
	Kind          string `json:"kind"`
	Title         string `json:"title"`
	Quote         string `json:"quote"`
	BuildStatus   string `json:"build_status"`   // built | partial | not_built ("" = not assessed)
	BuildEvidence string `json:"build_evidence"` // where in the code, or what is missing
	// Why the criterion is not proven today and what would prove it. Sent flat
	// (gap_category, ...) or as the registry's own nested "gap" object.
	GapCategory string       `json:"gap_category"`
	GapReason   string       `json:"gap_reason"`
	GapPathway  string       `json:"gap_pathway"`
	GapTicket   string       `json:"gap_ticket"`
	GapSource   string       `json:"gap_source"`
	Gap         *registryGap `json:"gap"`
	// State is the criterion's master-list state (see CriterionStates); a
	// run that does not prove it shows it as the not-run reason.
	State string `json:"state"`
	// Aliases are other ids of the same criterion (an older registry id):
	// links and per-AC results may name it by any of them.
	Aliases []string `json:"aliases"`
}

// registryGap is the gap object as the registry spec files carry it.
type registryGap struct {
	Category string `json:"category"`
	Reason   string `json:"reason"`
	Pathway  string `json:"pathway"`
	Ticket   string `json:"ticket"`
	Source   string `json:"source"`
}

// GapCategories are the reasons a criterion can be unproven.
var GapCategories = []string{"not_built", "awaiting_decision", "external_dependency", "test_infra", "defect"}

func validGapCategory(c string) bool {
	if c == "" {
		return true
	}
	for _, k := range GapCategories {
		if k == c {
			return true
		}
	}
	return false
}

// normalizeGap folds the nested gap object into the flat fields (a flat
// field that is set wins) and trims them.
func (cr *registryCriterion) normalizeGap() {
	if g := cr.Gap; g != nil {
		pick := func(flat *string, nested string) {
			if strings.TrimSpace(*flat) == "" {
				*flat = nested
			}
		}
		pick(&cr.GapCategory, g.Category)
		pick(&cr.GapReason, g.Reason)
		pick(&cr.GapPathway, g.Pathway)
		pick(&cr.GapTicket, g.Ticket)
		pick(&cr.GapSource, g.Source)
	}
	for _, f := range []*string{&cr.GapCategory, &cr.GapReason, &cr.GapPathway, &cr.GapTicket, &cr.GapSource} {
		*f = strings.TrimSpace(*f)
	}
}

type registrySpec struct {
	Key       string              `json:"key" binding:"required"`
	Source    string              `json:"source"`
	Title     string              `json:"title"`
	URL       string              `json:"url"`
	State     string              `json:"state"`
	Author    string              `json:"author"`
	CreatedAt *time.Time          `json:"created_at"`
	SyncedAt  *time.Time          `json:"synced_at"`
	Criteria  []registryCriterion `json:"criteria"`
}

type registryLink struct {
	Spec     string   `json:"spec"`
	Criteria []string `json:"criteria"`
}

type registryTest struct {
	Key         string         `json:"key" binding:"required"`
	Repo        string         `json:"repo"`
	Framework   string         `json:"framework"`
	File        string         `json:"file"`
	Line        int            `json:"line"`
	Name        string         `json:"name"`
	FernProject string         `json:"fern_project"`
	MatchName   string         `json:"match_name"`
	MatchMode   string         `json:"match_mode"` // exact | suffix | regex
	MatchHint   string         `json:"match_hint"`
	Parent      string         `json:"parent"` // the parent test's key, for a subtest
	What        string         `json:"what"`
	How         string         `json:"how"`
	Note        string         `json:"note"`
	Confidence  string         `json:"confidence"`
	Evidence    string         `json:"evidence"`
	URL         string         `json:"url"`
	Links       []registryLink `json:"links"`
}

type registryImport struct {
	Source string         `json:"source"`
	GitSHA string         `json:"git_sha"`
	Specs  []registrySpec `json:"specs"`
	Tests  []registryTest `json:"tests"`
}

// importRegistry replaces the whole registry with the posted snapshot, in one
// transaction, so a reader never sees half of two registries. A link to a spec
// or criterion the snapshot does not define is rejected, not dropped: a
// silently lost link reads as an untested criterion.
func (h *CoverageHandler) importRegistry(c *gin.Context) {
	var req registryImport
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	known := map[string]map[string]string{} // spec -> criterion id or alias -> criterion id
	nCrit := 0
	for _, s := range req.Specs {
		// binding:"required" does not reach into slices, so check keys here.
		if s.Key == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "a spec has no Key"})
			return
		}
		if known[s.Key] != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate spec " + s.Key})
			return
		}
		known[s.Key] = map[string]string{}
		for k := range s.Criteria {
			cr := &s.Criteria[k]
			cr.normalizeGap()
			if !validGapCategory(cr.GapCategory) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "criterion " + s.Key + " " + cr.ID + " has unknown gap category " + cr.GapCategory +
					" (want one of " + strings.Join(GapCategories, ", ") + ")"})
				return
			}
			if cr.ID == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "a criterion of " + s.Key + " has no id"})
				return
			}
			if known[s.Key][cr.ID] != "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate criterion " + s.Key + " " + cr.ID})
				return
			}
			if !validCriterionState(cr.State) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "criterion " + s.Key + " " + cr.ID + " has unknown state " + cr.State +
					" (want one of " + strings.Join(CriterionStates, ", ") + ", or blocked:<ticket>)"})
				return
			}
			known[s.Key][cr.ID] = cr.ID
			nCrit++
		}
		// Aliases after every id, so an alias never shadows a later criterion.
		for _, cr := range s.Criteria {
			for _, a := range cr.Aliases {
				if a == "" || strings.Contains(a, ",") || known[s.Key][a] != "" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "alias " + a + " of " + s.Key + " " + cr.ID + " repeats a criterion id or alias (or is empty or has a comma)"})
					return
				}
				known[s.Key][a] = cr.ID
			}
		}
	}
	seenTests := map[string]bool{}
	nLinks := 0
	for _, t := range req.Tests {
		if t.Key == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "a test has no Key"})
			return
		}
		if seenTests[t.Key] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate test " + t.Key})
			return
		}
		seenTests[t.Key] = true
		for _, l := range t.Links {
			if known[l.Spec] == nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "test " + t.Key + " links unknown spec " + l.Spec})
				return
			}
			for k, id := range l.Criteria {
				canon := known[l.Spec][id]
				if canon == "" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "test " + t.Key + " links unknown criterion " + l.Spec + " " + id})
					return
				}
				l.Criteria[k] = canon // a link by alias lands on the criterion
			}
			nLinks += max(1, len(l.Criteria))
		}
	}

	// Built in memory, then written as a few multi-row inserts in one
	// transaction: row by row, today's registry (about 10,000 rows) took 10 s.
	var specRows, critRows, testRows, linkRows [][]interface{}
	for i, s := range req.Specs {
		src := s.Source
		if src == "" {
			src = "linear"
		}
		specRows = append(specRows, []interface{}{s.Key, src, s.Title, s.URL, s.State, s.Author, s.CreatedAt, s.SyncedAt, i})
		for j, cr := range s.Criteria {
			kind := cr.Kind
			if kind == "" {
				kind = "ac"
			}
			critRows = append(critRows, []interface{}{s.Key, cr.ID, kind, cr.Title, cr.Quote, cr.BuildStatus, cr.BuildEvidence,
				cr.GapCategory, cr.GapReason, cr.GapPathway, cr.GapTicket, cr.GapSource, j, cr.State, strings.Join(cr.Aliases, ",")})
		}
	}
	seenLink := map[[3]string]bool{}
	for _, t := range req.Tests {
		mode := t.MatchMode
		if mode == "" {
			mode = "exact"
		}
		testRows = append(testRows, []interface{}{t.Key, t.Repo, t.Framework, t.File, t.Line, t.Name, t.FernProject, t.MatchName, mode, t.MatchHint,
			t.What, t.How, t.Note, t.Confidence, t.Evidence, t.URL, t.Parent})
		for _, l := range t.Links {
			ids := l.Criteria
			if len(ids) == 0 {
				ids = []string{""}
			}
			for _, id := range ids {
				k := [3]string{t.Key, l.Spec, id}
				if !seenLink[k] {
					seenLink[k] = true
					linkRows = append(linkRows, []interface{}{t.Key, l.Spec, id})
				}
			}
		}
	}
	err := h.db.Transaction(func(tx *gorm.DB) error {
		for _, t := range []string{"requirement_links", "requirement_test_cases", "requirement_criteria", "requirement_specs"} {
			if err := tx.Exec("DELETE FROM " + t).Error; err != nil {
				return err
			}
		}
		for _, w := range []struct {
			table string
			cols  []string
			rows  [][]interface{}
		}{
			{"requirement_specs", []string{"spec_key", "source", "title", "url", "state", "author", "source_created_at", "synced_at", "position"}, specRows},
			{"requirement_criteria", []string{"spec_key", "criterion_id", "kind", "title", "quote", "build_status", "build_evidence",
				"gap_category", "gap_reason", "gap_pathway", "gap_ticket", "gap_source", "position", "state", "aliases"}, critRows},
			{"requirement_test_cases", []string{"test_key", "repo", "framework", "file", "line", "name", "fern_project", "match_name", "match_mode",
				"match_hint", "what", "how", "note", "confidence", "evidence", "url", "parent_key"}, testRows},
			{"requirement_links", []string{"test_key", "spec_key", "criterion_id"}, linkRows},
		} {
			if err := insertRows(tx, w.table, w.cols, w.rows); err != nil {
				return err
			}
		}
		return tx.Exec(`INSERT INTO requirement_imports (source, git_sha, specs, criteria, tests, links) VALUES (?,?,?,?,?,?)`,
			req.Source, req.GitSHA, len(req.Specs), nCrit, len(req.Tests), nLinks).Error
	})
	if err != nil {
		h.logger.WithError(err).Error("requirements import failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "import failed: " + err.Error()})
		return
	}
	// The new registry changes today's coverage: record it, in the
	// background (a full coverage build, about 20 s, must not hold the
	// response past the server's write timeout).
	h.snapshotInBackground("import")
	c.JSON(http.StatusOK, gin.H{"specs": len(req.Specs), "criteria": nCrit, "tests": len(req.Tests), "links": nLinks})
}

// --- read -------------------------------------------------------------------

// CoverageResult is the latest result Fern holds for one test case.
type CoverageResult struct {
	Status    string    `json:"status"`
	SpecName  string    `json:"spec_name"`
	SuiteName string    `json:"suite_name"`
	TestRunID uint      `json:"test_run_id"`
	RunID     string    `json:"run_id"`
	Branch    string    `json:"branch"`
	GitSHA    string    `json:"git_sha"`
	StartTime time.Time `json:"start_time"`
	Message   string    `json:"message,omitempty"`
	Runs      int       `json:"runs"`   // matching runs in the window that decided (not inconclusive)
	Passed    int       `json:"passed"` // of those, passed
	// GapMarker says why a skipped result was skipped: known_gap (a KNOWN GAP
	// skip), fixme (a Playwright fixme), known_defect, or "".
	GapMarker string `json:"gap_marker,omitempty"`
	// VideoURL is the recording a spec run of this name carries in the same
	// test run ("" when none), so a page needs no per-run lookups.
	VideoURL string `json:"video_url"`
}

type coverageTest struct {
	Key         string          `json:"key"`
	Repo        string          `json:"repo"`
	Framework   string          `json:"framework"`
	File        string          `json:"file"`
	Line        int             `json:"line"`
	Name        string          `json:"name"`
	FernProject string          `json:"fern_project"`
	What        string          `json:"what"`
	How         string          `json:"how"`
	Note        string          `json:"note"`
	Confidence  string          `json:"confidence"`
	Evidence    string          `json:"evidence"`
	URL         string          `json:"url"`
	Links       []registryLink  `json:"links"`
	Latest      *CoverageResult `json:"latest"`
	// DefectsLatest is a Go test's latest result in the defects pass, which
	// runs what the gate skips for a filed defect.
	DefectsLatest *CoverageResult `json:"defects_latest"`
	Parent        string          `json:"parent"`  // the parent test's key, for a subtest
	Verdict       string          `json:"verdict"` // this test's own verdict (see Verdicts)
	// Inconclusive counts the runs newer than Latest (or DefectsLatest) whose
	// result failed because the environment was broken (see envFault). They
	// decide nothing: Latest is the newest decided result in the window.
	// InconclusiveReason and InconclusiveRun describe the newest of them.
	Inconclusive       int             `json:"inconclusive"`
	InconclusiveReason string          `json:"inconclusive_reason"`
	InconclusiveRun    *verdictSource  `json:"inconclusive_run"`
	Metadata           json.RawMessage `json:"metadata"` // stored metadata, kind test
	ancestors          map[string]bool // keys of every test above this one
	matchName          string          `json:"-"`
	matchMode          string          `json:"-"`
	matchHint          string          `json:"-"`
}

type coverageCriterion struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Title         string `json:"title"`
	Quote         string `json:"quote"`
	BuildStatus   string `json:"build_status"`
	BuildEvidence string `json:"build_evidence"`
	// Verdict comes from the most specific linked test result (see Verdicts);
	// VerdictFrom is the test that set it, nil when no test is linked.
	Verdict     string          `json:"verdict"`
	VerdictFrom *verdictSource  `json:"verdict_from"`
	DecidedBy   []string        `json:"decided_by"`   // every test that set the verdict
	Gap         *coverageGap    `json:"gap"`          // why it is unproven, from the registry; nil when none
	Metadata    json.RawMessage `json:"metadata"`     // stored metadata, kind criterion
	GapMetadata json.RawMessage `json:"gap_metadata"` // stored metadata, kind gap
	Tests       []string        `json:"tests"`
	State       string          `json:"state"`   // master-list state, "" when not recorded
	Aliases     []string        `json:"aliases"` // other ids of this criterion
	// RunResult is the criterion's result in the run a run= query chose;
	// absent from the window view.
	RunResult *runResult `json:"run_result,omitempty"`

	gapCategory, gapReason, gapPathway, gapTicket, gapSource string
}

// coverageGap is a criterion's registry gap: why it is not proven today and
// the step that would prove it.
type coverageGap struct {
	Category string `json:"category"`
	Reason   string `json:"reason"`
	Pathway  string `json:"pathway"`
	Ticket   string `json:"ticket"`
	Source   string `json:"source"`
}

// verdictSource names the test result a criterion verdict came from.
type verdictSource struct {
	TestKey   string     `json:"test_key"`
	SpecName  string     `json:"spec_name"`
	Status    string     `json:"status"`
	RunID     string     `json:"run_id"`
	StartTime *time.Time `json:"start_time"`
}

type coverageSpec struct {
	Key       string              `json:"key"`
	Source    string              `json:"source"`
	Title     string              `json:"title"`
	URL       string              `json:"url"`
	State     string              `json:"state"`
	Author    string              `json:"author"`
	SyncedAt  *time.Time          `json:"synced_at"`
	Metadata  json.RawMessage     `json:"metadata" gorm:"-"`
	Summary   coverageSummary     `json:"summary" gorm:"-"`
	Criteria  []coverageCriterion `json:"criteria" gorm:"-"`
	SpecTests []string            `json:"spec_tests" gorm:"-"` // linked to the spec, no single criterion
	// RunSummary counts the chosen run's results (run= only).
	RunSummary *runSummary `json:"run_summary,omitempty" gorm:"-"`
}

// coverageSummary counts criteria per verdict, and the unproven ones (every
// verdict but passing) per gap category; Unexplained have no gap category.
type coverageSummary struct {
	Criteria    int            `json:"criteria"`
	Verdicts    map[string]int `json:"verdicts"`
	Gaps        map[string]int `json:"gaps"`
	Unexplained int            `json:"unexplained"`
}

func newSummary() coverageSummary {
	g := make(map[string]int, len(GapCategories))
	for _, k := range GapCategories {
		g[k] = 0
	}
	return coverageSummary{Verdicts: newVerdictCounts(), Gaps: g}
}

func (s *coverageSummary) add(cr *coverageCriterion) {
	s.Criteria++
	s.Verdicts[cr.Verdict]++
	if cr.Verdict == VerdictPassing {
		return
	}
	if cr.Gap != nil && cr.Gap.Category != "" {
		s.Gaps[cr.Gap.Category]++
	} else {
		s.Unexplained++
	}
}

// summarize sets every criterion's verdict and gap, and the counts per spec
// and overall.
func summarize(specs []coverageSpec, byKey map[string]*coverageTest) coverageSummary {
	return summarizeWith(specs, byKey, nil)
}

// summarizeWith is summarize, letting a per-AC run result in the window
// decide a criterion when it is newer than its tests' (see coverage_window_ac.go).
func summarizeWith(specs []coverageSpec, byKey map[string]*coverageTest, acw []acEntry) coverageSummary {
	sum := newSummary()
	for i := range specs {
		s := &specs[i]
		s.Summary = newSummary()
		for j := range s.Criteria {
			cr := &s.Criteria[j]
			ts := make([]*coverageTest, 0, len(cr.Tests))
			for _, k := range cr.Tests {
				if t := byKey[k]; t != nil {
					ts = append(ts, t)
				}
			}
			cr.Verdict, cr.DecidedBy = criterionVerdict(ts)
			if cr.DecidedBy == nil {
				cr.DecidedBy = []string{}
			}
			cr.VerdictFrom = nil
			if len(cr.DecidedBy) > 0 {
				src := &verdictSource{TestKey: cr.DecidedBy[0]}
				if t := byKey[src.TestKey]; t != nil {
					if _, r := t.outcome(); r != nil {
						st := r.StartTime
						src.SpecName, src.Status, src.RunID, src.StartTime = r.SpecName, r.Status, r.RunID, &st
					}
				}
				cr.VerdictFrom = src
			}
			if len(acw) > 0 {
				applyWindowAC(s.Key, cr, byKey, acw)
			}
			cr.Gap = nil
			if cr.gapCategory+cr.gapReason+cr.gapPathway+cr.gapTicket+cr.gapSource != "" {
				cr.Gap = &coverageGap{Category: cr.gapCategory, Reason: cr.gapReason, Pathway: cr.gapPathway, Ticket: cr.gapTicket, Source: cr.gapSource}
			}
			s.Summary.add(cr)
			sum.add(cr)
		}
	}
	return sum
}

type specRunRow struct {
	ProjectID string
	SpecName  string
	SuiteName string
	Status    string
	TestRunID uint
	RunID     string
	Branch    string
	GitSHA    string
	StartTime time.Time `gorm:"-"`
	Start     dbTime    `gorm:"column:start_time"` // scanned; copied to StartTime
	Message   string
	Detail    string // message, description and metadata of a result that did not pass
	ID        int64  // the spec run
	// EnvHealth and EnvReason are the test run's own environment marker
	// (metadata env_health, env_health_reason).
	EnvHealth string
	EnvReason string
	// DefectsPass marks a run of the Go defects pass (test run metadata
	// pass=defects).
	DefectsPass bool
}

// getCoverage returns the registry with each test's latest result.
// Query: branch (default main; "any" for every branch), days (default 30).
func (h *CoverageHandler) getCoverage(c *gin.Context) {
	if run := strings.TrimSpace(c.Query("run")); run != "" {
		h.runCoverage(c, run)
		return
	}
	branch := c.DefaultQuery("branch", DefaultCoverageBranch)
	days, _ := strconv.Atoi(c.DefaultQuery("days", strconv.Itoa(DefaultCoverageDays)))
	if days <= 0 || days > 365 {
		days = DefaultCoverageDays
	}
	if h.serveCached(c, branch, days) {
		return
	}
	body, err := h.coverageBody(branch, days)
	if err != nil {
		h.logger.WithError(err).Error("coverage lookup failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, body)
}

// coverageBody computes the GET /requirements/coverage response.
func (h *CoverageHandler) coverageBody(branch string, days int) (gin.H, error) {
	return h.coverageBodyFor(branch, days, nil)
}

// coverageBodyFor is coverageBody, or with sel the response for that run
// alone (see coverage_run.go).
func (h *CoverageHandler) coverageBodyFor(branch string, days int, sel *runSelection) (gin.H, error) {
	rep, err := h.computeCoverageIn(branch, days, sel)
	if err != nil {
		return nil, err
	}
	specs, tests := rep.specs, rep.tests
	meta, err := h.loadAllMeta()
	if err != nil {
		return nil, err
	}
	for i := range specs {
		specs[i].Metadata = meta.get(MetaSpec, specs[i].Key)
		for j := range specs[i].Criteria {
			cr := &specs[i].Criteria[j]
			k := specs[i].Key + ":" + cr.ID
			cr.Metadata, cr.GapMetadata = meta.get(MetaCriterion, k), meta.get(MetaGap, k)
			// Metadata kept under an older id (an alias) still belongs here.
			for _, a := range cr.Aliases {
				ak := specs[i].Key + ":" + a
				if string(cr.Metadata) == string(emptyObject) {
					cr.Metadata = meta.get(MetaCriterion, ak)
				}
				if string(cr.GapMetadata) == string(emptyObject) {
					cr.GapMetadata = meta.get(MetaGap, ak)
				}
			}
		}
	}
	for _, t := range tests {
		t.Metadata = meta.get(MetaTest, t.Key)
	}

	var imp struct {
		Source     string
		GitSHA     string
		ImportedAt *time.Time
	}
	h.db.Raw(`SELECT source, git_sha, imported_at FROM requirement_imports ORDER BY id DESC LIMIT 1`).Scan(&imp)

	body := gin.H{
		"generated_at": time.Now().UTC(),
		"branch":       branch,
		"days":         days,
		"import":       gin.H{"source": imp.Source, "git_sha": imp.GitSHA, "imported_at": imp.ImportedAt},
		"summary":      rep.summary,
		"specs":        specs,
		"tests":        tests,
	}
	if sel != nil {
		body["run"] = gin.H{"ci_run_id": sel.CIRunID, "test_runs": sel.TestRuns, "projects": sel.Projects, "started_at": sel.StartedAt,
			"branch": sel.Branch, "git_sha": sel.GitSHA, "summary": rep.run, "unmatched": rep.unmatched}
	}
	return body, nil
}

// The window the coverage page reads by default, and the one a snapshot
// records.
const (
	DefaultCoverageBranch = "main"
	DefaultCoverageDays   = 30
)

// coverageReport is the registry with every verdict decided.
type coverageReport struct {
	specs     []coverageSpec
	tests     []*coverageTest
	summary   coverageSummary
	run       runSummary // run= only
	unmatched []string   // run= only: ac_ids no criterion has
}

// computeCoverage reads the registry, attaches each test's latest result in
// the window and decides every verdict. It is what GET /requirements/coverage
// shows and what a snapshot stores.
func (h *CoverageHandler) computeCoverage(branch string, days int) (*coverageReport, error) {
	return h.computeCoverageIn(branch, days, nil)
}

// computeCoverageIn is computeCoverage, or with sel from that run's results
// alone, plus each criterion's binary run result.
func (h *CoverageHandler) computeCoverageIn(branch string, days int, sel *runSelection) (*coverageReport, error) {
	var specs []coverageSpec
	if err := h.db.Raw(`SELECT spec_key AS key, source, title, url, state, author, synced_at FROM requirement_specs ORDER BY position`).Scan(&specs).Error; err != nil {
		return nil, err
	}
	var crits []struct {
		SpecKey, CriterionID, Kind, Title, Quote, BuildStatus, BuildEvidence string
		GapCategory, GapReason, GapPathway, GapTicket, GapSource             string
		State, Aliases                                                       string
	}
	if err := h.db.Raw(`SELECT spec_key, criterion_id, kind, title, quote, build_status, build_evidence,
		gap_category, gap_reason, gap_pathway, gap_ticket, gap_source, state, aliases FROM requirement_criteria ORDER BY spec_key, position`).Scan(&crits).Error; err != nil {
		return nil, err
	}
	var links []struct{ TestKey, SpecKey, CriterionID string }
	if err := h.db.Raw(`SELECT test_key, spec_key, criterion_id FROM requirement_links ORDER BY test_key, spec_key, criterion_id`).Scan(&links).Error; err != nil {
		return nil, err
	}
	var rows []struct {
		TestKey, Repo, Framework, File, Name, FernProject, MatchName, MatchMode, MatchHint, What, How, Note, Confidence, Evidence, URL, ParentKey string
		Line                                                                                                                                      int
	}
	if err := h.db.Raw(`SELECT test_key, repo, framework, file, line, name, fern_project, match_name, match_mode, match_hint, what, how, note, confidence, evidence, url, parent_key
		FROM requirement_test_cases ORDER BY repo, file, line`).Scan(&rows).Error; err != nil {
		return nil, err
	}

	tests := make([]*coverageTest, 0, len(rows))
	byKey := map[string]*coverageTest{}
	projects := map[string]bool{}
	for _, r := range rows {
		t := &coverageTest{Key: r.TestKey, Repo: r.Repo, Framework: r.Framework, File: r.File, Line: r.Line, Name: r.Name,
			FernProject: r.FernProject, What: r.What, How: r.How, Note: r.Note, Confidence: r.Confidence, Evidence: r.Evidence,
			URL: r.URL, Parent: r.ParentKey, Links: []registryLink{}, matchName: r.MatchName, matchMode: r.MatchMode, matchHint: r.MatchHint}
		tests = append(tests, t)
		byKey[t.Key] = t
		if r.FernProject != "" {
			projects[r.FernProject] = true
		}
	}

	linkAncestors(byKey)

	specIdx := map[string]int{}
	for i := range specs {
		specIdx[specs[i].Key] = i
		specs[i].Criteria = []coverageCriterion{}
		specs[i].SpecTests = []string{}
	}
	critIdx := map[string]int{}
	for _, cr := range crits {
		i, ok := specIdx[cr.SpecKey]
		if !ok {
			continue
		}
		critIdx[cr.SpecKey+"\x00"+cr.CriterionID] = len(specs[i].Criteria)
		specs[i].Criteria = append(specs[i].Criteria, coverageCriterion{ID: cr.CriterionID, Kind: cr.Kind, Title: cr.Title, Quote: cr.Quote,
			BuildStatus: cr.BuildStatus, BuildEvidence: cr.BuildEvidence, gapCategory: cr.GapCategory, gapReason: cr.GapReason,
			gapPathway: cr.GapPathway, gapTicket: cr.GapTicket, gapSource: cr.GapSource, Tests: []string{},
			State: cr.State, Aliases: splitAliases(cr.Aliases)})
	}
	for _, l := range links {
		i, ok := specIdx[l.SpecKey]
		t := byKey[l.TestKey]
		if !ok || t == nil {
			continue
		}
		if l.CriterionID == "" {
			specs[i].SpecTests = append(specs[i].SpecTests, l.TestKey)
		} else if j, ok := critIdx[l.SpecKey+"\x00"+l.CriterionID]; ok {
			specs[i].Criteria[j].Tests = append(specs[i].Criteria[j].Tests, l.TestKey)
		}
		n := len(t.Links)
		if n == 0 || t.Links[n-1].Spec != l.SpecKey {
			t.Links = append(t.Links, registryLink{Spec: l.SpecKey, Criteria: []string{}})
			n++
		}
		if l.CriterionID != "" {
			t.Links[n-1].Criteria = append(t.Links[n-1].Criteria, l.CriterionID)
		}
	}

	var runIDs []uint
	if sel != nil {
		runIDs = sel.TestRuns
	}
	if err := h.attachResults(tests, projects, branch, days, runIDs); err != nil {
		return nil, err
	}
	for _, t := range tests {
		t.Verdict, _ = t.outcome()
	}
	var acw []acEntry
	if sel == nil && len(projects) > 0 {
		var err error
		if acw, err = h.loadWindowACResults(branch, days); err != nil {
			return nil, err
		}
	}
	summary := summarizeWith(specs, byKey, acw)
	rep := &coverageReport{specs: specs, tests: tests, summary: summary}
	if sel != nil {
		entries, err := h.loadACResults(sel.TestRuns)
		if err != nil {
			return nil, err
		}
		rep.run, rep.unmatched = applyRun(specs, byKey, entries)
	}
	return rep, nil
}

func splitAliases(s string) []string {
	out := []string{}
	for _, a := range strings.Split(s, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// attachResults finds, for every test case, the newest spec run in its Fern
// project within the window whose name matches it, plus how many matching
// runs passed. Go tests match their top-level name exactly (a subtest is
// "TestX/sub", a separate row); Playwright tests match the end of the
// reported title path, and the file name must appear in it too, because
// reporters prefix the project and file differently.
//
// With runIDs, only those test runs count (no window, any branch).
func (h *CoverageHandler) attachResults(tests []*coverageTest, projects map[string]bool, branch string, days int, runIDs []uint) error {
	if len(projects) == 0 {
		return nil
	}
	ps := make([]string, 0, len(projects))
	for p := range projects {
		ps = append(ps, p)
	}
	q := `SELECT sp.id, tr.project_id, sp.spec_name, sr.suite_name, sp.status, tr.id AS test_run_id, tr.run_id, tr.branch, tr.commit_sha AS git_sha,
	             COALESCE(sp.start_time, tr.start_time) AS start_time, SUBSTR(COALESCE(NULLIF(sp.error_message, ''), sp.description, ''), 1, 400) AS message,
	             CASE WHEN sp.status = 'passed' THEN '' ELSE SUBSTR(COALESCE(sp.error_message, '') || ` + sqlNewline + ` || COALESCE(sp.description, '') || ` + sqlNewline + ` || COALESCE(CAST(sp.metadata AS TEXT), ''), 1, 4000) END AS detail,
	             COALESCE(tr.metadata->>'pass', '') = 'defects' AS defects_pass,
	             COALESCE(tr.metadata->>'env_health', '') AS env_health, COALESCE(tr.metadata->>'env_health_reason', '') AS env_reason
	      FROM spec_runs sp
	      JOIN suite_runs sr ON sr.id = sp.suite_run_id
	      JOIN test_runs tr ON tr.id = sr.test_run_id
	      WHERE tr.project_id IN ? AND sp.deleted_at IS NULL AND tr.deleted_at IS NULL`
	args := []interface{}{ps}
	if len(runIDs) > 0 {
		q += ` AND tr.id IN ?`
		args = append(args, runIDs)
	} else {
		q += ` AND tr.start_time > ?`
		args = append(args, time.Now().Add(-time.Duration(days)*24*time.Hour))
	}
	if branch != "any" && len(runIDs) == 0 {
		q += ` AND tr.branch = ?`
		args = append(args, branch)
	}
	q += ` ORDER BY tr.start_time DESC, sp.id DESC`
	var rows []specRunRow
	if err := h.db.Raw(q, args...).Scan(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		rows[i].StartTime = rows[i].Start.Time
	}

	// The Go defects pass (test run metadata pass=defects, names prefixed
	// "defects/") re-runs the subtests the gate skips for a filed defect. Its
	// results only ever decide a defect test, never anything else.
	var gate, defects resultIndex
	gate.rows, defects.rows = rows, rows
	gate.init(func(r specRunRow) bool { return !r.DefectsPass && !strings.HasPrefix(r.SpecName, GoDefectsPrefix) })
	defects.init(func(r specRunRow) bool { return r.DefectsPass || strings.HasPrefix(r.SpecName, GoDefectsPrefix) })

	// A failed result is inconclusive when its full error shows an
	// environment fault. The full text is large, so it is fetched only for
	// the failures a lookup reaches: each round classifies what the last one
	// asked for, until no lookup needs more (a skipped inconclusive run makes
	// the next older one the candidate).
	faults := h.knownFaults()
	gate.faults, defects.faults = faults, faults
	defer h.keepFaults(faults)
	for round := 0; ; round++ {
		pending := map[int64]bool{}
		gate.pending, defects.pending = pending, pending
		for _, t := range tests {
			t.Latest, t.DefectsLatest = nil, nil
			t.Inconclusive, t.InconclusiveReason, t.InconclusiveRun = 0, "", nil
			if t.FernProject == "" || t.matchName == "" {
				continue
			}
			var inc inconclusiveRuns
			t.Latest, inc = gate.lookup(t.FernProject, t.matchName, t.matchMode, t.matchHint)
			if t.Framework == "go" {
				name := GoDefectsPrefix + t.matchName
				if t.matchMode == "regex" {
					name = "^" + regexp.QuoteMeta(GoDefectsPrefix) + strings.TrimPrefix(t.matchName, "^")
				}
				var dinc inconclusiveRuns
				t.DefectsLatest, dinc = defects.lookup(t.FernProject, name, t.matchMode, t.matchHint)
				inc.add(dinc)
			}
			t.Inconclusive, t.InconclusiveReason, t.InconclusiveRun = inc.count, inc.reason, inc.newest
		}
		if len(pending) == 0 {
			break
		}
		if round >= maxFaultRounds {
			// Never expected: each round classifies every failure it reached.
			h.logger.Error("coverage: inconclusive classification did not settle")
			break
		}
		if err := h.classifyFailures(pending, faults); err != nil {
			return err
		}
	}
	return h.attachVideos(tests)
}

// knownFaults is a copy of the faults classified by earlier builds.
func (h *CoverageHandler) knownFaults() map[int64]string {
	h.faultMu.Lock()
	defer h.faultMu.Unlock()
	m := make(map[int64]string, len(h.faults))
	for k, v := range h.faults {
		m[k] = v
	}
	return m
}

// keepFaults stores a build's classified faults for the next build.
func (h *CoverageHandler) keepFaults(m map[int64]string) {
	const maxKept = 200000
	if len(m) > maxKept {
		return
	}
	h.faultMu.Lock()
	h.faults = m
	h.faultMu.Unlock()
}

// maxFaultRounds bounds the classification rounds of attachResults, and
// lookahead is how many runs past an unclassified failure a lookup queues.
const (
	maxFaultRounds = 50
	lookahead      = 8
)

// classifyFailures reads the full error of each pending failed spec run and
// records its environment fault ("" for a product failure) in faults.
func (h *CoverageHandler) classifyFailures(pending map[int64]bool, faults map[int64]string) error {
	ids := make([]int64, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
		faults[id] = "" // a row that vanished is a product failure
	}
	const batch = 500
	for i := 0; i < len(ids); i += batch {
		var rows []struct {
			ID   int64
			Text string
		}
		if err := h.db.Raw(`SELECT id, COALESCE(error_message, '') || `+sqlNewline+` || COALESCE(stack_trace, '') AS text FROM spec_runs WHERE id IN ?`,
			ids[i:min(i+batch, len(ids))]).Scan(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			faults[r.ID] = envFault(r.Text)
		}
	}
	return nil
}

// attachVideos sets each latest result's video: of the spec runs with that
// name in that test run that carry one, the last in suite then spec order
// (what listing the run's suites and spec runs and keeping the last video per
// name gives).
func (h *CoverageHandler) attachVideos(tests []*coverageTest) error {
	runSet, nameSet := map[uint]bool{}, map[string]bool{}
	for _, t := range tests {
		if r := t.Latest; r != nil && r.SpecName != "" {
			runSet[r.TestRunID], nameSet[r.SpecName] = true, true
		}
	}
	if len(runSet) == 0 {
		return nil
	}
	runs := make([]uint, 0, len(runSet))
	for id := range runSet {
		runs = append(runs, id)
	}
	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	var rows []struct {
		TestRunID uint
		SpecName  string
		VideoURL  string
	}
	if err := h.db.Raw(`SELECT sr.test_run_id, sp.spec_name, sp.video_url FROM spec_runs sp JOIN suite_runs sr ON sr.id = sp.suite_run_id
		WHERE sr.test_run_id IN ? AND sp.spec_name IN ? AND sp.video_url <> '' AND sp.deleted_at IS NULL AND sr.deleted_at IS NULL
		ORDER BY sr.id, sp.id`, runs, names).Scan(&rows).Error; err != nil {
		return err
	}
	video := map[string]string{}
	for _, r := range rows {
		video[strconv.FormatUint(uint64(r.TestRunID), 10)+"\x00"+r.SpecName] = r.VideoURL
	}
	for _, t := range tests {
		if r := t.Latest; r != nil {
			r.VideoURL = video[strconv.FormatUint(uint64(r.TestRunID), 10)+"\x00"+r.SpecName]
		}
	}
	return nil
}

// sqlNewline is a string literal holding one newline, in SQL that Postgres
// and SQLite (the tests' database) both read. Postgres' E'\n' is not SQLite.
const sqlNewline = "'\n'"

// GoDefectsPrefix starts every spec_run name of the Go defects pass.
const GoDefectsPrefix = "defects/"

// resultIndex looks up spec runs by test name. rows are newest first.
type resultIndex struct {
	rows      []specRunRow
	exact     map[string][]int // project\x00name -> row indexes, newest first
	byProject map[string][]int
	// faults holds the environment fault of each classified failed row ("" a
	// product failure); a failed row not in it is added to pending. With
	// faults nil, a row is classified from its own Detail.
	faults  map[int64]string
	pending map[int64]bool
}

// inconclusiveRuns counts the runs whose result was inconclusive and names
// the newest.
type inconclusiveRuns struct {
	count  int
	reason string
	newest *verdictSource
}

func (a *inconclusiveRuns) add(b inconclusiveRuns) {
	a.count += b.count
	if b.newest != nil && (a.newest == nil || b.newest.StartTime.After(*a.newest.StartTime)) {
		a.reason, a.newest = b.reason, b.newest
	}
}

// fault is the environment fault of row i, if it failed; ok is false when its
// full error has not been classified yet.
func (x *resultIndex) fault(i int) (reason string, ok bool) {
	r := x.rows[i]
	if r.Status != "failed" {
		return "", true
	}
	if m := runEnvFault(r.EnvHealth, r.EnvReason); m != "" {
		return m, true
	}
	if x.faults == nil {
		return envFault(r.Detail), true
	}
	if f, ok := x.faults[r.ID]; ok {
		return f, true
	}
	if x.pending != nil {
		x.pending[r.ID] = true
	}
	return "", false
}

func (x *resultIndex) init(keep func(specRunRow) bool) {
	x.exact, x.byProject = map[string][]int{}, map[string][]int{}
	for i, r := range x.rows {
		if !keep(r) {
			continue
		}
		k := r.ProjectID + "\x00" + r.SpecName
		x.exact[k] = append(x.exact[k], i)
		x.byProject[r.ProjectID] = append(x.byProject[r.ProjectID], i)
	}
}

// match is the latest decided result of the test named name (exact, suffix
// or regex) in project, or nil.
func (x *resultIndex) match(project, name, mode, hint string) *CoverageResult {
	r, _ := x.lookup(project, name, mode, hint)
	return r
}

// lookup is match plus the inconclusive runs it passed over. A run whose
// matching instances failed, every failed one for an environment fault, is
// inconclusive: it never decides, and the next older run in the window does.
// While a failure still awaits classification lookup returns nil (the caller
// classifies x.pending and asks again).
func (x *resultIndex) lookup(project, name, mode, hint string) (*CoverageResult, inconclusiveRuns) {
	rows := x.rows
	var hits []int
	if mode == "regex" {
		re, err := regexp.Compile(name)
		if err != nil {
			return nil, inconclusiveRuns{}
		}
		for _, i := range x.byProject[project] {
			if re.MatchString(rows[i].SpecName) {
				hits = append(hits, i)
			}
		}
	} else if mode == "suffix" {
		for _, i := range x.byProject[project] {
			n := rows[i].SpecName
			if strings.HasSuffix(n, name) && (hint == "" || strings.Contains(n+" "+rows[i].SuiteName, hint)) {
				hits = append(hits, i)
			}
		}
	} else {
		hits = x.exact[project+"\x00"+name]
		// go test reports a subtest's spaces as underscores.
		if len(hits) == 0 && strings.Contains(name, " ") {
			hits = x.exact[project+"\x00"+strings.ReplaceAll(name, " ", "_")]
		}
	}
	var inc inconclusiveRuns
	if len(hits) == 0 {
		return nil, inc
	}
	sort.SliceStable(hits, func(a, b int) bool { return rows[hits[a]].StartTime.After(rows[hits[b]].StartTime) })

	// Walk the runs newest first. A run whose failed instances all failed
	// for an environment fault is inconclusive and passed over; the first
	// other run decides, and older runs are not classified.
	start := len(hits)
	waiting := 0 // runs scanned since the first unclassified failure
	for k := 0; k < len(hits); {
		id := rows[hits[k]].TestRunID
		end := k
		for end < len(hits) && rows[hits[end]].TestRunID == id {
			end++
		}
		reason, failed, decides, unknown := "", false, false, false
		// A run marked unhealthy (env_health) decides only through a pass.
		// Its skips are passed over like its failures: a test that skips on
		// a missing dependency ("kafka event watcher unavailable") says
		// nothing about the product either.
		if m := runEnvFault(rows[hits[k]].EnvHealth, rows[hits[k]].EnvReason); m != "" && !anyPassed(rows, hits[k:end]) {
			failed, reason = true, m
		} else {
			for _, i := range hits[k:end] {
				if rows[i].Status != "failed" {
					continue
				}
				failed = true
				f, ok := x.fault(i)
				if !ok {
					// Not classified yet: keep queueing the failures of the
					// next few runs too, so a streak of inconclusive runs
					// settles in a few rounds rather than one per run.
					unknown = true
					continue
				}
				if f == "" {
					decides = true
					break
				}
				if reason == "" {
					reason = f
				}
			}
			if !failed {
				if m := skippedForOutage(rows, hits[k:end]); m != "" {
					failed, reason = true, m
				}
			}
		}
		if waiting > 0 || unknown {
			if waiting++; waiting > lookahead || !failed || decides {
				return nil, inconclusiveRuns{}
			}
			k = end
			continue
		}
		if !failed || decides {
			start = k
			break
		}
		inc.count++
		if inc.newest == nil {
			r := rows[hits[k]]
			st := r.StartTime
			inc.reason = reason
			inc.newest = &verdictSource{SpecName: r.SpecName, Status: "inconclusive", RunID: r.RunID, StartTime: &st}
		}
		k = end
	}
	if waiting > 0 {
		return nil, inconclusiveRuns{}
	}
	hits = hits[start:]
	if len(hits) == 0 {
		return nil, inc
	}
	r := rows[hits[0]]
	// A parametrised test reports several instances per run: the newest
	// run failed if any of its instances failed.
	status := r.Status
	for _, i := range hits {
		if rows[i].TestRunID != r.TestRunID {
			break
		}
		if rows[i].Status == "failed" {
			status, r = "failed", rows[i]
			break
		}
	}
	res := &CoverageResult{Status: status, SpecName: r.SpecName, SuiteName: r.SuiteName, TestRunID: r.TestRunID, RunID: r.RunID,
		Branch: r.Branch, GitSHA: r.GitSHA, StartTime: r.StartTime, Message: r.Message}
	if status == "skipped" {
		// Every skipped instance of the newest run may say why.
		for _, i := range hits {
			if rows[i].TestRunID != r.TestRunID {
				break
			}
			if rows[i].Status == "skipped" {
				if m := gapMarker(rows[i].Detail); m != "" {
					res.GapMarker = m
					if l := markerLine(rows[i].Detail); l != "" {
						res.Message = l
					}
					break
				}
			}
		}
	}
	// Per run: passed only when every matching instance in it passed.
	perRun := map[uint]string{}
	order := []uint{}
	for _, i := range hits {
		id := rows[i].TestRunID
		prev, ok := perRun[id]
		if !ok {
			order = append(order, id)
			perRun[id] = rows[i].Status
		} else if prev == "passed" && rows[i].Status != "passed" {
			perRun[id] = rows[i].Status
		}
	}
	for _, id := range order {
		res.Runs++
		if perRun[id] == "passed" {
			res.Passed++
		}
	}
	return res, inc
}

// skippedForOutage is "declared outage" when the rows at idx are skips and
// each one's STEP SKIP line names another test's declared outage (olly
// tests/e2e/helpers/step.go): a sign-up refused while identity's mailer was
// cut says nothing about the product (main CI run 39144106667, spec 484
// NFR-01). A known gap or defect marker keeps the skip deciding.
func skippedForOutage(rows []specRunRow, idx []int) string {
	n := 0
	for _, i := range idx {
		if rows[i].Status != "skipped" {
			return ""
		}
		if gapMarker(rows[i].Detail) != "" || !reSkipOutage.MatchString(rows[i].Detail) {
			return ""
		}
		n++
	}
	if n == 0 {
		return ""
	}
	return "declared outage"
}

// anyPassed reports whether any of the rows at idx passed.
func anyPassed(rows []specRunRow, idx []int) bool {
	for _, i := range idx {
		if rows[i].Status == "passed" {
			return true
		}
	}
	return false
}

// maxSQLParams keeps one statement under SQLite's 32,766 bound parameters
// (Postgres allows 65,535).
const maxSQLParams = 30000

// insertRows writes rows into table as multi-row INSERTs of at most
// maxSQLParams parameters each.
func insertRows(tx *gorm.DB, table string, cols []string, rows [][]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	one := "(" + strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",") + ")"
	per := max(1, maxSQLParams/len(cols))
	for i := 0; i < len(rows); i += per {
		chunk := rows[i:min(i+per, len(rows))]
		args := make([]interface{}, 0, len(chunk)*len(cols))
		for _, r := range chunk {
			args = append(args, r...)
		}
		q := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES " + strings.TrimSuffix(strings.Repeat(one+",", len(chunk)), ",")
		if err := tx.Exec(q, args...).Error; err != nil {
			return err
		}
	}
	return nil
}
