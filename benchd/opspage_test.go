package main

import (
	"math"
	"testing"
)

func TestOpsStandings(t *testing.T) {
	cell := func(ns float64) *opsCell { return &opsCell{Ns: ns, N: 4} }
	p := &opsPage{Rows: []opsRow{
		{Object: "FuluBlock", Op: "Unmarshal", Cells: map[string]*opsCell{"Codegen": cell(200), "PrysmSSZ": cell(100), "Teku": cell(1000)}},
		{Object: "FuluBlock", Op: "Marshal", Cells: map[string]*opsCell{"Codegen": cell(100), "PrysmSSZ": cell(100)}},
		{Object: "FuluBlock", Op: "HashTreeRoot", Cells: map[string]*opsCell{"Codegen": cell(100), "CodegenAsync": cell(10), "PrysmSSZ": cell(400)}},
		{Object: "FuluState", Op: "Unmarshal", Cells: map[string]*opsCell{"Codegen": cell(800), "PrysmSSZ": cell(100)}},
		{Object: "GloasBlock", Op: "Unmarshal", Cells: map[string]*opsCell{"Codegen": cell(1)}},
	}}
	got, payloads := opsStandings(p, "Fulu")
	if payloads != 2 || len(got) != 3 {
		t.Fatalf("standings: %+v over %d payloads", got, payloads)
	}
	// Codegen: decode sqrt(2*8) = 4, encode 1, hash 1 (the parallel
	// hashing is not the best there); overall the cube root of 4.
	c := got[0]
	if c.engine != "Codegen" || math.Abs(c.ratio[0]-4) > 1e-9 || c.ratio[1] != 1 || c.ratio[2] != 1 || c.n != [3]int{2, 1, 1} || c.overall < 1.587 || c.overall > 1.588 {
		t.Fatalf("first: %+v", c)
	}
	if p2 := got[1]; p2.engine != "PrysmSSZ" || p2.ratio[0] != 1 || p2.ratio[1] != 1 || math.Abs(p2.ratio[2]-4) > 1e-9 {
		t.Fatalf("second: %+v", p2)
	}
	// Not measured on every kind: listed last, without an overall figure.
	if tk := got[2]; tk.engine != "Teku" || tk.overall != 0 || math.Abs(tk.ratio[0]-10) > 1e-9 {
		t.Fatalf("third: %+v", tk)
	}
	if engineLabel("Codegen") != "dynamic-ssz codegen" || engineLabel("Other") != "Other" {
		t.Fatal("engine labels")
	}
}
