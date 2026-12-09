package coverage

import (
	"slices"
	"testing"

	"github.com/smarty/treaty/internal/graph"
	"github.com/smarty/treaty/internal/rules"
)

func TestApplyOrdersEditsAtOneOffset(t *testing.T) {
	src := []byte("if a < b {")
	got := string(Apply(src, []Edit{
		{At: 3, Text: "D(", Depth: 1},
		{At: 3, Text: "V(", Depth: 2},
		{At: 8, Text: ")", Closer: true, Depth: 1},
		{At: 8, Text: "]", Closer: true, Depth: 2},
		{At: 5, End: 6, Text: ","},
	}))

	if want := "if D(V(a , b]) {"; got != want {
		t.Errorf("closers innermost first, openers outermost first, replacements in place: %q, want %q", got, want)
	}
}

func TestColumnsCountCharacters(t *testing.T) {
	src := []byte("x\n\té := 1 < Max\n")
	from := len("x\n\té := ")
	if column, end := Columns(src, from, from+len("1 < Max"), true); column != 7 || end != 14 {
		t.Errorf("a span on one line counts characters from 1: %d, %d", column, end)
	}

	if _, end := Columns(src, from, from+3, false); end != 0 {
		t.Errorf("a span onto later lines has no end column: %d", end)
	}
}

func TestProbesGroupAndClaimLines(t *testing.T) {
	var probes Probes
	block := probes.Block(1)
	decision := probes.Decision(2, 4, 9, false)
	boundary := probes.Boundary(2, "go:p:Max", false, 4, 9)
	later := probes.Block(3)
	probes.Claim(1, block, false)
	probes.Claim(2, block, false)
	probes.Claim(2, later, false)
	probes.Claim(3, block, false)
	probes.Claim(3, later, true)

	list := probes.List()
	if len(list) != 7 || list[decision].Group != decision || list[decision+1].Group != decision || list[decision+1].Kind != rules.ProbeFalse {
		t.Errorf("a decision is true then false, grouped under true: %+v", list)
	}

	if list[boundary].Group != boundary || list[boundary+2].Kind != rules.ProbeAbove || list[boundary+2].Group != boundary {
		t.Errorf("a boundary is below, at and above, grouped under below: %+v", list[boundary:])
	}

	if !slices.Equal(list[block].Lines, []int{1, 2}) || !slices.Equal(list[later].Lines, []int{3}) {
		t.Errorf("a line stays with the first block that claims it unless replaced: %v, %v", list[block].Lines, list[later].Lines)
	}
}

func TestCollectAttributesHitsAndLines(t *testing.T) {
	records := ParseRecords([]byte(`{"m":"cs:a","t":"T.One","s":false,"h":[[0,0],[0,0],[9,1]]}
not json
{"m":"cs:a","t":"T.Two","s":true,"h":[]}
`))
	if len(records) != 2 {
		t.Fatalf("lines that are not records are skipped: %+v", records)
	}

	probes := [][]rules.Probe{
		{{Kind: rules.ProbeBlock, Line: 1, Lines: []int{1, 2}}, {Kind: rules.ProbeBlock, Line: 3, Lines: []int{3}}},
		{{Kind: rules.ProbeBlock, Line: 1, Lines: []int{1}}},
	}

	run := Run{Probes: map[string][]rules.Probe{}, Hits: map[string]map[string][]int{}, Shared: map[string]bool{}, Lines: map[string]map[int]bool{"a/x.cs": {3: true}}}
	Collect(records, []string{"a/x.cs", "b/y.cs"}, probes, func(file string) bool { return false }, run)
	if !slices.Equal(run.Hits["cs:a#T.One"]["a/x.cs"], []int{0}) || !run.Shared["cs:a#T.Two"] || run.Shared["cs:a#T.One"] {
		t.Errorf("hits are deduplicated, out-of-range files dropped, overlaps kept: %+v, %+v", run.Hits, run.Shared)
	}

	if _, ok := run.Probes["b/y.cs"]; ok || !run.Lines["a/x.cs"][1] || !run.Lines["a/x.cs"][3] {
		t.Errorf("a reached file is reported with its ran lines, a line covered earlier stays covered, an unreached excluded file is not: %+v, %+v", run.Probes, run.Lines)
	}

	covered, uncovered := Split(map[int]bool{3: true, 1: false, 2: true})
	if !slices.Equal(covered, []int{2, 3}) || !slices.Equal(uncovered, []int{1}) {
		t.Errorf("lines split into ran and not, in order: %v, %v", covered, uncovered)
	}
}

func TestReachAndNamed(t *testing.T) {
	uses := map[string][]string{"test": {"helper", "Order"}, "helper": {"Price"}}
	members := map[string][]string{"Order": {"Order.Add"}}
	if got := Reach("test", uses, members, map[string]bool{"helper": true}); !slices.Equal(got, []string{"Order", "Price"}) {
		t.Errorf("helpers are followed, what they use is reached: %v", got)
	}

	symbols := []*graph.Symbol{{ID: "cs:a:Order", Name: "Order"}, {ID: "cs:a:Order.Add", Name: "Order.Add"}}
	if Named(symbols, "Order_Add") != "cs:a:Order.Add" || Named(symbols, "OrderAdd") != "cs:a:Order.Add" || Named(symbols, "") != "" {
		t.Error("a test's name finds its symbol with dots as underscores or dropped")
	}
}
