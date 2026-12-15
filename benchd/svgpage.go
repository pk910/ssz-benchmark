package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The README image: /svg/benchmarks.svg draws, for a block and a state,
// how long the Go libraries and the fastest library of each other
// language take to decode, encode and merkleize it, as ranked bars. It
// is a self-contained SVG (no script, no outside font), as an image
// proxy serves it. Every library is drawn alike unless one is asked for.
//
//	?theme=dark           the colours for a dark page (default: light)
//	?fork=gloas           the Gloas payloads (default: fulu)
//	?mode=master          every library at the head of its main branch
//	                      (default: at its latest release, or its main
//	                      branch when it has none)
//	?highlight=<library>  the bars of one library in the accent colour,
//	                      the others grey (the library's name as on the
//	                      repositories page, e.g. dynamic-ssz)

// svgEngine is a library row of the image.
type svgEngine struct{ engine, label string }

var svgEngines = []svgEngine{
	{"Codegen", "dynamic-ssz codegen"},
	{"Reflection", "dynamic-ssz reflection"},
	{"FastSSZv1", "fastssz v1"},
	{"FastSSZv2", "fastssz v2"},
	{"PrysmSSZ", "prysm ssz"},
	{"KaralabeSSZ", "karalabe ssz"},
	{"EthereumSSZ", "lighthouse ssz (Rust)"},
	{"Grandine", "grandine ssz (Rust)"},
	{"Nimbus", "nim-ssz (Nim)"},
	{"SszPP", "sszpp (C++)"},
	{"LodestarZigValue", "lodestar ssz (Zig)"},
}

var svgPanels = []struct{ title, op string }{
	{"Decode", "Unmarshal"},
	{"Encode", "Marshal"},
	{"Hash tree root", "HashTreeRoot"},
}

var svgSections = []struct{ object, title string }{
	{"Block", "Beacon block, every list at its mainnet limit"},
	{"State", "Mainnet beacon state"},
}

// svgTheme holds the colours of one variant of the image: the bars in
// the accent colour and, beside a highlighted library, in grey, each
// with the lighter tone of a parallel hashing.
type svgTheme struct {
	surface, border, ink, muted, track, accent, accentPar, grey, greyPar string
}

var svgThemes = map[string]svgTheme{
	"light": {surface: "#ffffff", border: "#e3e6ea", ink: "#1c2127", muted: "#6b7280", track: "#eef0f3", accent: "#2f5fd1", accentPar: "#8fa9e8", grey: "#9aa3af", greyPar: "#c9ced6"},
	"dark":  {surface: "#0f1216", border: "#272d36", ink: "#e5e8ec", muted: "#8a93a0", track: "#1f242c", accent: "#7aa2ff", accentPar: "#41599a", grey: "#5b6572", greyPar: "#3a424d"},
}

// svgRow is one bar of a panel.
type svgRow struct {
	label              string
	highlighted, async bool
	ns                 float64
}

// svgData is what the image is drawn from: the time per call of every
// engine and operation, and the library an engine belongs to.
type svgData struct {
	ns      map[leaf]float64
	library map[string]string
}

// barScale is the value a full bar stands for. A few far slower entries
// would shrink every other bar to a sliver: the scale then ends at three
// times the upper-middle value, and the bars beyond it are drawn full
// with a break.
func barScale(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64{}, values...)
	sort.Float64s(sorted)
	largest := sorted[len(sorted)-1]
	if limit := 3 * sorted[(len(sorted)-1)*7/10]; largest > limit*1.3 {
		return limit
	}
	return largest
}

// svgDuration writes a time per call in the unit that keeps three digits.
func svgDuration(ns float64) string {
	switch {
	case ns >= 1e9:
		return fmt.Sprintf("%.2f s", ns/1e9)
	case ns >= 1e8:
		return fmt.Sprintf("%.0f ms", ns/1e6)
	case ns >= 1e7:
		return fmt.Sprintf("%.1f ms", ns/1e6)
	case ns >= 1e6:
		return fmt.Sprintf("%.2f ms", ns/1e6)
	case ns >= 1e5:
		return fmt.Sprintf("%.0f µs", ns/1e3)
	case ns >= 1e3:
		return fmt.Sprintf("%.1f µs", ns/1e3)
	}
	return fmt.Sprintf("%.0f ns", ns)
}

// svgValues collects the time per call of every library at the target of
// the mode, or at its other target when it has no values there.
func (w *webServer) svgValues(mode string) svgData {
	targets, _ := w.db.targets()
	d := svgData{ns: make(map[leaf]float64, 512), library: make(map[string]string, 32)}
	other := targetMaster
	if mode == targetMaster {
		other = targetRelease
	}
	for _, name := range subjectNames() {
		sv := w.valuesOf(name, mode, targets)
		if sv == nil || len(sv.values) == 0 {
			sv = w.valuesOf(name, other, targets)
		}
		if sv == nil {
			continue
		}
		for _, v := range sv.values {
			d.ns[leaf{Engine: v.Engine, Object: v.Object, Op: v.Op}] = v.Ns
			d.library[v.Engine] = name
		}
	}
	return d
}

func svgEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// renderBenchmarkSVG draws the image: every library alike, or the given
// one in the accent colour beside the others in grey.
func renderBenchmarkSVG(d svgData, fork, mode, highlight string, th svgTheme, now time.Time) string {
	values := d.ns
	const (
		width    = 880.0
		margin   = 24.0
		gap      = 28.0
		rowPitch = 27.0
		barH     = 6.0
	)
	panelW := (width - 2*margin - 2*gap) / 3

	// The rows of every panel, fastest first.
	type panel struct {
		title string
		rows  []svgRow
	}
	sections := make([][]panel, len(svgSections))
	most := make([]int, len(svgSections))
	for si, sec := range svgSections {
		for _, p := range svgPanels {
			pn := panel{title: p.title}
			for _, e := range svgEngines {
				marked := highlight != "" && d.library[e.engine] == highlight
				if ns := values[leaf{Engine: e.engine, Object: fork + sec.object, Op: p.op}]; ns > 0 {
					pn.rows = append(pn.rows, svgRow{label: e.label, highlighted: marked, ns: ns})
				}
				if ns := values[leaf{Engine: e.engine + "Async", Object: fork + sec.object, Op: p.op}]; ns > 0 {
					pn.rows = append(pn.rows, svgRow{label: strings.Split(e.label, " (")[0] + ", parallel", highlighted: marked, async: true, ns: ns})
				}
			}
			sort.SliceStable(pn.rows, func(a, b int) bool { return pn.rows[a].ns < pn.rows[b].ns })
			most[si] = max(most[si], len(pn.rows))
			sections[si] = append(sections[si], pn)
		}
	}

	const headH, sectionHead, panelHead, footH = 58.0, 30.0, 22.0, 34.0
	height := headH + footH
	for si := range sections {
		height += sectionHead + panelHead + float64(most[si])*rowPitch + 14
	}

	var b strings.Builder
	font := `font-family="-apple-system,'Segoe UI',Helvetica,Arial,sans-serif"`
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f" role="img" aria-label="SSZ library benchmarks: time per call to decode, encode and hash a beacon block and a beacon state">`+"\n", width, height, width, height)
	fmt.Fprintf(&b, `<rect x="0.5" y="0.5" width="%.0f" height="%.0f" rx="10" fill="%s" stroke="%s"/>`+"\n", width-1, height-1, th.surface, th.border)
	fmt.Fprintf(&b, `<g %s>`+"\n", font)
	fmt.Fprintf(&b, `<text x="%.0f" y="30" font-size="17" font-weight="700" fill="%s">SSZ library benchmarks</text>`+"\n", margin, th.ink)
	fmt.Fprintf(&b, `<text x="%.0f" y="48" font-size="11.5" fill="%s">time per call on real %s mainnet payloads, one dedicated machine · shorter is faster</text>`+"\n", margin, th.muted, svgEscape(fork))
	if highlight != "" {
		// The legend: what the two colours are.
		lx := width - margin - 132 - 6.2*float64(len(highlight))
		fmt.Fprintf(&b, `<rect x="%.1f" y="22" width="18" height="%.0f" rx="3" fill="%s"/><text x="%.1f" y="29" font-size="11" fill="%s">%s</text>`+"\n", lx, barH, th.accent, lx+24, th.muted, svgEscape(highlight))
		ox := width - margin - 100
		fmt.Fprintf(&b, `<rect x="%.1f" y="22" width="18" height="%.0f" rx="3" fill="%s"/><text x="%.1f" y="29" font-size="11" fill="%s">other libraries</text>`+"\n", ox, barH, th.grey, ox+24, th.muted)
	}

	y := headH
	for si, sec := range svgSections {
		fmt.Fprintf(&b, `<line x1="%.0f" y1="%.1f" x2="%.0f" y2="%.1f" stroke="%s"/>`+"\n", margin, y, width-margin, y, th.border)
		fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" font-size="13" font-weight="700" fill="%s">%s</text>`+"\n", margin, y+21, th.ink, svgEscape(sec.title))
		y += sectionHead
		for pi, pn := range sections[si] {
			x := margin + float64(pi)*(panelW+gap)
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="10.5" font-weight="700" letter-spacing=".06em" fill="%s">%s</text>`+"\n", x, y+13, th.muted, strings.ToUpper(svgEscape(pn.title)))
			ns := make([]float64, len(pn.rows))
			for i, r := range pn.rows {
				ns[i] = r.ns
			}
			scale := barScale(ns)
			for i, r := range pn.rows {
				ry := y + panelHead + float64(i)*rowPitch
				weight, fill, fillPar := "400", th.accent, th.accentPar
				if highlight != "" && !r.highlighted {
					fill, fillPar = th.grey, th.greyPar
				}
				if r.highlighted {
					weight = "700"
				}
				if r.async {
					fill = fillPar
				}
				fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="11.5" font-weight="%s" fill="%s">%s</text>`, x, ry+11, weight, th.ink, svgEscape(r.label))
				fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="11.5" font-weight="%s" text-anchor="end" fill="%s">%s</text>`+"\n", x+panelW, ry+11, weight, th.ink, svgDuration(r.ns))
				fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.0f" rx="3" fill="%s"/>`, x, ry+16, panelW, barH, th.track)
				bw := panelW
				if r.ns < scale {
					bw = max(3, panelW*r.ns/scale)
				}
				fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.0f" rx="3" fill="%s"/>`, x, ry+16, bw, barH, fill)
				if r.ns > scale {
					// Beyond the scale: a break near the end of the bar.
					bx := x + panelW - 16
					fmt.Fprintf(&b, `<path d="M%.1f %.1f l5 -10 M%.1f %.1f l5 -10" stroke="%s" stroke-width="2.5"/>`, bx, ry+16+barH+2, bx+6, ry+16+barH+2, th.surface)
				}
				b.WriteString("\n")
			}
		}
		y += panelHead + float64(most[si])*rowPitch + 14
	}
	fmt.Fprintf(&b, `<line x1="%.0f" y1="%.1f" x2="%.0f" y2="%.1f" stroke="%s"/>`+"\n", margin, y, width-margin, y, th.border)
	foot := "every library at its latest release, or at its main branch when it has none"
	if mode == targetMaster {
		foot = "every library at the head of its main branch"
	}
	foot += " · a lighter bar is the parallel hashing · a bar with a break runs beyond the scale · " + now.UTC().Format("2006-01-02")
	fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" font-size="10.5" fill="%s">%s</text>`+"\n", margin, y+20, th.muted, svgEscape(foot))
	b.WriteString("</g>\n</svg>\n")
	return b.String()
}

func (w *webServer) svgBenchmarks(rw http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	theme := "light"
	if q.Get("theme") == "dark" {
		theme = "dark"
	}
	fork := "Fulu"
	if strings.EqualFold(q.Get("fork"), "gloas") {
		fork = "Gloas"
	}
	mode := targetRelease
	if q.Get("mode") == targetMaster {
		mode = targetMaster
	}
	// Only a measured library can be highlighted.
	highlight := ""
	if sub := subjectByName(q.Get("highlight")); sub != nil {
		highlight = sub.Name
	}
	svg, _ := w.pages.get(w.db.doneStamp()+"|"+w.db.targetStamp(), "svg|"+theme+"|"+fork+"|"+mode+"|"+highlight, func() any {
		return renderBenchmarkSVG(w.svgValues(mode), fork, mode, highlight, svgThemes[theme], time.Now())
	}).(string)
	rw.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	rw.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = rw.Write([]byte(svg))
}
