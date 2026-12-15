package main

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// subjectValues are the pooled values a subject shows in a mode.
type subjectValues struct {
	Name   string
	Target string // the target shown: master, release or fixed
	Label  string // branch or tag
	SHA    string // commit the values belong to
	// Wanted is the commit the target points to when the values are of an
	// older one: the newer commit is not measured yet or does not build.
	Wanted string
	Jobs   int // finished jobs that measured the commit
	Runs   int // single runs pooled per operation (the most any has)
	Repo   string
	values []commitValue
}

// valuesOf picks what a subject shows in a mode: its fixed target, else
// the target of the mode; when that commit has no values, the newest
// measured commit of the same target.
func (w *webServer) valuesOf(name, mode string, targets []targetState) *subjectValues {
	var pick *targetState
	for i := range targets {
		t := &targets[i]
		if t.Subject == name && (t.Name == mode || t.Name == targetFixed) {
			pick = t
		}
	}
	if pick == nil {
		return nil
	}
	sv := &subjectValues{Name: name, Target: pick.Name, Label: pick.Label, SHA: pick.SHA, Repo: repoURL(name)}
	sv.values, _ = w.db.commitValues(name, pick.SHA)
	if len(sv.values) == 0 {
		// The newest finished job that stood for this target, whatever
		// commit it had.
		var sha string
		err := w.db.db.QueryRow(`SELECT head_sha FROM jobs WHERE state = ? AND subject = ? AND ('+' || targets || '+') LIKE ? ORDER BY id DESC LIMIT 1`,
			stateDone, name, "%+"+pick.Name+"+%").Scan(&sha)
		if err != nil || sha == "" {
			return sv
		}
		sv.Wanted, sv.SHA = pick.SHA, sha
		sv.values, _ = w.db.commitValues(name, sha)
	}
	if len(sv.values) > 0 {
		for _, v := range sv.values {
			sv.Runs = max(sv.Runs, v.N)
		}
		_ = w.db.db.QueryRow(`SELECT count(*) FROM jobs WHERE state = ? AND subject = ? AND harness = ? AND (head_sha = ? OR base_sha = ?)`,
			stateDone, name, sv.values[0].Harness, sv.SHA, sv.SHA).Scan(&sv.Jobs)
	}
	return sv
}

func subjectNames() []string {
	names := make([]string, len(subjects))
	for i := range subjects {
		names[i] = subjects[i].Name
	}
	return names
}

// otherResults returns the pooled values of every library but one as
// results, for the pages that show them next to a job of that one: each
// library at its release (or fixed) target, at its master when it has no
// release value.
func (w *webServer) otherResults(except string) []result {
	targets, _ := w.db.targets()
	var out []result
	for _, name := range subjectNames() {
		if name == except {
			continue
		}
		sv := w.valuesOf(name, targetRelease, targets)
		if sv == nil || len(sv.values) == 0 {
			sv = w.valuesOf(name, targetMaster, targets)
		}
		if sv == nil {
			continue
		}
		for _, v := range sv.values {
			out = append(out, result{JobID: v.JobID, Engine: v.Engine, Object: v.Object, Op: v.Op, Baseline: true, Other: true, N: v.N, Threads: v.Threads,
				Ns: metric{Head: v.Ns, CVHead: v.CVNs}, Cycles: metric{Head: v.Cycles, CVHead: v.CVCycles}, Instrs: metric{Head: v.Instrs},
				Bytes: metric{Head: v.Bytes}, Allocs: metric{Head: v.Allocs}})
		}
	}
	return out
}

// opsCell is the pooled value of one engine for one operation, and in
// master mode its change against the same library's release, per metric,
// in percent.
type opsCell struct {
	Subject                           string
	JobID                             int64
	N                                 int
	Threads                           int // threads the counters covered when all were counted
	Ns, Cycles, Instrs, Bytes, Allocs float64
	CVNs, CVCycles                    float64
	Rel                               map[string]float64 `json:",omitempty"`
}

type opsRow struct {
	Object, Op string
	Cells      map[string]*opsCell
}

// opsPage is the operations page in one mode.
type opsPage struct {
	Mode     string
	Subjects []*subjectValues
	Engines  []string
	Rows     []opsRow
}

func (w *webServer) buildOps(mode string) any {
	targets, _ := w.db.targets()
	p := &opsPage{Mode: mode, Subjects: []*subjectValues{}, Rows: []opsRow{}}
	rows := map[string]*opsRow{}
	engines := map[string]bool{}
	for _, name := range subjectNames() {
		sv := w.valuesOf(name, mode, targets)
		if sv == nil {
			continue
		}
		p.Subjects = append(p.Subjects, sv)
		// The release values of the same subject, for the change against
		// them; only values of the same harness version compare.
		// The change against the release pairs the layout seeds both
		// commits were run under.
		var release map[leaf]seedPair
		if mode == targetMaster && sv.Target == targetMaster && len(sv.values) > 0 {
			if rv := w.valuesOf(name, targetRelease, targets); rv != nil && rv.SHA != sv.SHA && len(rv.values) > 0 && rv.values[0].Harness == sv.values[0].Harness {
				release, _ = w.db.commitPairs(name, sv.values[0].Harness, sv.SHA, rv.SHA)
			}
		}
		for _, v := range sv.values {
			k := v.Object + "/" + v.Op
			if rows[k] == nil {
				rows[k] = &opsRow{Object: v.Object, Op: v.Op, Cells: map[string]*opsCell{}}
			}
			engines[v.Engine] = true
			c := &opsCell{Subject: name, JobID: v.JobID, N: v.N, Threads: v.Threads, Ns: v.Ns, Cycles: v.Cycles, Instrs: v.Instrs, Bytes: v.Bytes, Allocs: v.Allocs, CVNs: v.CVNs, CVCycles: v.CVCycles}
			if r, ok := release[leaf{Engine: v.Engine, Object: v.Object, Op: v.Op}]; ok && r.Seeds > 0 {
				c.Rel = map[string]float64{}
				for metric, ratio := range map[string]float64{"Ns": r.Ratio.Ns, "Cycles": r.Ratio.Cycles, "Instrs": r.Ratio.Instrs, "Bytes": r.Ratio.Bytes, "Allocs": r.Ratio.Allocs} {
					if ratio > 0 {
						c.Rel[metric] = (ratio - 1) * 100
					}
				}
			}
			rows[k].Cells[v.Engine] = c
		}
	}
	p.Engines = append([]string{}, sortedBy(engines, engineOrder)...)
	for _, r := range rows {
		p.Rows = append(p.Rows, *r)
	}
	sort.Slice(p.Rows, func(a, b int) bool {
		return leafLess(p.Rows[a].Object, p.Rows[a].Op, "", p.Rows[b].Object, p.Rows[b].Op, "")
	})
	return p
}

// targetStamp changes when a target moves to another commit.
func (s *store) targetStamp() string {
	targets, _ := s.targets()
	var b strings.Builder
	for _, t := range targets {
		b.WriteString(t.SHA)
	}
	return b.String()
}

func (w *webServer) apiOps(rw http.ResponseWriter, req *http.Request) {
	mode := req.URL.Query().Get("mode")
	if mode != targetRelease {
		mode = targetMaster
	}
	page := w.pages.get(w.db.doneStamp()+"|"+w.db.targetStamp(), "ops|"+mode, func() any { return w.buildOps(mode) })
	w.writeJSON(rw, page)
}

// engineLabels names the engines as the pages do.
var engineLabels = map[string]string{
	"Codegen": "dynamic-ssz codegen", "Reflection": "dynamic-ssz reflection", "FastSSZ": "fastssz", "FastSSZv1": "fastssz v1",
	"FastSSZv2": "fastssz v2", "PrysmSSZ": "prysm ssz", "KaralabeSSZ": "karalabe ssz", "EthereumSSZ": "lighthouse ssz",
	"Grandine": "grandine ssz", "Teku": "teku ssz", "LodestarValue": "lodestar ssz value", "LodestarTree": "lodestar ssz tree",
	"Nimbus": "nim-ssz", "SszPP": "sszpp", "LodestarZigValue": "lodestar zig ssz value", "LodestarZigTree": "lodestar zig ssz tree",
}

func engineLabel(engine string) string {
	if l := engineLabels[engine]; l != "" {
		return l
	}
	return engine
}

// opsFamilies are the kinds of operation the overview ranks the libraries
// by, each by its plain operation.
var opsFamilies = []struct{ title, op string }{{"decode", "Unmarshal"}, {"encode", "Marshal"}, {"hash tree root", "HashTreeRoot"}}

// opsStanding is a library in the standings of a fork: per family the
// geometric mean, over the payloads it was measured on, of its time
// against the best library there, and the mean of the three.
type opsStanding struct {
	engine  string
	ratio   [3]float64 // zero: not measured
	n       [3]int
	overall float64 // zero unless every family is measured
}

// opsStandings ranks the libraries of a page on the payloads of one fork.
func opsStandings(p *opsPage, fork string) ([]opsStanding, int) {
	rows := make(map[string]*opsRow, len(p.Rows))
	for i := range p.Rows {
		rows[p.Rows[i].Object+"/"+p.Rows[i].Op] = &p.Rows[i]
	}
	logs := map[string]*[3][]float64{}
	payloads := 0
	for _, kind := range []string{"State", "Block", "Blocks", "Envelope"} {
		seen := false
		for f, fam := range opsFamilies {
			r := rows[fork+kind+"/"+fam.op]
			if r == nil {
				continue
			}
			best := 0.0
			for e, c := range r.Cells {
				if !isAsync(e) && c.Ns > 0 && (best == 0 || c.Ns < best) {
					best = c.Ns
				}
			}
			if best == 0 {
				continue
			}
			seen = true
			for e, c := range r.Cells {
				if isAsync(e) || c.Ns <= 0 {
					continue
				}
				if logs[e] == nil {
					logs[e] = &[3][]float64{}
				}
				logs[e][f] = append(logs[e][f], math.Log(c.Ns/best))
			}
		}
		if seen {
			payloads++
		}
	}
	out := make([]opsStanding, 0, len(logs))
	for e, l := range logs {
		s := opsStanding{engine: e}
		sum, all := 0.0, true
		for f := range l {
			if len(l[f]) == 0 {
				all = false
				continue
			}
			s.ratio[f], s.n[f] = math.Exp(mean(l[f])), len(l[f])
			sum += math.Log(s.ratio[f])
		}
		if all {
			s.overall = math.Exp(sum / 3)
		}
		out = append(out, s)
	}
	sort.Slice(out, func(a, b int) bool {
		x, y := out[a], out[b]
		if (x.overall > 0) != (y.overall > 0) {
			return x.overall > 0
		}
		if x.overall != y.overall {
			return x.overall < y.overall
		}
		return leafLess("", "", x.engine, "", "", y.engine)
	})
	return out, payloads
}

// agentOps is the overview as text: /ops.md (?mode=release or master).
func (w *webServer) agentOps(rw http.ResponseWriter, req *http.Request) {
	mode := req.URL.Query().Get("mode")
	if mode != targetRelease {
		mode = targetMaster
	}
	p, _ := w.pages.get(w.db.doneStamp()+"|"+w.db.targetStamp(), "ops|"+mode, func() any { return w.buildOps(mode) }).(*opsPage)
	o := origin(req)
	var sb strings.Builder
	what := "every library at the head of its main branch"
	if mode == targetRelease {
		what = "every library at its latest release (a library without a release target is left out)"
	}
	fmt.Fprintf(&sb, "# SSZ libraries side by side\n\n%s; the other view is %s/ops.md?mode=%s. Time per call, the median over all runs of the commit shown, on the same payloads and machine. Lower is better. Every operation variant and figure (cycles, instructions, bytes, allocations): %s/api/ops?mode=%s. How to read the numbers: %s/llms.txt.\n\n",
		strings.ToUpper(what[:1])+what[1:], o, map[string]string{targetMaster: targetRelease, targetRelease: targetMaster}[mode], o, mode, o)
	if p == nil || len(p.Rows) == 0 {
		sb.WriteString("Nothing of this mode has been measured yet.\n")
		writeText(rw, sb.String())
		return
	}
	sb.WriteString("## Versions measured\n\n| library | version | commit | runs |\n|---|---|---|---|\n")
	for _, s := range p.Subjects {
		note := ""
		if s.Wanted != "" {
			note = " (stale: the target is at " + shortSHA(s.Wanted) + ", not measured yet)"
		}
		fmt.Fprintf(&sb, "| [%s](%s/repo/%s.md) | %s | %s%s | %d |\n", s.Name, o, s.Name, s.Label, mdCommit(o, s.Name, s.SHA), note, s.Runs)
	}
	ratio := func(r float64) string {
		if r <= 0 {
			return "-"
		}
		return fmt.Sprintf("%.2fx", r)
	}
	objects := map[string]bool{}
	for _, r := range p.Rows {
		objects[r.Object] = true
	}
	for _, fork := range []string{"Fulu", "Gloas"} {
		standings, payloads := opsStandings(p, fork)
		if len(standings) == 0 {
			continue
		}
		fmt.Fprintf(&sb, "\n## %s: standings\n\nPer kind of operation the geometric mean, over the %d payloads of the fork a library was measured on, of its time against the best library there (1.00x: the fastest on each); overall is the mean of the three, for a library measured on all of them. The parallel hashing is not counted.\n\n| rank | library | decode | encode | hash tree root | overall |\n|---|---|---|---|---|---|\n", fork, payloads)
		for i, s := range standings {
			rank := "-"
			if s.overall > 0 {
				rank = strconv.Itoa(i + 1)
			}
			cells := make([]string, 0, 3)
			for f := range s.ratio {
				c := ratio(s.ratio[f])
				if s.n[f] > 0 && s.n[f] < payloads {
					c += fmt.Sprintf(" (%d of %d payloads)", s.n[f], payloads)
				}
				cells = append(cells, c)
			}
			fmt.Fprintf(&sb, "| %s | %s | %s | %s |\n", rank, engineLabel(s.engine), strings.Join(cells, " | "), ratio(s.overall))
		}
	}
	for _, object := range objectOrder {
		if !objects[object] {
			continue
		}
		cells := map[string]map[string]*opsCell{}
		for i := range p.Rows {
			if p.Rows[i].Object == object {
				cells[p.Rows[i].Op] = p.Rows[i].Cells
			}
		}
		engines := map[string]bool{}
		for _, fam := range opsFamilies {
			for e := range cells[fam.op] {
				engines[baseEngine(e)] = true
			}
		}
		if len(engines) == 0 {
			continue
		}
		fmt.Fprintf(&sb, "\n## %s\n\nTime per call, with the factor against the best library in brackets. History of an operation: %s/api/op/%s/<Operation>.\n\n| library | Unmarshal | Marshal | HashTreeRoot | HashTreeRoot, parallel |\n|---|---|---|---|---|\n", object, o, object)
		for _, e := range sortedBy(engines, engineOrder) {
			row := []string{engineLabel(e)}
			for _, fam := range opsFamilies {
				best := 0.0
				for other, c := range cells[fam.op] {
					if !isAsync(other) && c.Ns > 0 && (best == 0 || c.Ns < best) {
						best = c.Ns
					}
				}
				c := cells[fam.op][e]
				if c == nil || c.Ns <= 0 {
					row = append(row, "-")
					continue
				}
				row = append(row, fmt.Sprintf("%s (%.2fx)", svgDuration(c.Ns), c.Ns/best))
			}
			if c := cells["HashTreeRoot"][e+"Async"]; c != nil && c.Ns > 0 {
				row = append(row, svgDuration(c.Ns))
			} else {
				row = append(row, "-")
			}
			sb.WriteString("| " + strings.Join(row, " | ") + " |\n")
		}
	}
	writeText(rw, sb.String())
}
