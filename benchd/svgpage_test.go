package main

import (
	"strings"
	"testing"
	"time"
)

func TestBenchmarkSVG(t *testing.T) {
	// A full bar stands for the largest value, unless a few entries are
	// far beyond the rest.
	if got := barScale([]float64{1, 2, 3, 4}); got != 4 {
		t.Fatalf("scale of close values: %v", got)
	}
	if got := barScale([]float64{1, 1, 1, 1, 1, 1, 2, 2, 2, 100}); got != 6 {
		t.Fatalf("scale with an outlier: %v", got)
	}
	if got := barScale(nil); got != 0 {
		t.Fatalf("scale of nothing: %v", got)
	}
	for ns, want := range map[float64]string{820: "820 ns", 52_300: "52.3 µs", 834_000: "834 µs", 7_240_000: "7.24 ms", 70_900_000: "70.9 ms", 166_000_000: "166 ms", 1_310_000_000: "1.31 s"} {
		if got := svgDuration(ns); got != want {
			t.Errorf("svgDuration(%v) = %q, want %q", ns, got, want)
		}
	}

	values := map[leaf]float64{
		{Engine: "Codegen", Object: "FuluBlock", Op: "Unmarshal"}:         800_000,
		{Engine: "Reflection", Object: "FuluBlock", Op: "Unmarshal"}:      2_700_000,
		{Engine: "PrysmSSZ", Object: "FuluBlock", Op: "Unmarshal"}:        700_000,
		{Engine: "Teku", Object: "FuluBlock", Op: "Unmarshal"}:            8_000_000,
		{Engine: "Codegen", Object: "FuluBlock", Op: "HashTreeRoot"}:      7_000_000,
		{Engine: "CodegenAsync", Object: "FuluBlock", Op: "HashTreeRoot"}: 6_000_000,
		{Engine: "Codegen", Object: "GloasBlock", Op: "Unmarshal"}:        1,
	}
	d := svgData{ns: values, library: map[string]string{"Codegen": "dynamic-ssz", "Reflection": "dynamic-ssz", "PrysmSSZ": "prysm-ssz"}}
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	th := svgThemes["dark"]
	// Every library alike: one colour, no legend, nothing in bold.
	plain := renderBenchmarkSVG(d, "Fulu", targetRelease, "", th, now)
	for _, not := range []string{th.grey, "other libraries", `font-weight="700" fill="` + th.ink + `">dynamic-ssz`} {
		if strings.Contains(plain, not) {
			t.Errorf("the plain image has %q", not)
		}
	}
	if !strings.Contains(plain, th.accent) || !strings.Contains(plain, "at its latest release") {
		t.Error("the plain image lacks its bars or its footer")
	}
	// One library asked for: its bars in the accent colour, the others grey.
	svg := renderBenchmarkSVG(d, "Fulu", targetMaster, "prysm-ssz", th, now)
	if !strings.Contains(svg, `font-weight="700" fill="`+th.ink+`">prysm ssz`) || strings.Contains(svg, `font-weight="700" fill="`+th.ink+`">dynamic-ssz`) || !strings.Contains(svg, "head of its main branch") {
		t.Error("the highlighted library is not the one asked for")
	}
	for _, want := range []string{`<svg xmlns="http://www.w3.org/2000/svg"`, "dynamic-ssz codegen", "dynamic-ssz codegen, parallel", "prysm ssz", "800 µs", "6.00 ms", "other libraries", th.grey, th.accent, "2026-11-29", th.surface} {
		if !strings.Contains(svg, want) {
			t.Errorf("the image lacks %q", want)
		}
	}
	// A library outside the image's selection and another fork stay out.
	for _, not := range []string{"teku", "<script", "1 ns"} {
		if strings.Contains(strings.ToLower(svg), not) {
			t.Errorf("the image has %q", not)
		}
	}
	// The fastest row comes first.
	if strings.Index(svg, "prysm ssz") > strings.Index(svg, ">dynamic-ssz codegen<") {
		t.Error("the rows of a panel are not ranked")
	}
}
