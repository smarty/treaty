// Package coverage holds what every language's test instrumentation shares:
// edits that rewrite a source file in place, the probes a rewritten file
// counts, the records its runtime writes for each test, and how those
// records become what each test reached. It does no I/O.
package coverage

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/smarty/treaty/internal/graph"
	"github.com/smarty/treaty/internal/rules"
)

// ErrNotInstrumented is why a run measured lines at most: a module could
// not be instrumented, or only its instrumented build failed.
var ErrNotInstrumented = errors.New("reach, decisions and boundaries were not measured")

// Edit inserts Text at the byte offset At, or replaces the bytes up to End
// when End is past At. Of the edits at one offset, closers come first,
// innermost first, then openers, outermost first; Depth orders them.
type Edit struct {
	At     int
	End    int
	Text   string
	Closer bool
	Depth  int
}

// Apply makes edits to a source.
//
// Notes:
//   - An edit that starts inside the bytes an earlier edit replaced is
//     dropped.
//
// Parameters:
//   - src: the source.
//   - edits: the edits, in any order; they are sorted in place.
//
// Returns:
//   - result: the edited source.
func Apply(src []byte, edits []Edit) (result []byte) {
	slices.SortStableFunc(edits, func(a, b Edit) int {
		switch {
		case a.At != b.At:
			return a.At - b.At
		case a.Closer != b.Closer:
			if a.Closer {
				return -1
			}

			return 1
		case a.Closer:
			return b.Depth - a.Depth
		default:
			return a.Depth - b.Depth
		}
	})

	last := 0
	for _, each := range edits {
		if each.At < last {
			continue
		}

		result = append(append(result, src[last:each.At]...), each.Text...)
		last = max(each.At, each.End)
	}

	return append(result, src[last:]...)
}

// Columns spans the bytes of a source from one offset to another on the
// line it starts on, in characters from 1.
//
// Parameters:
//   - src: the source.
//   - from: the offset the span starts at.
//   - to: the offset just past its end.
//   - oneLine: the span ends on the line it starts on.
//
// Returns:
//   - column: where it starts.
//   - endColumn: just past where it ends, or 0 when it ends on a later line.
func Columns(src []byte, from, to int, oneLine bool) (column, endColumn int) {
	lineStart := from
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}

	column = utf8.RuneCount(src[lineStart:from]) + 1
	if oneLine {
		endColumn = column + utf8.RuneCount(src[from:to])
	}

	return column, endColumn
}

// Probes are what one rewritten file counts, by counter index, and the
// block each of its statement lines belongs to.
type Probes struct {
	list  []rules.Probe
	lines map[int]int
}

// Add adds a probe.
//
// Returns:
//   - index: its counter index.
func (this *Probes) Add(probe rules.Probe) (index int) {
	this.list = append(this.list, probe)
	return len(this.list) - 1
}

// Block adds a block probe.
//
// Returns:
//   - index: its counter index.
func (this *Probes) Block(line int) (index int) {
	return this.Add(rules.Probe{Kind: rules.ProbeBlock, Line: line})
}

// Decision adds the true and false outcomes of a condition, or of one
// operand of && or || in one, grouped under the first.
//
// Parameters:
//   - line: the line the expression starts on.
//   - column: where it starts on that line, from 1.
//   - endColumn: just past its end, or 0 when it runs onto later lines.
//   - operand: it is one operand of a condition.
//
// Returns:
//   - group: the true outcome's counter index; false's follows it.
func (this *Probes) Decision(line, column, endColumn int, operand bool) (group int) {
	group = this.Add(rules.Probe{Kind: rules.ProbeTrue, Line: line, Operand: operand, Column: column, EndColumn: endColumn})
	this.Add(rules.Probe{Kind: rules.ProbeFalse, Line: line, Operand: operand, Group: group, Column: column, EndColumn: endColumn})
	this.list[group].Group = group
	return group
}

// Boundary adds where a value fell against an exported constant it was
// compared with: below, at and above, grouped under the first.
//
// Parameters:
//   - line: the line of the comparison.
//   - constant: the constant's symbol id.
//   - equality: the comparison is == or !=, which needs only at and one side.
//   - column: where the comparison starts on its line, from 1, or 0.
//   - endColumn: just past its end, or 0.
//
// Returns:
//   - group: the below probe's counter index; at and above follow it.
func (this *Probes) Boundary(line int, constant string, equality bool, column, endColumn int) (group int) {
	group = this.Add(rules.Probe{Kind: rules.ProbeBelow, Line: line, Constant: constant, Equality: equality, Column: column, EndColumn: endColumn})
	this.Add(rules.Probe{Kind: rules.ProbeAt, Line: line, Group: group, Constant: constant, Equality: equality, Column: column, EndColumn: endColumn})
	this.Add(rules.Probe{Kind: rules.ProbeAbove, Line: line, Group: group, Constant: constant, Equality: equality, Column: column, EndColumn: endColumn})
	this.list[group].Group = group
	return group
}

// Claim puts a statement line in a block, unless an earlier block holds
// it already or replace is set.
func (this *Probes) Claim(line, block int, replace bool) {
	if this.lines == nil {
		this.lines = map[int]int{}
	}

	if _, ok := this.lines[line]; replace || !ok {
		this.lines[line] = block
	}
}

// Len is how many probes there are.
func (this *Probes) Len() int {
	return len(this.list)
}

// List gives the probes, each block with the statement lines it holds.
//
// Returns:
//   - result: the probes, by counter index.
func (this *Probes) List() (result []rules.Probe) {
	for line, block := range this.lines {
		this.list[block].Lines = append(this.list[block].Lines, line)
	}

	for index := range this.list {
		slices.Sort(this.list[index].Lines)
	}

	this.lines = nil
	return this.list
}

// Record is what a rewritten program's runtime writes when a test ends:
// the module and name of the test, whether another test ran while it did,
// and every probe that rose meanwhile, as file and counter index.
type Record struct {
	Module string   `json:"m"`
	Test   string   `json:"t"`
	Shared bool     `json:"s"`
	Hits   [][2]int `json:"h"`
}

// ParseRecords reads records written one JSON object per line, skipping
// lines that are not one.
//
// Returns:
//   - result: the records, in order.
func ParseRecords(data []byte) (result []Record) {
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var each Record
		if json.Unmarshal(line, &each) == nil && each.Test != "" {
			result = append(result, each)
		}
	}

	return result
}

// Run is where Collect puts what records show: each reported file's
// probes, each test's hits by file, the tests that overlapped another, and
// whether some test ran each statement line, by file. Test ids are module
// and name joined by #.
type Run struct {
	Probes map[string][]rules.Probe
	Hits   map[string]map[string][]int
	Shared map[string]bool
	Lines  map[string]map[int]bool
}

// Collect adds what records show to a run.
//
// Parameters:
//   - records: what the tests wrote.
//   - files: the rewritten files, by the file index records name.
//   - probes: each file's probes, in the same order.
//   - include: whether a file no test reached is reported, such as one of
//     a package the run named.
//   - run: where the results go; a line some run covered stays covered.
func Collect(records []Record, files []string, probes [][]rules.Probe, include func(file string) bool, run Run) {
	reached := map[int]map[int]bool{}
	for _, each := range records {
		id := each.Module + "#" + each.Test
		run.Shared[id] = run.Shared[id] || each.Shared
		if run.Hits[id] == nil {
			run.Hits[id] = map[string][]int{}
		}

		for _, hit := range each.Hits {
			file, probe := hit[0], hit[1]
			if file < 0 || file >= len(files) {
				continue
			}

			if reached[file] == nil {
				reached[file] = map[int]bool{}
			}

			reached[file][probe] = true
			if name := files[file]; !slices.Contains(run.Hits[id][name], probe) {
				run.Hits[id][name] = append(run.Hits[id][name], probe)
			}
		}
	}

	for index, file := range files {
		if len(reached[index]) == 0 && !include(file) {
			continue
		}

		run.Probes[file] = probes[index]
		if run.Lines[file] == nil {
			run.Lines[file] = map[int]bool{}
		}

		for probe, each := range probes[index] {
			if each.Kind != rules.ProbeBlock {
				continue
			}

			for _, line := range each.Lines {
				if reached[index][probe] {
					run.Lines[file][line] = true
				} else if _, seen := run.Lines[file][line]; !seen {
					run.Lines[file][line] = false
				}
			}
		}
	}
}

// Split sorts a file's statement lines into those some test ran and those
// none did.
//
// Returns:
//   - covered: the lines that ran, in order.
//   - uncovered: the lines that did not, in order.
func Split(lines map[int]bool) (covered, uncovered []int) {
	for line, hit := range lines {
		if hit {
			covered = append(covered, line)
		} else {
			uncovered = append(uncovered, line)
		}
	}

	slices.Sort(covered)
	slices.Sort(uncovered)
	return covered, uncovered
}

// Reach collects the symbols outside test files a test uses, following
// helpers in test files and, from a test file's type, its members.
//
// Parameters:
//   - start: the test's symbol id.
//   - uses: the symbols each symbol uses.
//   - members: the members of each type, by the type's symbol id.
//   - helpers: the symbols declared in test files.
//
// Returns:
//   - result: the symbols it uses, in the order found.
func Reach(start string, uses, members map[string][]string, helpers map[string]bool) (result []string) {
	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		next := append(slices.Clone(uses[current]), members[current]...)
		for _, target := range next {
			if seen[target] {
				continue
			}

			seen[target] = true
			if helpers[target] {
				queue = append(queue, target)
			} else {
				result = append(result, target)
			}
		}
	}

	return result
}

// Named finds the symbol a test is named for among a module's symbols,
// given the part of the test's name after its prefix: Parse for Parse, and
// Service_Map or ServiceMap for Service.Map.
//
// Returns:
//   - id: the symbol's id, or empty.
func Named(symbols []*graph.Symbol, rest string) (id string) {
	if rest == "" {
		return ""
	}

	for _, symbol := range symbols {
		if symbol.Name == rest || strings.ReplaceAll(symbol.Name, ".", "_") == rest || strings.ReplaceAll(symbol.Name, ".", "") == rest {
			return symbol.ID
		}
	}

	return ""
}
