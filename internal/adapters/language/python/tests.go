package python

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/smarty/treaty/internal/app"
	"github.com/smarty/treaty/internal/coverage"
	"github.com/smarty/treaty/internal/graph"
	"github.com/smarty/treaty/internal/rules"
)

const (
	// maxOutput is how much of pytest's own output is kept.
	maxOutput = 32 * 1024

	// stopGrace is how long pytest may take to stop after an interrupt
	// before it is killed.
	stopGrace = 5 * time.Second

	// pollEvery is how often a run's events are read while it goes.
	pollEvery = 100 * time.Millisecond
)

var (
	ErrPytest          = errors.New("pytest failed")
	ErrNotInstrumented = coverage.ErrNotInstrumented
)

// TestSuite finds Python tests in test_*.py and *_test.py files and runs
// them with pytest, in the repository's virtual environment when it has
// one.
type TestSuite struct {
	python string
}

// NewTestSuite creates a Python test suite. It runs the interpreter of the
// active virtual environment, or of a .venv or venv directory at the
// repository root, or else python3 on the PATH.
//
// Returns:
//   - result: the suite.
func NewTestSuite() *TestSuite {
	return &TestSuite{}
}

// testFunction is one test a test file declares: its file, module and
// name, file stem then classes then function, and its pytest node id.
type testFunction struct {
	state       *fileState
	declaration *declaration
	module      string
	name        string
	node        string
}

// collect reads root's Python files, tests included, and finds their tests:
// test functions, and test methods of Test classes and unittest cases.
func collect(root string) (read extraction, tests []testFunction, err error) {
	read, err = extract(root, true)
	if err != nil {
		return extraction{}, nil, err
	}

	for _, state := range read.states {
		base := path.Base(state.path)
		if !isTest(base) || base == "conftest.py" {
			continue
		}

		for _, each := range state.declarations {
			if each.kind != graph.KindFunction && each.kind != graph.KindMethod {
				continue
			}

			simple := each.name[strings.LastIndex(each.name, ".")+1:]
			if !strings.HasPrefix(simple, "test") {
				continue
			}

			if each.owner != nil {
				bases := ""
				for _, base := range each.owner.bases {
					for _, part := range base {
						bases += part.text
					}
				}

				owner := each.owner.name[strings.LastIndex(each.owner.name, ".")+1:]
				if !strings.HasPrefix(owner, "Test") && !strings.Contains(bases, "TestCase") {
					continue
				}
			}

			stem := strings.TrimSuffix(base, ".py")
			tests = append(tests, testFunction{
				state:       state,
				declaration: each,
				module:      state.module,
				name:        stem + "." + each.name,
				node:        state.path + "::" + strings.ReplaceAll(each.name, ".", "::"),
			})
		}
	}

	return read, tests, nil
}

// Discover finds every test in the tree's test files and the symbols each
// one uses, directly or through helpers in test files and tests
// directories.
//
// Parameters:
//   - root: the repository root.
//   - g: the graph of root.
//
// Returns:
//   - result: the tests, without ids.
//   - err: a file could not be read.
func (this *TestSuite) Discover(root string, g *graph.Graph) (result []app.TestCase, err error) {
	read, tests, err := collect(root)
	if err != nil {
		return nil, err
	}

	ids, helpers, members, uses := map[string]string{}, map[string]bool{}, map[string][]string{}, map[string][]string{}
	for _, symbol := range read.graph.Symbols {
		ids[symbol.File+":"+strconv.Itoa(symbol.Line)] = symbol.ID
		helpers[symbol.ID] = g.Symbol(symbol.ID) == nil
		if symbol.Parent != "" {
			owner := graph.SymbolID(symbol.Module, symbol.Parent)
			members[owner] = append(members[owner], symbol.ID)
		}
	}

	for _, edge := range read.graph.Edges {
		if !slices.Contains(uses[edge.From], edge.To) {
			uses[edge.From] = append(uses[edge.From], edge.To)
		}
	}

	byName := map[string][]*graph.Symbol{}
	for _, symbol := range g.Symbols {
		if symbol.Kind == graph.KindFunction || symbol.Kind == graph.KindMethod || symbol.Kind == graph.KindType {
			byName[symbol.Name[strings.LastIndex(symbol.Name, ".")+1:]] = append(byName[symbol.Name[strings.LastIndex(symbol.Name, ".")+1:]], symbol)
		}
	}

	for _, each := range tests {
		var targets []string
		for _, target := range coverage.Reach(ids[each.state.path+":"+strconv.Itoa(each.declaration.line)], uses, members, helpers) {
			if g.Symbol(target) != nil {
				targets = append(targets, target)
			}
		}

		// A test is named for what it tests, as test_truncate for truncate.
		simple := each.declaration.name[strings.LastIndex(each.declaration.name, ".")+1:]
		if named := byName[strings.TrimPrefix(simple, "test_")]; len(named) == 1 && !slices.Contains(targets, named[0].ID) {
			targets = append(targets, named[0].ID)
		}

		slices.Sort(targets)
		result = append(result, app.TestCase{Module: each.module, Name: each.name, Kind: "test", File: each.state.path, Line: each.declaration.line, Targets: targets})
	}

	return result, nil
}

// Language is py.
//
// Returns:
//   - result: the id prefix of Python modules.
func (this *TestSuite) Language() string {
	return Language
}

// interpreter finds the Python a repository's tests run with.
func (this *TestSuite) interpreter(root string) string {
	if this.python != "" {
		return this.python
	}

	var candidates []string
	if active := os.Getenv("VIRTUAL_ENV"); active != "" {
		candidates = append(candidates, active)
	}

	candidates = append(candidates, filepath.Join(root, ".venv"), filepath.Join(root, "venv"))
	for _, dir := range candidates {
		for _, name := range []string{"bin/python", "Scripts/python.exe"} {
			if _, err := os.Stat(filepath.Join(dir, "pyvenv.cfg")); err != nil {
				continue
			}

			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); err == nil {
				return filepath.Join(dir, filepath.FromSlash(name))
			}
		}
	}

	return "python3"
}

// Run runs Python tests with pytest in one process, measuring what each
// test reaches.
//
// Notes:
//   - A plugin, loaded with -p, serves instrumented copies of the tree's
//     files as they are imported, so the working tree is never touched;
//     see instrument. A file whose copy does not compile runs as it is,
//     measuring nothing, and the run says which.
//   - A parametrized test's cases are its subtests, named by their ids.
//   - Tests that fail are not an error: they are outcomes.
//
// Parameters:
//   - ctx: cancels the run; pytest is interrupted, then killed.
//   - root: the repository root.
//   - requests: the tests to run, by module.
//   - report: receives every outcome.
//
// Returns:
//   - run: the lines covered and missed, and what each test reached, by
//     file.
//   - err: pytest could not run.
//
// Errors:
//   - ErrPytest: pytest is not installed for the interpreter, or it exited
//     without running anything.
//   - ErrNotInstrumented: a file could not be instrumented, so what its
//     tests reached in it was not measured.
func (this *TestSuite) Run(ctx context.Context, root string, requests []app.TestRequest, report func(app.TestOutcome)) (run app.RunCoverage, err error) {
	run = app.RunCoverage{Lines: map[string]app.LineCoverage{}, Probes: map[string][]rules.Probe{}, Hits: map[string]map[string][]int{}, Shared: map[string]bool{}}
	read, tests, err := collect(root)
	if err != nil {
		return run, err
	}

	nodes := planNodes(tests, requests)
	if len(nodes) == 0 {
		return run, nil
	}

	base, err := filepath.Abs(root)
	if err == nil {
		base, err = filepath.EvalSymlinks(base)
	}

	if err != nil {
		return run, err
	}

	python := this.interpreter(base)
	if output, err := exec.CommandContext(ctx, python, "-c", "import pytest").CombinedOutput(); err != nil {
		return run, fmt.Errorf("%w: pytest is not installed for %s: %s", ErrPytest, python, strings.TrimSpace(string(output)))
	}

	cover, err := instrumentRun(base, read)
	if err != nil {
		return run, err
	}

	defer func() { _ = os.RemoveAll(cover.dir) }()
	events := filepath.Join(cover.dir, "events.jsonl")
	records := filepath.Join(cover.dir, "records")
	if err := os.MkdirAll(records, 0o755); err != nil {
		return run, err
	}

	command := exec.CommandContext(ctx, python, append([]string{"-m", "pytest", "-p", "treatycover", "-p", "no:cacheprovider", "-q", "--color=no"}, nodes...)...)
	command.Dir = base
	command.Env = append(os.Environ(),
		"PYTHONPATH="+strings.Join(slices.DeleteFunc([]string{cover.dir, os.Getenv("PYTHONPATH")}, func(each string) bool { return each == "" }), string(os.PathListSeparator)),
		"PYTHONDONTWRITEBYTECODE=1", "TREATY_ROOT="+base, "TREATY_COVER_MAP="+cover.mapFile, "TREATY_COVER_DIR="+records, "TREATY_EVENTS="+events)
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = stopGrace
	var printed bytes.Buffer
	command.Stdout, command.Stderr = &printed, &printed
	if err := command.Start(); err != nil {
		return run, err
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	follow := &follower{report: report, loaded: map[int]bool{}, warned: map[int]string{}, cases: map[string]*caseTally{}}
	var offset int64
	for waiting := true; waiting; {
		select {
		case <-done:
			waiting = false
		case <-time.After(pollEvery):
		}

		offset = follow.read(events, offset)
	}

	follow.settle()
	if follow.seen == 0 && ctx.Err() == nil {
		output := printed.String()
		if len(output) > maxOutput {
			output = output[len(output)-maxOutput:]
		}

		return run, fmt.Errorf("%w: %s", ErrPytest, strings.TrimSpace(output))
	}

	lines := map[string]map[int]bool{}
	cover.read(records, follow, lines, &run)
	for file, hits := range lines {
		covered, uncovered := coverage.Split(hits)
		run.Lines[file] = app.LineCoverage{Covered: covered, Uncovered: uncovered}
	}

	if len(follow.warned) > 0 {
		var why []string
		for _, text := range follow.warned {
			why = append(why, text)
		}

		slices.Sort(why)
		return run, fmt.Errorf("%w: these files did not compile instrumented:\n%s", ErrNotInstrumented, strings.Join(why, "\n"))
	}

	return run, nil
}

// planNodes turns requests into pytest node ids: a whole module's test
// files, or each named test, a subtest being one case of a parametrized
// test.
func planNodes(tests []testFunction, requests []app.TestRequest) (result []string) {
	add := func(node string) {
		if !slices.Contains(result, node) {
			result = append(result, node)
		}
	}

	for _, request := range requests {
		for _, test := range tests {
			if test.module != request.Module {
				continue
			}

			if len(request.Names) == 0 {
				add(test.state.path)
				continue
			}

			for _, name := range request.Names {
				top, rest, sub := strings.Cut(name, "/")
				switch {
				case top != test.name:
				case sub:
					add(test.node + "[" + strings.ReplaceAll(rest, "∕", "/") + "]")
				default:
					add(test.node)
				}
			}
		}
	}

	return result
}

// event is one line the plugin appends while a run goes: a test starting
// or ending, a module failing to collect, a file loading instrumented, or
// one that could not.
type event struct {
	Event    string  `json:"e"`
	Module   string  `json:"m"`
	Test     string  `json:"t"`
	Status   string  `json:"s"`
	Duration float64 `json:"d"`
	Output   string  `json:"o"`
	File     int     `json:"f"`
}

// caseTally is what the cases of a parametrized test came to.
type caseTally struct {
	module  string
	status  string
	elapsed float64
}

// follower turns a run's events into outcomes as they arrive, keeping the
// files loaded instrumented and those that could not be.
type follower struct {
	report func(app.TestOutcome)
	loaded map[int]bool
	warned map[int]string
	cases  map[string]*caseTally
	seen   int
}

// read takes the complete lines added to the events file since offset and
// returns the offset after them.
func (this *follower) read(name string, offset int64) int64 {
	file, err := os.Open(name)
	if err != nil {
		return offset
	}

	defer func() { _ = file.Close() }()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return offset
	}

	reader := bufio.NewReader(file)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return offset
		}

		offset += int64(len(line))
		var each event
		if json.Unmarshal(line, &each) == nil {
			this.handle(each)
		}
	}
}

// handle reports one event.
func (this *follower) handle(each event) {
	top, _, sub := strings.Cut(each.Test, "/")
	switch each.Event {
	case "load":
		this.loaded[each.File] = true
	case "warn":
		this.warned[each.File] = each.Output
	case "module":
		this.seen++
		this.report(app.TestOutcome{Module: each.Module, Status: app.TestFailed, Output: each.Output})
	case "start":
		this.seen++
		if sub && this.cases[each.Module+"#"+top] == nil {
			this.cases[each.Module+"#"+top] = &caseTally{module: each.Module}
			this.report(app.TestOutcome{Module: each.Module, Name: top, Status: app.TestRunning})
		}

		this.report(app.TestOutcome{Module: each.Module, Name: each.Test, Status: app.TestRunning})
	case "end":
		this.report(app.TestOutcome{Module: each.Module, Name: each.Test, Status: each.Status, Elapsed: each.Duration, Output: each.Output})
		if tally := this.cases[each.Module+"#"+top]; sub && tally != nil {
			tally.elapsed += each.Duration
			switch {
			case tally.status == "" || tally.status == app.TestSkipped:
				tally.status = each.Status
			case each.Status == app.TestFailed:
				tally.status = app.TestFailed
			}
		}
	}
}

// settle reports each parametrized test as its cases came out: failed when
// one failed, passed when one passed and none failed, else skipped.
func (this *follower) settle() {
	for id, tally := range this.cases {
		_, name, _ := strings.Cut(id, "#")
		this.report(app.TestOutcome{Module: tally.module, Name: name, Status: tally.status, Elapsed: tally.elapsed})
	}
}

// instrumented is one run's instrumentation: the directory holding the
// plugin and the instrumented files, the map the plugin reads, and the
// instrumented files with their probes, by the file index records name.
type instrumented struct {
	dir     string
	mapFile string
	files   []string
	probes  [][]rules.Probe
}

// read takes what the run's tests recorded in a directory into lines and
// run, for the files the run loaded instrumented.
func (this *instrumented) read(out string, follow *follower, lines map[string]map[int]bool, run *app.RunCoverage) {
	names, _ := filepath.Glob(filepath.Join(out, "*.jsonl"))
	var records []coverage.Record
	for _, name := range names {
		if data, err := os.ReadFile(name); err == nil {
			records = append(records, coverage.ParseRecords(data)...)
		}
	}

	probes := slices.Clone(this.probes)
	index := map[string]int{}
	for each, file := range this.files {
		index[file] = each
		if _, failed := follow.warned[each]; failed {
			probes[each] = nil
		}
	}

	include := func(file string) bool {
		_, failed := follow.warned[index[file]]
		return follow.loaded[index[file]] && !failed
	}

	coverage.Collect(records, this.files, probes, include, coverage.Run{Probes: run.Probes, Hits: run.Hits, Shared: run.Shared, Lines: lines})
}

// instrumentRun instruments every non-test file of the tree into a
// temporary directory, with the plugin that serves them and the map from
// each original's real path to its copy.
//
// Returns:
//   - result: the run's instrumentation.
//   - err: a file could not be read or written.
func instrumentRun(base string, read extraction) (result *instrumented, err error) {
	dir, err := os.MkdirTemp("", "treaty-instrument-*")
	if err != nil {
		return nil, err
	}

	result = &instrumented{dir: dir, mapFile: filepath.Join(dir, "map.json")}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
			result = nil
		}
	}()

	type entry struct {
		Source string `json:"src"`
		File   int    `json:"file"`
		Size   int    `json:"size"`
	}

	entries := map[string]entry{}
	for _, state := range read.states {
		if isTest(path.Base(state.path)) || inTests(state.path) {
			continue
		}

		original := filepath.Join(base, filepath.FromSlash(state.path))
		out, probes := instrument(state.src, constantsFor(read.graph, state))
		target := filepath.Join(dir, strconv.Itoa(len(result.files))+".py")
		if err := os.WriteFile(target, out, 0o644); err != nil {
			return nil, err
		}

		entries[original] = entry{Source: target, File: len(result.files), Size: len(probes)}
		result.files, result.probes = append(result.files, state.path), append(result.probes, probes)
	}

	data, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}

	if err := os.WriteFile(result.mapFile, data, 0o644); err != nil {
		return nil, err
	}

	return result, os.WriteFile(filepath.Join(dir, "treatycover.py"), []byte(coverPlugin), 0o644)
}

// inTests reports whether a file is in a tests or test directory, which
// holds test helpers rather than the code under test.
func inTests(file string) bool {
	return slices.ContainsFunc(strings.Split(path.Dir(file), "/"), func(part string) bool { return part == "tests" || part == "test" })
}
