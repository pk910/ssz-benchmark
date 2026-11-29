package main

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnmeasured(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{".github/workflows/ci.yml", true},
		{"examples/basic/go.mod", true},
		{"README.md", true},
		{"docs/usage.md", true},
		{"ssz/encoder_test.go", true},
		{"ssz/testdata/block.ssz", true},
		{"LICENSE", true},
		{"go.mod", false},
		{"go.sum", false},
		{"ssz/encoder.go", false},
		{"cmd/dynssz-gen/main.go", false},
		{"codegen/templates/marshal.tmpl", false},
	} {
		if got := unmeasured(tc.path); got != tc.want {
			t.Errorf("unmeasured(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// pairRun is one pass of a comparison: base and head of one seed.
func pairRun(job int64, pass int, seed string, base, head float64) []sample {
	mk := func(side string, v float64) sample {
		return sample{JobID: job, Side: side, Engine: "Codegen", Object: "FuluState", Op: "Unmarshal", Seed: seed, Pass: pass,
			Iters: 2, Ns: v, Cycles: v, Instrs: 1000, Bytes: 64, Allocs: 1}
	}
	return []sample{mk("base", base), mk("head", head)}
}

func TestSeedPairs(t *testing.T) {
	// Two seeds, each repeated in many jobs: seed 1 runs the head 10% slower
	// than its base, seed 2 1% slower. Repeats of a seed are one layout, so
	// the result has two pairs, not forty.
	var runs []sample
	for job := int64(1); job <= 20; job++ {
		drift := 1 + float64(job%3)/100 // the machine drifts between jobs
		runs = append(runs, pairRun(job, 0, "1", 100*drift, 110*drift)...)
		runs = append(runs, pairRun(job, 1, "2", 200*drift, 202*drift)...)
	}
	// A seed only the head ran under has no pair.
	runs = append(runs, sample{JobID: 21, Side: "head", Engine: "Codegen", Object: "FuluState", Op: "Unmarshal", Seed: "3", Ns: 999, Cycles: 999, Instrs: 1000})
	rs := summarizeRuns(runs)
	if len(rs) != 1 {
		t.Fatalf("%d results", len(rs))
	}
	c := rs[0].Cycles
	if rs[0].N != 2 || c.PN != 2 {
		t.Fatalf("N %d, PN %v: want one pair per seed", rs[0].N, c.PN)
	}
	// The head of each seed is its base times the median ratio of its passes,
	// so the drift between jobs does not enter the deltas.
	if math.Abs(c.PMed-5.5) > 1e-9 || math.Abs(c.DMin-1) > 1e-9 || math.Abs(c.DMax-10) > 1e-9 {
		t.Fatalf("per-seed deltas: median %v, min %v, max %v", c.PMed, c.DMin, c.DMax)
	}
	// Two seeds that disagree by 9 points leave a wide band: not a change.
	if c.changed(0.5) {
		t.Fatalf("two scattered seeds count as a change: %+v", c)
	}

	// A head-only operation stays head-only.
	head := []sample{{JobID: 1, Side: "head", Engine: "Codegen", Object: "FuluState", Op: "Marshal", Seed: "1", Ns: 5, Cycles: 5}}
	if rs := summarizeRuns(head); len(rs) != 1 || !rs[0].Baseline {
		t.Fatalf("head-only: %+v", rs)
	}
}

func TestWorkChanged(t *testing.T) {
	r := func(deltas ...float64) result {
		var base, head []float64
		for _, d := range deltas {
			base = append(base, 1000)
			head = append(head, 1000*(1+d/100))
		}
		return result{Instrs: compareMetric(base, head)}
	}
	for _, tc := range []struct {
		name      string
		r         result
		threshold float64
		want      bool
	}{
		{"every seed moved", r(2, 2.1, 1.9, 2), instrMoved, true},
		{"layout padding both ways", r(0.6, -0.4, 0.7, -0.5), instrMoved, false},
		{"one seed off", r(0, 0, 0, 3), instrMoved, false},
		{"below the operation's own noise", r(2, 2.1, 1.9, 2), 4, false},
	} {
		got, ok := tc.r.workChanged(tc.threshold)
		if !ok || got != tc.want {
			t.Errorf("%s: changed %v (ok %v), want %v", tc.name, got, ok, tc.want)
		}
	}
	nf := noiseFloor{InstrPerLeaf: map[string]float64{"Codegen/FuluBlock/SizeSSZ": 2}}
	if b := nf.instrBand(result{Engine: "Codegen", Object: "FuluBlock", Op: "SizeSSZ"}); b != 4 {
		t.Fatalf("instruction band %v, want 4", b)
	}
	if b := nf.instrBand(result{Engine: "Codegen", Object: "FuluState", Op: "Unmarshal"}); b != instrMoved {
		t.Fatalf("instruction band %v, want %v", b, instrMoved)
	}
}

func TestSameBoot(t *testing.T) {
	s := func(job int64) sample { return sample{JobID: job} }
	boots := map[int64]string{1: "a", 2: "a", 3: "b", 4: "b", 5: "c"}
	// Both commits have runs of boot a and b: the newest common one counts.
	h, b, boot, mixed := sameBoot([]sample{s(1), s(3)}, []sample{s(2), s(4)}, boots)
	if boot != "b" || mixed || len(h) != 1 || len(b) != 1 || h[0].JobID != 3 || b[0].JobID != 4 {
		t.Fatalf("common boot: %v %v %q %v", h, b, boot, mixed)
	}
	// No common boot: all runs, flagged.
	h, b, _, mixed = sameBoot([]sample{s(1)}, []sample{s(5)}, boots)
	if !mixed || len(h) != 1 || len(b) != 1 {
		t.Fatalf("no common boot: %v %v %v", h, b, mixed)
	}
}

// testScheduler is a scheduler over a fresh database with the given open
// pull requests, without a git repository (every change counts as one).
func testScheduler(t *testing.T) (*scheduler, *store, string) {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config{harnessDir: t.TempDir(), mainBranch: "master"}
	s := &scheduler{cfg: cfg, db: db, prs: newPRCache("o/r", "")}
	hash, err := subjectHash(cfg.harnessDir, subjectByName(subjectDynSSZ))
	if err != nil {
		t.Fatal(err)
	}
	return s, db, hash
}

func finishedJob(t *testing.T, db *store, j *job, harness string, ago time.Duration) {
	t.Helper()
	if err := db.insertJob(j); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE jobs SET state = ?, harness = ?, finished = ? WHERE id = ?`, stateDone, harness, time.Now().Add(-ago).Unix(), j.ID); err != nil {
		t.Fatal(err)
	}
}

func TestOpenPRsAfterHarnessChange(t *testing.T) {
	s, db, hash := testScheduler(t)
	// An own pull request and a fork's, both last measured with an earlier
	// harness version.
	s.prs.byHead["feature"] = pullRequest{Number: 7, HeadRef: "feature", HeadSHA: "h7", BaseRef: "master"}
	s.prs.forks = []forkPR{{Number: 8, HeadSHA: "h8", Label: "someone:fix", BaseRef: "master"}}
	finishedJob(t, db, &job{Kind: kindCommit, Branch: "feature", HeadSHA: "h7", BaseSHA: "m", PR: 7}, "old", time.Hour)
	finishedJob(t, db, &job{Kind: kindCommit, Branch: "pr/8", HeadSHA: "h8", BaseSHA: "m", PR: 8}, "old", time.Hour)

	if c, _ := s.candidates(); len(c) != 2 {
		t.Fatalf("%d candidates: forks count as pull requests", len(c))
	}
	if j, _ := s.idleJob(); j != nil {
		t.Fatalf("a head without a job of the current harness was planned: %+v", j)
	}
	s.requeueOpenPRs()
	queued, err := db.scanJobs(db.db.Query(`SELECT `+jobColumns+` FROM jobs WHERE state = ? ORDER BY id`, stateQueued))
	if err != nil || len(queued) != 2 {
		t.Fatalf("queued %d, %v", len(queued), err)
	}
	for _, j := range queued {
		if j.Refinement || j.BaseSHA != "m" || (j.HeadSHA == "h8" && j.Branch != "pr/8") {
			t.Fatalf("requeued job: %+v", j)
		}
	}
	// Queued once: the next tick finds the waiting jobs.
	s.requeueOpenPRs()
	var n int
	_ = db.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE state = ?`, stateQueued).Scan(&n)
	if n != 2 {
		t.Fatalf("%d queued after a second tick", n)
	}
	// Once measured with the current harness, the heads are refined.
	_, _ = db.db.Exec(`UPDATE jobs SET state = ?, harness = ?, finished = ? WHERE state = ?`, stateDone, hash, time.Now().Unix(), stateQueued)
	if j, _ := s.idleJob(); j == nil || (j.HeadSHA != "h7" && j.HeadSHA != "h8") {
		t.Fatalf("no refinement of the pull request heads: %+v", j)
	}
}

func TestBranchJobsLinkedToLatePR(t *testing.T) {
	s, db, hash := testScheduler(t)
	// The branch was pushed and measured before its pull request existed.
	finishedJob(t, db, &job{Kind: kindCommit, Branch: "late", HeadSHA: "h", BaseSHA: "m"}, hash, time.Hour)
	s.prs.byHead["late"] = pullRequest{Number: 9, HeadRef: "late", HeadSHA: "h", BaseRef: "master"}
	if c, _ := s.candidates(); len(c) != 0 {
		t.Fatalf("candidates before linking: %d", len(c))
	}
	s.resolvePRs()
	heads, err := db.prHeads(9)
	if err != nil || len(heads) != 1 || heads[0].HeadSHA != "h" {
		t.Fatalf("pull request heads after linking: %v, %v", heads, err)
	}
	if c, _ := s.candidates(); len(c) != 1 || c[0].weight != weightPRHead {
		t.Fatalf("candidates after linking: %+v", c)
	}
}

func TestIdleSaturation(t *testing.T) {
	s, db, hash := testScheduler(t)
	// One pull request has seen every seed set, long ago; three others ran
	// once, just now.
	s.prs.byHead["old"] = pullRequest{Number: 1, HeadRef: "old", HeadSHA: "sat", BaseRef: "master"}
	for i := 0; i < seedSets; i++ {
		finishedJob(t, db, &job{Kind: kindCommit, Branch: "old", HeadSHA: "sat", BaseSHA: "m", PR: 1}, hash, 72*time.Hour)
	}
	for n := 2; n <= 4; n++ {
		ref, sha := fmt.Sprintf("new%d", n), fmt.Sprintf("fresh%d", n)
		s.prs.byHead[ref] = pullRequest{Number: n, HeadRef: ref, HeadSHA: sha, BaseRef: "master"}
		finishedJob(t, db, &job{Kind: kindCommit, Branch: ref, HeadSHA: sha, BaseSHA: "m", PR: n}, hash, time.Minute)
	}
	plan, err := s.idlePlan(idleHorizon)
	if err != nil || len(plan) < 3*saturatedEvery {
		t.Fatalf("plan of %d: %v", len(plan), err)
	}
	// The unsaturated heads first, a saturated run every saturatedEvery-th.
	for i, j := range plan[:3*saturatedEvery] {
		if sat := j.HeadSHA == "sat"; sat != (i%saturatedEvery == saturatedEvery-1) {
			t.Fatalf("run %d is %s", i, j.HeadSHA)
		}
	}
}

func TestFirstRunsOfPRHead(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	st := &localStore{db: db, local: "ctl"}
	head := strings.Repeat("a", 40)
	j := &job{Kind: kindCommit, Subject: subjectDynSSZ, Branch: "f", HeadSHA: head, BaseSHA: "m", PR: 3, Runner: "ctl"}
	finishedJob(t, db, j, "h", time.Minute)
	if err := st.queueFirstRuns(j); err != nil {
		t.Fatal(err)
	}
	queued, _ := db.scanJobs(db.db.Query(`SELECT `+jobColumns+` FROM jobs WHERE state = ?`, stateQueued))
	if len(queued) != prFirstRuns-1 {
		t.Fatalf("%d first runs queued, want %d", len(queued), prFirstRuns-1)
	}
	for _, q := range queued {
		if !q.Refinement || q.PR != 3 || q.Priority != 0 || q.BaseSHA != "m" {
			t.Fatalf("first run: %+v", q)
		}
	}
	// A refinement run's finish queues nothing more, nor does a job without
	// a pull request.
	if err := st.queueFirstRuns(&job{Kind: kindCommit, Subject: subjectDynSSZ, HeadSHA: head, BaseSHA: "m", PR: 3, Refinement: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.queueFirstRuns(&job{Kind: kindCommit, Subject: subjectDynSSZ, HeadSHA: "x", BaseSHA: "m"}); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = db.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE state = ?`, stateQueued).Scan(&n)
	if n != prFirstRuns-1 {
		t.Fatalf("%d queued", n)
	}
}
