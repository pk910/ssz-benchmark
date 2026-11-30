package main

import (
	"math"
)

// commitValue is the pooled value of one operation of a commit: the
// medians over every run that measured the commit, on whichever side of a
// job, with one harness version.
type commitValue struct {
	Subject, SHA, Harness             string
	Engine, Object, Op                string
	JobID                             int64 // newest job that measured it
	N                                 int   // runs
	Threads                           int   // threads the counters covered when all were counted (0: one)
	Ns, Cycles, Instrs, Bytes, Allocs float64
	CVNs, CVCycles                    float64 // spread of the runs, percent
}

// seedValue is the value of one operation of a commit under one layout
// seed in one boot of the machine: the medians over its runs there. Two
// commits compare through the seeds both were run under, as the layout a
// seed fixes moves the value of an operation by more than most changes.
type seedValue struct {
	Boot, Seed                        string
	JobID                             int64 // newest job that measured it
	Ns, Cycles, Instrs, Bytes, Allocs float64
}

// seedRow is the value of one operation of a commit under one seed, as
// stored.
type seedRow struct {
	SHA, Harness string
	Leaf         leaf
	seedValue
}

// seedPair compares one operation of two commits over the layout seeds
// both were run under: per figure the median over those seeds of head ÷
// base (zero where a side has no value), each side's median over them,
// and how many they are.
type seedPair struct {
	Ratio, Head, Base metricSet
	Seeds             int
}

// foldSeeds reduces the values of one operation to one per seed: within
// the given boot when oneBoot is set, else the median over the boots a
// seed was run in.
func foldSeeds(vals []seedValue, boot string, oneBoot bool) map[string]metricSet {
	groups := make(map[string][]seedValue, len(vals))
	for _, v := range vals {
		if oneBoot && v.Boot != boot {
			continue
		}
		groups[v.Seed] = append(groups[v.Seed], v)
	}
	out := make(map[string]metricSet, len(groups))
	for seed, g := range groups {
		pick := func(f func(seedValue) float64) float64 {
			xs := make([]float64, 0, len(g))
			for _, v := range g {
				if x := f(v); x > 0 {
					xs = append(xs, x)
				}
			}
			return median(xs)
		}
		out[seed] = metricSet{
			Ns:     pick(func(v seedValue) float64 { return v.Ns }),
			Cycles: pick(func(v seedValue) float64 { return v.Cycles }),
			Instrs: pick(func(v seedValue) float64 { return v.Instrs }),
			Bytes:  pick(func(v seedValue) float64 { return v.Bytes }),
			Allocs: pick(func(v seedValue) float64 { return v.Allocs }),
		}
	}
	return out
}

// metricFigures lists the figures of a metricSet in a fixed order.
func metricFigures(m *metricSet) [5]*float64 {
	return [5]*float64{&m.Ns, &m.Cycles, &m.Instrs, &m.Bytes, &m.Allocs}
}

// sharedBoot is the newest boot both commits were measured in; ok is
// false when they have none in common.
func sharedBoot(head, base map[leaf][]seedValue) (boot string, ok bool) {
	inBase := make(map[string]bool, 4)
	for _, vals := range base {
		for _, v := range vals {
			inBase[v.Boot] = true
		}
	}
	var newest int64 = -1
	for _, vals := range head {
		for _, v := range vals {
			if inBase[v.Boot] && v.JobID > newest {
				newest, boot = v.JobID, v.Boot
			}
		}
	}
	return boot, newest >= 0
}

// pairSeeds compares the values per seed of one operation of two commits.
// With a boot only the values of that boot count.
func pairSeeds(head, base []seedValue, boot string, oneBoot bool) seedPair {
	hs, bs := foldSeeds(head, boot, oneBoot), foldSeeds(base, boot, oneBoot)
	var ratios, heads, bases [5][]float64
	var p seedPair
	for seed, h := range hs {
		b, ok := bs[seed]
		if !ok {
			continue
		}
		p.Seeds++
		hf, bf := metricFigures(&h), metricFigures(&b)
		for i := range hf {
			heads[i] = append(heads[i], *hf[i])
			bases[i] = append(bases[i], *bf[i])
			if *hf[i] > 0 && *bf[i] > 0 {
				ratios[i] = append(ratios[i], *hf[i] / *bf[i])
			}
		}
	}
	rf, hf, bf := metricFigures(&p.Ratio), metricFigures(&p.Head), metricFigures(&p.Base)
	for i := range rf {
		*rf[i], *hf[i], *bf[i] = median(ratios[i]), median(heads[i]), median(bases[i])
	}
	return p
}

// pairCommits compares every operation of two sets of values per seed,
// within the newest boot both have (over every boot when they share
// none). An operation one side lacks is left out.
func pairCommits(head, base map[leaf][]seedValue) map[leaf]seedPair {
	boot, oneBoot := sharedBoot(head, base)
	out := make(map[leaf]seedPair, len(head))
	for l, hv := range head {
		if bv, ok := base[l]; ok {
			out[l] = pairSeeds(hv, bv, boot, oneBoot)
		}
	}
	return out
}

// chainValues gives each commit of a history (oldest first) its value of
// one operation for a chart. The pooled value of a commit depends on the
// layouts it happened to be run under, so the line follows the changes
// instead: from one measured commit to the next the values differ by
// their change over the seeds both were run under (pairSeeds), and the
// level of the line is the one that fits the commits' own values best
// (the mean of their logarithms, a commit counting with its number of
// seeds). Where two neighbours share no seed the line starts anew at its
// own level. ok is false for a commit without a value.
func chainValues(commits [][]seedValue) (values []metricSet, ok []bool) {
	values, ok = make([]metricSet, len(commits)), make([]bool, len(commits))
	own := make([]metricSet, len(commits))
	weight := make([]float64, len(commits))
	measured := make([]int, 0, len(commits))
	for i, vals := range commits {
		folded := foldSeeds(vals, "", false)
		if len(folded) == 0 {
			continue
		}
		var figures [5][]float64
		for _, m := range folded {
			for k, x := range metricFigures(&m) {
				if *x > 0 {
					figures[k] = append(figures[k], *x)
				}
			}
		}
		for k, x := range metricFigures(&own[i]) {
			*x = median(figures[k])
		}
		ok[i], weight[i] = true, float64(len(folded))
		measured = append(measured, i)
	}
	steps := make([]metricSet, len(measured)) // of a measured commit against the one before it
	for n := 1; n < len(measured); n++ {
		head, base := commits[measured[n]], commits[measured[n-1]]
		l := leaf{}
		boot, oneBoot := sharedBoot(map[leaf][]seedValue{l: head}, map[leaf][]seedValue{l: base})
		steps[n] = pairSeeds(head, base, boot, oneBoot).Ratio
	}
	owns, weights, ratios := make([]float64, len(measured)), make([]float64, len(measured)), make([]float64, len(measured))
	for k := range metricFigures(&metricSet{}) {
		for n, i := range measured {
			owns[n], weights[n], ratios[n] = *metricFigures(&own[i])[k], weight[i], *metricFigures(&steps[n])[k]
		}
		for n, x := range chainFigure(owns, weights, ratios) {
			*metricFigures(&values[measured[n]])[k] = x
		}
	}
	return values, ok
}

// chainFigure is the chain of one figure over the measured commits of a
// history, oldest first: own is each commit's own value, weight what it
// counts with for the level, and steps[n] the ratio of commit n to the
// one before it (zero: the two do not compare, the line starts anew). A
// commit without a value of its own gets none.
func chainFigure(own, weight, steps []float64) []float64 {
	out := make([]float64, len(own))
	for start := 0; start < len(own); {
		// One stretch of commits linked by their steps.
		end := start + 1
		for end < len(own) && steps[end] > 0 && own[end-1] > 0 && own[end] > 0 {
			end++
		}
		shape := make([]float64, end-start)
		shape[0] = 1
		var fit, total float64
		for n := start; n < end; n++ {
			if n > start {
				shape[n-start] = shape[n-start-1] * steps[n]
			}
			if own[n] > 0 {
				fit += weight[n] * math.Log(own[n]/shape[n-start])
				total += weight[n]
			}
		}
		for n := start; n < end && total > 0; n++ {
			out[n] = shape[n-start] * math.Exp(fit/total)
		}
		start = end
	}
	return out
}

// seedRows reads the stored values per seed that match a condition.
func (s *store) seedRows(cond string, args ...any) ([]seedRow, error) {
	rows, err := s.db.Query(`SELECT sha, harness, engine, object, op, boot, seed, job_id, ns, cycles, instrs, bytes, allocs FROM commit_seed_values WHERE `+cond, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []seedRow
	for rows.Next() {
		var r seedRow
		if err := rows.Scan(&r.SHA, &r.Harness, &r.Leaf.Engine, &r.Leaf.Object, &r.Leaf.Op, &r.Boot, &r.Seed, &r.JobID, &r.Ns, &r.Cycles, &r.Instrs, &r.Bytes, &r.Allocs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// commitSeeds returns the values per seed of some commits of a subject
// under one harness version, per commit and operation.
func (s *store) commitSeeds(subject, harness string, shas ...string) (map[string]map[leaf][]seedValue, error) {
	out := make(map[string]map[leaf][]seedValue, len(shas))
	for _, sha := range shas {
		if out[sha] != nil {
			continue
		}
		rows, err := s.seedRows(`subject = ? AND harness = ? AND sha = ?`, subject, harness, sha)
		if err != nil {
			return nil, err
		}
		per := make(map[leaf][]seedValue, 256)
		for _, r := range rows {
			per[r.Leaf] = append(per[r.Leaf], r.seedValue)
		}
		out[sha] = per
	}
	return out, nil
}

// commitPairs compares two commits of a subject under one harness
// version, operation by operation over their shared seeds.
func (s *store) commitPairs(subject, harness, head, base string) (map[leaf]seedPair, error) {
	seeds, err := s.commitSeeds(subject, harness, head, base)
	if err != nil {
		return nil, err
	}
	return pairCommits(seeds[head], seeds[base]), nil
}

// valueJobs is how many of the newest jobs of a commit are pooled.
const valueJobs = 60

// updateCommitValues recomputes the pooled values of the commits a job
// measured.
func (s *store) updateCommitValues(j *job) error {
	shas := []string{j.HeadSHA}
	if j.BaseSHA != "" && j.BaseSHA != j.HeadSHA {
		shas = append(shas, j.BaseSHA)
	}
	for _, sha := range shas {
		if err := s.updateCommitValue(j.Subject, sha, j.Harness, j.Runner); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) updateCommitValue(subject, sha, harness, runner string) error {
	rows, err := s.db.Query(`SELECT id, head_sha, base_sha, boot_id FROM jobs WHERE state = ? AND subject = ? AND harness = ? AND runner = ? AND (head_sha = ? OR base_sha = ?) ORDER BY id DESC LIMIT ?`,
		stateDone, subject, harness, runner, sha, sha, valueJobs)
	if err != nil {
		return err
	}
	type src struct {
		id               int64
		head, base, boot string
	}
	var jobs []src
	for rows.Next() {
		var x src
		if err := rows.Scan(&x.id, &x.head, &x.base, &x.boot); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, x)
	}
	rows.Close()
	type acc struct {
		ns, cycles, instrs, bytes, allocs []float64
		threads                           []float64
	}
	type seedKey struct {
		l          leaf
		boot, seed string
	}
	type seedAcc struct {
		job                               int64
		ns, cycles, instrs, bytes, allocs []float64
	}
	leaves := map[leaf]*acc{}
	seeds := map[seedKey]*seedAcc{}
	var newest int64
	for _, x := range jobs {
		samples, err := s.samplesFor(x.id)
		if err != nil {
			return err
		}
		newest = max(newest, x.id)
		for _, sm := range samples {
			if sm.isDiag() || sm.fromJob() != 0 || (sm.Side == "head" && x.head != sha) || (sm.Side == "base" && x.base != sha) {
				continue
			}
			k := leaf{Engine: sm.Engine, Object: sm.Object, Op: sm.Op}
			a := leaves[k]
			if a == nil {
				a = &acc{}
				leaves[k] = a
			}
			sk := seedKey{k, x.boot, sm.Seed}
			sa := seeds[sk]
			if sa == nil {
				sa = &seedAcc{}
				seeds[sk] = sa
			}
			sa.job = max(sa.job, x.id)
			sa.ns = append(sa.ns, sm.Ns)
			sa.bytes = append(sa.bytes, sm.Bytes)
			sa.allocs = append(sa.allocs, sm.Allocs)
			if sm.Cycles > 0 {
				sa.cycles = append(sa.cycles, sm.Cycles)
				sa.instrs = append(sa.instrs, sm.Instrs)
			}
			a.ns = append(a.ns, sm.Ns)
			a.bytes = append(a.bytes, sm.Bytes)
			a.allocs = append(a.allocs, sm.Allocs)
			if sm.Cycles > 0 {
				a.cycles = append(a.cycles, sm.Cycles)
				a.instrs = append(a.instrs, sm.Instrs)
				if t := sm.Extra["threads"]; t > 0 {
					a.threads = append(a.threads, t)
				}
			}
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM commit_values WHERE subject = ? AND sha = ? AND harness = ?`, subject, sha, harness); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM commit_seed_values WHERE subject = ? AND sha = ? AND harness = ?`, subject, sha, harness); err != nil {
		tx.Rollback()
		return err
	}
	spread := func(xs []float64) float64 {
		if len(xs) < 2 {
			return 0
		}
		m := mean(xs)
		if m == 0 {
			return 0
		}
		return math.Sqrt(variance(xs, m)) / m * 100
	}
	med := func(xs []float64) float64 {
		if len(xs) == 0 {
			return 0
		}
		return median(xs)
	}
	for k, a := range leaves {
		threads := 0
		if len(a.threads) > 0 && len(a.threads) == len(a.cycles) {
			threads = int(median(a.threads))
		}
		if _, err := tx.Exec(`INSERT INTO commit_values(subject, sha, harness, engine, object, op, job_id, n, ns, cycles, instrs, bytes, allocs, cv_ns, cv_cycles, threads)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			subject, sha, harness, k.Engine, k.Object, k.Op, newest, len(a.ns), med(a.ns), med(a.cycles), med(a.instrs), med(a.bytes), med(a.allocs), spread(a.ns), spread(a.cycles), threads); err != nil {
			tx.Rollback()
			return err
		}
	}
	for k, a := range seeds {
		if _, err := tx.Exec(`INSERT INTO commit_seed_values(subject, sha, harness, boot, engine, object, op, seed, job_id, ns, cycles, instrs, bytes, allocs)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			subject, sha, harness, k.boot, k.l.Engine, k.l.Object, k.l.Op, k.seed, a.job, med(a.ns), med(a.cycles), med(a.instrs), med(a.bytes), med(a.allocs)); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// commitValues returns the pooled values of a commit with the harness
// version it was measured with last.
func (s *store) commitValues(subject, sha string) ([]commitValue, error) {
	rows, err := s.db.Query(`SELECT subject, sha, harness, engine, object, op, job_id, n, ns, cycles, instrs, bytes, allocs, cv_ns, cv_cycles, threads FROM commit_values
		WHERE subject = ? AND sha = ? AND harness = (SELECT harness FROM commit_values WHERE subject = ? AND sha = ? ORDER BY job_id DESC LIMIT 1)`, subject, sha, subject, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []commitValue
	for rows.Next() {
		var v commitValue
		if err := rows.Scan(&v.Subject, &v.SHA, &v.Harness, &v.Engine, &v.Object, &v.Op, &v.JobID, &v.N, &v.Ns, &v.Cycles, &v.Instrs, &v.Bytes, &v.Allocs, &v.CVNs, &v.CVCycles, &v.Threads); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// backfillCommitValues computes the pooled values of every measured commit
// once.
func (s *store) backfillCommitValues() error {
	const key = "commit_values:seed_figures"
	if v, _ := s.getKV(key); v != "" {
		return nil
	}
	jobs, err := s.listJobs(1<<30, "")
	if err != nil {
		return err
	}
	done := map[string]bool{}
	for _, j := range jobs {
		if j.State != stateDone || j.Kind == kindBaseline {
			continue
		}
		for _, sha := range []string{j.HeadSHA, j.BaseSHA} {
			k := j.Subject + "|" + sha + "|" + j.Harness + "|" + j.Runner
			if sha == "" || done[k] {
				continue
			}
			done[k] = true
			if err := s.updateCommitValue(j.Subject, sha, j.Harness, j.Runner); err != nil {
				return err
			}
		}
	}
	return s.setKV(key, "done")
}
