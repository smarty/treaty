package javascript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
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
	// maxOutput is how much of a runner's own output is kept.
	maxOutput = 32 * 1024

	// stopGrace is how long a runner may take to stop after an interrupt
	// before it is killed.
	stopGrace = 5 * time.Second

	// pollEvery is how often a run's events are read while it goes.
	pollEvery = 100 * time.Millisecond

	runnerVitest = "vitest"
	runnerJest   = "jest"
	runnerNode   = "node:test"
)

var (
	ErrRunner          = errors.New("tests could not run")
	ErrNotInstrumented = coverage.ErrNotInstrumented
)

var (
	// describers name a group of tests, and testers a test, when called
	// with a title and a function.
	describers = []string{"describe", "suite", "context", "fdescribe", "xdescribe"}
	testers    = []string{"it", "test", "specify", "fit", "xit", "xtest"}

	// hooks run around a file's tests, so what they use is what each uses.
	hooks = []string{"beforeEach", "beforeAll", "afterEach", "afterAll", "before", "after"}

	// placeholders are where a test.each or describe.each title, or a
	// template literal's, takes each case's values, as the runner names
	// them once regexp.QuoteMeta has escaped them.
	placeholders = regexp.MustCompile(`%[sdifjop#]|\\\$[A-Za-z_][A-Za-z0-9_.]*|\\\$\\\{[^}]*\\}`)
)

// TestSuite finds JavaScript or TypeScript tests in .test. and .spec. files
// and __tests__ directories, and runs them with the runner their package
// uses: Vitest, Jest or else node:test.
type TestSuite struct {
	language string
}

// NewTestSuite creates the test suite of one language.
//
// Parameters:
//   - language: js or ts, the id prefix of the modules whose tests it runs.
//
// Returns:
//   - result: the suite.
func NewTestSuite(language string) *TestSuite {
	return &TestSuite{language: language}
}

// Language is js or ts.
//
// Returns:
//   - result: the id prefix of the modules whose tests this suite runs.
func (this *TestSuite) Language() string {
	return this.language
}

// testCall is one test a test file declares: its file, the titles of the
// describes around it and its own, the line it starts on, the tokens of
// what it runs, its hooks and its describes' setup included, and, when
// one of its titles takes values, as test.each's do, the first that does
// and the patterns its titles match at run time, apart or joined by
// spaces, as Jest names a test.
type testCall struct {
	state    *fileState
	titles   []string
	line     int
	tokens   []token
	template int
	pattern  *regexp.Regexp
	spaced   *regexp.Regexp
}

// name is a test's name: its file's, without the extension, then its
// titles, joined by >. A / in a title, which would start a subtest, reads
// as a division slash.
func (this testCall) name() string {
	return testName(this.state.path, this.titles)
}

// testName names a test of a file by its titles.
func testName(file string, titles []string) string {
	parts := []string{strings.TrimSuffix(path.Base(file), path.Ext(file))}
	for _, title := range titles {
		parts = append(parts, strings.ReplaceAll(title, "/", "∕"))
	}

	return strings.Join(parts, " > ")
}

// collect reads root's files, tests included, and finds the tests in the
// test files of a language's modules.
func collect(root, language string) (read extraction, tests []testCall, err error) {
	read, err = extract(root, true)
	if err != nil {
		return extraction{}, nil, err
	}

	for _, state := range read.states {
		if state.test && strings.HasPrefix(state.module, language+":") {
			tests = append(tests, findTests(state)...)
		}
	}

	return read, tests, nil
}

// testScanner walks one test file's tokens for describe, it and test
// calls.
type testScanner struct {
	state  *fileState
	tokens []token
}

// findTests finds the tests one file declares with a title the source
// spells out.
func findTests(state *fileState) []testCall {
	this := &testScanner{state: state, tokens: lex(state.src, state.jsx)}
	return this.block(0, len(this.tokens), nil, -1)
}

// at gives the token at index, or an empty operator past the end.
func (this *testScanner) at(index int) token {
	if index < 0 || index >= len(this.tokens) {
		return token{kind: tokenOperator}
	}

	return this.tokens[index]
}

// block finds the tests in tokens[from:to], the file or a describe's body,
// under titles, the first of them at template taking values when it is not
// -1. Each test uses what the block's own code does: in a describe, its
// setup and hooks; in the file, its hooks.
func (this *testScanner) block(from, to int, titles []string, template int) (result []testCall) {
	var own []token
	for index := from; index < to; index++ {
		current := this.tokens[index]
		previous := this.at(index - 1)
		if current.kind != tokenIdent || previous.is(".") || previous.is("?.") {
			if titles != nil {
				own = append(own, current)
			}

			continue
		}

		describe, test, hook := slices.Contains(describers, current.text), slices.Contains(testers, current.text), slices.Contains(hooks, current.text)
		open, each := this.callee(index)
		if !describe && !test && !hook || !this.at(open).is("(") {
			if titles != nil {
				own = append(own, current)
			}

			continue
		}

		close := min(matching(this.tokens, open), to-1)
		title, templated, ok := this.title(open + 1)
		switch {
		case hook || !ok:
			own = append(own, this.tokens[index:close+1]...)
		case describe:
			first := template
			if first < 0 && (each || templated) {
				first = len(titles)
			}

			result = append(result, this.block(open+2, close, append(slices.Clone(titles), title), first)...)
		default:
			first := template
			if first < 0 && (each || templated) {
				first = len(titles)
			}

			found := testCall{state: this.state, titles: append(slices.Clone(titles), title), line: current.line, tokens: this.tokens[open : close+1], template: first}
			found.pattern, found.spaced = titlePattern(found.titles, first, "\x00"), titlePattern(found.titles, first, " ")
			result = append(result, found)
		}

		index = close
	}

	for index := range result {
		result[index].tokens = append(slices.Clone(result[index].tokens), own...)
	}

	return result
}

// callee reads what follows a describe or test name up to its call: its
// modifiers, as in it.only or test.skipIf(x), and a table, as in
// test.each(rows) or test.each`table`.
//
// Returns:
//   - open: the index of the call's opening parenthesis, if it has one.
//   - each: the test takes values from a table.
func (this *testScanner) callee(index int) (open int, each bool) {
	at := index + 1
	for this.at(at).is(".") && this.at(at+1).kind == tokenIdent {
		name := this.at(at + 1).text
		at += 2
		switch {
		case name == "each" || name == "for":
			each = true
			if this.at(at).is("(") {
				at = matching(this.tokens, at) + 1
			}

			for this.at(at).kind == tokenString {
				text := this.at(at).text
				at++
				if strings.HasSuffix(text, "`") && !strings.HasSuffix(text, "\\`") && len(text) > 1 {
					break
				}
			}
		case (name == "skipIf" || name == "runIf") && this.at(at).is("("):
			at = matching(this.tokens, at) + 1
		}
	}

	return at, each
}

// title reads a test's title at index: a string, a template literal, whose
// expressions take values, or a name, as describe(Service, ...) is titled
// Service.
func (this *testScanner) title(index int) (title string, templated, ok bool) {
	current := this.at(index)
	switch {
	case current.kind == tokenIdent && !isKeyword(current.text):
		return current.text, false, true
	case current.kind != tokenString:
		return "", false, false
	}

	if text, ok := unquote(current); ok {
		return text, false, true
	}

	if !strings.HasPrefix(current.text, "`") {
		return "", false, false
	}

	for end := index; end < len(this.tokens) && end < index+256; end++ {
		if last := this.tokens[end]; last.kind == tokenString && strings.HasSuffix(last.text, "`") && (end > index || len(last.text) > 1) {
			text := string(this.state.src[current.start+1 : last.end-1])
			return text, true, true
		}
	}

	return "", false, false
}

// titlePattern matches the titles a test has at run time, joined by
// separator, when one of them, from first on, takes values: each
// placeholder matches anything.
func titlePattern(titles []string, first int, separator string) *regexp.Regexp {
	if first < 0 {
		return nil
	}

	parts := make([]string, len(titles))
	for index, title := range titles {
		parts[index] = regexp.QuoteMeta(title)
		if index >= first {
			parts[index] = placeholders.ReplaceAllString(parts[index], ".*")
		}
	}

	return regexp.MustCompile("^" + strings.Join(parts, regexp.QuoteMeta(separator)) + "$")
}

// Discover finds every test in the tree's test files and the symbols each
// one uses, directly or through helpers in test files.
//
// Parameters:
//   - root: the repository root.
//   - g: the graph of root.
//
// Returns:
//   - result: the tests, without ids.
//   - err: a file could not be read.
func (this *TestSuite) Discover(root string, g *graph.Graph) (result []app.TestCase, err error) {
	read, tests, err := collect(root, this.language)
	if err != nil {
		return nil, err
	}

	methods := map[string][]*graph.Symbol{}
	for _, symbol := range read.graph.Symbols {
		if symbol.Kind == graph.KindMethod {
			name := symbol.Name[strings.LastIndex(symbol.Name, ".")+1:]
			methods[name] = append(methods[name], symbol)
		}
	}

	// Each test is a symbol of the tests' graph for as long as it takes to
	// find what it references.
	starts := make([]string, len(tests))
	for index, each := range tests {
		symbol := read.graph.AddSymbol(&graph.Symbol{ID: graph.SymbolID(each.state.module, "test:"+strconv.Itoa(index)), Module: each.state.module, Kind: graph.KindFunction, File: each.state.path, Line: each.line})
		each.state.references(read.graph, symbol, &declaration{refs: each.tokens}, methods)
		starts[index] = symbol.ID
	}

	helpers, members, uses := map[string]bool{}, map[string][]string{}, map[string][]string{}
	for _, symbol := range read.graph.Symbols {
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
			byName[symbol.Name] = append(byName[symbol.Name], symbol)
		}
	}

	for index, each := range tests {
		var targets []string
		for _, target := range coverage.Reach(starts[index], uses, members, helpers) {
			if g.Symbol(target) != nil {
				targets = append(targets, target)
			}
		}

		// A describe or test is often titled for what it tests, as
		// describe('parse') or describe('Service#map') are.
		for _, title := range each.titles {
			title = strings.NewReplacer("#", ".", "()", "").Replace(strings.TrimSpace(title))
			if named := byName[title]; len(named) == 1 && !slices.Contains(targets, named[0].ID) {
				targets = append(targets, named[0].ID)
			}
		}

		slices.Sort(targets)
		result = append(result, app.TestCase{Module: each.state.module, Name: each.name(), Kind: "test", File: each.state.path, Line: each.line, Targets: targets})
	}

	return result, nil
}

// Run runs JavaScript or TypeScript tests, measuring what each reaches:
// one run per package and runner, with Vitest, Jest or node:test.
//
// Notes:
//   - Each runner is given instrumented copies of the tree's files in
//     place of the files, through a Vitest plugin, a Jest transform or a
//     Node module hook, so the working tree is never touched. A copy that
//     does not parse is not given, and the run says which.
//   - The cases of a test that takes values, as test.each does, are its
//     subtests.
//   - Tests that fail are not an error: they are outcomes.
//
// Parameters:
//   - ctx: cancels the run; the runner is interrupted, then killed.
//   - root: the repository root.
//   - requests: the tests to run, by module.
//   - report: receives every outcome.
//
// Returns:
//   - run: the lines covered and missed, and what each test reached, by
//     file.
//   - err: the tests could not run.
//
// Errors:
//   - ErrRunner: Node or the package's runner is not installed, or no run
//     ran anything.
//   - ErrNotInstrumented: a file could not be instrumented, so what its
//     tests reached in it was not measured.
func (this *TestSuite) Run(ctx context.Context, root string, requests []app.TestRequest, report func(app.TestOutcome)) (run app.RunCoverage, err error) {
	run = app.RunCoverage{Lines: map[string]app.LineCoverage{}, Probes: map[string][]rules.Probe{}, Hits: map[string]map[string][]int{}, Shared: map[string]bool{}}
	read, tests, err := collect(root, this.language)
	if err != nil {
		return run, err
	}

	base, err := filepath.Abs(root)
	if err == nil {
		base, err = filepath.EvalSymlinks(base)
	}

	if err != nil {
		return run, err
	}

	runs := planRuns(base, tests, requests)
	if len(runs) == 0 {
		return run, nil
	}

	node, err := exec.LookPath("node")
	if err != nil {
		return run, fmt.Errorf("%w: node is not installed", ErrRunner)
	}

	cover, err := instrumentRun(base, read)
	if err != nil {
		return run, err
	}

	defer func() { _ = os.RemoveAll(cover.dir) }()
	if err := cover.check(ctx, node); err != nil {
		return run, err
	}

	follow := &follower{report: report, names: newNamer(base, tests, read.states), loaded: map[int]bool{}, cases: map[string]*caseTally{}}
	var failures []string
	for index, each := range runs {
		if ctx.Err() != nil {
			break
		}

		before := follow.seen
		output, err := cover.run(ctx, node, index, each, follow)
		if err != nil {
			failures = append(failures, err.Error())
		} else if follow.seen == before && ctx.Err() == nil {
			failures = append(failures, fmt.Sprintf("%s in %s ran nothing: %s", each.runner, each.dir, output))
		}
	}

	follow.settle()
	if follow.seen == 0 && ctx.Err() == nil {
		return run, fmt.Errorf("%w: %s", ErrRunner, strings.Join(failures, "\n"))
	}

	lines := map[string]map[int]bool{}
	cover.read(follow, lines, &run)
	for file, hits := range lines {
		covered, uncovered := coverage.Split(hits)
		run.Lines[file] = app.LineCoverage{Covered: covered, Uncovered: uncovered}
	}

	if len(cover.warned) > 0 {
		var why []string
		for _, text := range cover.warned {
			why = append(why, text)
		}

		slices.Sort(why)
		return run, fmt.Errorf("%w: these files did not parse instrumented:\n%s", ErrNotInstrumented, strings.Join(why, "\n"))
	}

	return run, nil
}

// plannedRun is one runner run: the runner, the package directory it runs
// in and the config it found there, the test files it runs, and, when it
// runs named tests rather than whole files, the pattern their names match.
type plannedRun struct {
	runner  string
	dir     string
	config  string
	files   []string
	names   []testCall
	pattern string
}

// planRuns groups the tests requests ask for by the runner and package
// that run them, apart from whole files.
func planRuns(base string, tests []testCall, requests []app.TestRequest) (result []*plannedRun) {
	runners := map[string]runnerChoice{}
	find := func(dir string, runner runnerChoice, named bool) *plannedRun {
		for _, each := range result {
			if each.runner == runner.name && each.dir == runner.dir && (each.names != nil) == named {
				return each
			}
		}

		each := &plannedRun{runner: runner.name, dir: runner.dir, config: runner.config}
		if named {
			each.names = []testCall{}
		}

		result = append(result, each)
		return each
	}

	for _, request := range requests {
		for _, test := range tests {
			if test.state.module != request.Module {
				continue
			}

			file := filepath.Join(base, filepath.FromSlash(test.state.path))
			runner, ok := runners[path.Dir(test.state.path)]
			if !ok {
				runner = chooseRunner(base, filepath.Dir(file))
				runners[path.Dir(test.state.path)] = runner
			}

			named := len(request.Names) > 0
			if named && !slices.ContainsFunc(request.Names, func(name string) bool { top, _, _ := strings.Cut(name, "/"); return top == test.name() }) {
				continue
			}

			each := find(runner.dir, runner, named)
			if !slices.Contains(each.files, file) {
				each.files = append(each.files, file)
			}

			if named {
				each.names = append(each.names, test)
			}
		}
	}

	for _, each := range result {
		each.pattern = namePattern(each.runner, each.names)
	}

	return result
}

// namePattern is the regular expression a runner's name filter is given
// for tests: their titles joined as the runner joins them, by > for Vitest
// and by spaces otherwise, or both, since Vitest joined them by spaces
// before version 3.
func namePattern(runner string, tests []testCall) string {
	if len(tests) == 0 {
		return ""
	}

	var choices []string
	for _, test := range tests {
		parts := make([]string, len(test.titles))
		for index, title := range test.titles {
			parts[index] = regexp.QuoteMeta(title)
			if test.template >= 0 && index >= test.template {
				parts[index] = placeholders.ReplaceAllString(parts[index], ".*")
			}
		}

		joined := strings.Join(parts, " ")
		if runner == runnerVitest {
			joined = "(?:" + strings.Join(parts, " > ") + "|" + joined + ")"
		}

		if !slices.Contains(choices, joined) {
			choices = append(choices, joined)
		}
	}

	return "^(?:" + strings.Join(choices, "|") + ")$"
}

// runnerChoice is the runner a directory's tests run with, the package
// directory it runs in and the config file it found there, if any.
type runnerChoice struct {
	name   string
	dir    string
	config string
}

// chooseRunner finds the runner of the tests in dir: the nearest package,
// up to base, that has Vitest or Jest as a dependency or a config file for
// one, or else node:test in the nearest package.
func chooseRunner(base, dir string) runnerChoice {
	fallback := ""
	for current := dir; ; current = filepath.Dir(current) {
		data, err := os.ReadFile(filepath.Join(current, "package.json"))
		if err == nil {
			if fallback == "" {
				fallback = current
			}

			var manifest struct {
				Dependencies    map[string]any `json:"dependencies"`
				DevDependencies map[string]any `json:"devDependencies"`
				Jest            any            `json:"jest"`
			}

			_ = json.Unmarshal(data, &manifest)
			has := func(name string) bool {
				_, runtime := manifest.Dependencies[name]
				_, development := manifest.DevDependencies[name]
				return runtime || development
			}

			if config := configFile(current, "vitest.config", "vite.config"); has("vitest") || strings.Contains(path.Base(config), "vitest.") {
				return runnerChoice{name: runnerVitest, dir: current, config: config}
			}

			if config := configFile(current, "jest.config"); has("jest") || manifest.Jest != nil || config != "" {
				return runnerChoice{name: runnerJest, dir: current, config: config}
			}
		}

		if current == base || filepath.Dir(current) == current || !strings.HasPrefix(current, base) {
			break
		}
	}

	if fallback == "" {
		fallback = base
	}

	return runnerChoice{name: runnerNode, dir: fallback}
}

// configFile finds the first config file in dir with one of the stems and
// a script's extension, or empty.
func configFile(dir string, stems ...string) string {
	for _, stem := range stems {
		for _, extension := range []string{".ts", ".mts", ".cts", ".js", ".mjs", ".cjs", ".json"} {
			if name := filepath.Join(dir, stem+extension); fileExists(name) {
				return name
			}
		}
	}

	return ""
}

// fileExists reports whether a file exists.
func fileExists(name string) bool {
	info, err := os.Stat(name)
	return err == nil && !info.IsDir()
}

// binary finds a package's command in the node_modules/.bin of dir or a
// directory above it.
func binary(dir, name string) (string, bool) {
	for current := dir; ; current = filepath.Dir(current) {
		for _, each := range []string{name, name + ".cmd"} {
			if candidate := filepath.Join(current, "node_modules", ".bin", each); fileExists(candidate) {
				return candidate, true
			}
		}

		if filepath.Dir(current) == current {
			return "", false
		}
	}
}

// namer turns what a runner calls a test, its file's real path and its
// titles, into the test's name, and its case's when it takes values.
type namer struct {
	base   string
	states map[string]*fileState
	exact  map[string]string
	spaced map[string]string
	tests  map[string][]testCall
}

// newNamer indexes a run's tests by file and titles.
func newNamer(base string, tests []testCall, states []*fileState) *namer {
	this := &namer{base: base, states: map[string]*fileState{}, exact: map[string]string{}, spaced: map[string]string{}, tests: map[string][]testCall{}}
	for _, state := range states {
		this.states[state.path] = state
	}

	for _, test := range tests {
		this.exact[test.state.path+"\x00"+strings.Join(test.titles, "\x00")] = test.name()
		this.spaced[test.state.path+"\x00"+strings.Join(test.titles, " ")] = test.name()
		this.tests[test.state.path] = append(this.tests[test.state.path], test)
	}

	return this
}

// relative gives a test file's path relative to the root, or empty.
func (this *namer) relative(file string) string {
	relative, err := filepath.Rel(this.base, file)
	if err != nil || strings.HasPrefix(relative, "..") {
		return ""
	}

	return filepath.ToSlash(relative)
}

// module gives the module of a test file a runner named.
func (this *namer) module(file string) string {
	if state := this.states[this.relative(file)]; state != nil {
		return state.module
	}

	return ""
}

// name names the test a runner called by its titles in a file.
//
// Returns:
//   - name: the test's name; one the file does not declare by that title,
//     such as one titled by a variable, is named as the runner names it.
//   - sub: the case's name, when the test takes values, or empty.
//   - known: the file declares the test.
func (this *namer) name(file string, titles []string) (name, sub string, known bool) {
	relative := this.relative(file)
	key := relative + "\x00" + strings.Join(titles, "\x00")
	if name, ok := this.exact[key]; ok {
		return name, "", true
	}

	if name, ok := this.spaced[relative+"\x00"+strings.Join(titles, " ")]; ok {
		return name, "", true
	}

	for _, test := range this.tests[relative] {
		if test.pattern == nil || len(test.titles) != len(titles) || !test.pattern.MatchString(strings.Join(titles, "\x00")) {
			continue
		}

		var cases []string
		for _, title := range titles[test.template:] {
			cases = append(cases, strings.ReplaceAll(title, "/", "∕"))
		}

		return test.name(), strings.Join(cases, " > "), true
	}

	// Jest's setup may know a test only by its titles joined by spaces.
	joined := strings.Join(titles, " ")
	for _, test := range this.tests[relative] {
		if test.spaced != nil && test.spaced.MatchString(joined) {
			sub := strings.TrimPrefix(joined, strings.Join(test.titles[:test.template], " "))
			return test.name(), strings.ReplaceAll(strings.TrimPrefix(sub, " "), "/", "∕"), true
		}
	}

	return testName(relative, titles), "", false
}

// event is one line a run appends to its events file.
type event struct {
	Event    string   `json:"e"`
	File     string   `json:"f"`
	Titles   []string `json:"p"`
	Status   string   `json:"s"`
	Duration float64  `json:"d"`
	Output   string   `json:"o"`
	Index    int      `json:"i"`
}

// caseTally is what the cases of a test that takes values came to.
type caseTally struct {
	module  string
	name    string
	status  string
	elapsed float64
}

// follower turns a run's events into outcomes as they arrive, keeping the
// files that loaded instrumented.
type follower struct {
	report func(app.TestOutcome)
	names  *namer
	loaded map[int]bool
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
	if each.Event == "load" {
		this.loaded[each.Index] = true
		return
	}

	module := this.names.module(each.File)
	if module == "" {
		return
	}

	if each.Event == "module" {
		this.seen++
		this.report(app.TestOutcome{Module: module, Status: app.TestFailed, Output: each.Output})
		return
	}

	name, sub, known := this.names.name(each.File, each.Titles)
	full, tally := name, this.cases[module+"#"+name]
	if sub != "" {
		full = name + "/" + sub
	}

	switch each.Event {
	case "start":
		if !known {
			return
		}

		this.seen++
		if sub != "" && tally == nil {
			this.cases[module+"#"+name] = &caseTally{module: module, name: name}
			this.report(app.TestOutcome{Module: module, Name: name, Status: app.TestRunning})
		}

		this.report(app.TestOutcome{Module: module, Name: full, Status: app.TestRunning})
	case "end":
		this.seen++
		this.report(app.TestOutcome{Module: module, Name: full, Status: each.Status, Elapsed: each.Duration, Output: each.Output})
		if sub == "" {
			return
		}

		if tally == nil {
			tally = &caseTally{module: module, name: name}
			this.cases[module+"#"+name] = tally
		}

		tally.elapsed += each.Duration
		switch {
		case tally.status == "" || tally.status == app.TestSkipped:
			tally.status = each.Status
		case each.Status == app.TestFailed:
			tally.status = app.TestFailed
		}
	}
}

// settle reports each test that takes values as its cases came out: failed
// when one failed, passed when one passed and none failed, else skipped.
func (this *follower) settle() {
	for _, tally := range this.cases {
		if tally.status != "" {
			this.report(app.TestOutcome{Module: tally.module, Name: tally.name, Status: tally.status, Elapsed: tally.elapsed})
		}
	}
}

// instrumented is one run's instrumentation: the directory holding the
// runners' scripts, the instrumented files and what the runs write, the
// map the scripts read, the instrumented files with their probes, by the
// file index records name, and the files whose copies did not parse.
type instrumented struct {
	dir     string
	mapFile string
	entries map[string]coverEntry
	files   []string
	probes  [][]rules.Probe
	warned  map[int]string
}

// coverEntry is how the map names one instrumented file's copy.
type coverEntry struct {
	Source string `json:"src"`
	File   int    `json:"file"`
	Size   int    `json:"size"`
}

// instrumentRun instruments every non-test script of the tree into a
// temporary directory, with the map from each original's real path to its
// copy. A component, such as a .vue file, runs as it is.
//
// Returns:
//   - result: the run's instrumentation.
//   - err: a file could not be read or written.
func instrumentRun(base string, read extraction) (result *instrumented, err error) {
	dir, err := os.MkdirTemp("", "treaty-instrument-*")
	if err != nil {
		return nil, err
	}

	result = &instrumented{dir: dir, mapFile: filepath.Join(dir, "map.json"), entries: map[string]coverEntry{}, warned: map[int]string{}}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
			result = nil
		}
	}()

	for _, each := range []string{"copies", "records"} {
		if err := os.MkdirAll(filepath.Join(dir, each), 0o755); err != nil {
			return nil, err
		}
	}

	for _, state := range read.states {
		if state.test || component(state.path) {
			continue
		}

		index := len(result.files)
		out, probes := instrument(state.src, state.typed, state.jsx, index, constantsFor(read.graph, state))
		if len(probes) == 0 {
			continue
		}

		target := filepath.Join(dir, "copies", strconv.Itoa(index)+path.Ext(state.path))
		if err := os.WriteFile(target, out, 0o644); err != nil {
			return nil, err
		}

		result.entries[filepath.Join(base, filepath.FromSlash(state.path))] = coverEntry{Source: target, File: index, Size: len(probes)}
		result.files, result.probes = append(result.files, state.path), append(result.probes, probes)
	}

	return result, result.writeMap()
}

// writeMap writes the map the runners' scripts read.
func (this *instrumented) writeMap() error {
	data, err := json.Marshal(this.entries)
	if err != nil {
		return err
	}

	return os.WriteFile(this.mapFile, data, 0o644)
}

// check parses each copy with Node and leaves out of the map those that do
// not parse where their originals do, so those files run as they are.
func (this *instrumented) check(ctx context.Context, node string) error {
	script := filepath.Join(this.dir, "check.mjs")
	if err := os.WriteFile(script, []byte(parseCheck), 0o644); err != nil {
		return err
	}

	output, err := exec.CommandContext(ctx, node, "--experimental-vm-modules", "--no-warnings", script, this.mapFile).Output()
	if err != nil {
		return nil
	}

	for line := range bytes.SplitSeq(output, []byte("\n")) {
		var broken struct {
			File   string `json:"f"`
			Output string `json:"o"`
		}

		if json.Unmarshal(line, &broken) != nil {
			continue
		}

		if entry, ok := this.entries[broken.File]; ok {
			this.warned[entry.File] = this.files[entry.File] + ": " + broken.Output
			delete(this.entries, broken.File)
		}
	}

	if len(this.warned) == 0 {
		return nil
	}

	return this.writeMap()
}

// run runs one planned run and follows its events.
//
// Returns:
//   - output: the end of what the runner printed.
//   - err: the runner is not installed or could not start.
func (this *instrumented) run(ctx context.Context, node string, index int, planned *plannedRun, follow *follower) (output string, err error) {
	arguments, err := this.command(node, index, planned)
	if err != nil {
		return "", err
	}

	events := filepath.Join(this.dir, "events.jsonl")
	command := exec.CommandContext(ctx, arguments[0], arguments[1:]...)
	command.Dir = planned.dir
	command.Env = append(os.Environ(), "TREATY_COVER_MAP="+this.mapFile, "TREATY_COVER_DIR="+filepath.Join(this.dir, "records"), "TREATY_EVENTS="+events,
		"NO_COLOR=1", "FORCE_COLOR=0", "VITE_CONFIG_NATIVE_IGNORE_WARNING=true")
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = stopGrace
	var printed bytes.Buffer
	command.Stdout, command.Stderr = &printed, &printed
	if err := command.Start(); err != nil {
		return "", fmt.Errorf("%s in %s could not start: %w", planned.runner, planned.dir, err)
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	offset := int64(0)
	if info, err := os.Stat(events); err == nil {
		offset = info.Size()
	}

	for waiting := true; waiting; {
		select {
		case <-done:
			waiting = false
		case <-time.After(pollEvery):
		}

		offset = follow.read(events, offset)
	}

	output = printed.String()
	if len(output) > maxOutput {
		output = output[len(output)-maxOutput:]
	}

	return strings.TrimSpace(output), nil
}

// command writes a planned run's scripts and gives the command that runs
// it.
func (this *instrumented) command(node string, index int, planned *plannedRun) (result []string, err error) {
	write := func(name, text string) (string, error) {
		full := filepath.Join(this.dir, name)
		return full, os.WriteFile(full, []byte(text), 0o644)
	}

	switch planned.runner {
	case runnerVitest:
		bin, ok := binary(planned.dir, "vitest")
		if !ok {
			return nil, fmt.Errorf("vitest is not installed in %s: run npm install", planned.dir)
		}

		setup, err := write("vitest-setup.mjs", vitestSetup)
		if err != nil {
			return nil, err
		}

		reporter, err := write("vitest-reporter.mjs", vitestReporter)
		if err != nil {
			return nil, err
		}

		base := "const base = {}"
		if planned.config != "" {
			base = fmt.Sprintf("import base from %q", planned.config)
		}

		config, err := write("vitest-"+strconv.Itoa(index)+".config.mjs", fmt.Sprintf(vitestConfig, base, planned.dir, setup, reporter))
		if err != nil {
			return nil, err
		}

		result = []string{bin, "run", "--config", config, "--root", planned.dir}
		if planned.pattern != "" {
			result = append(result, "--testNamePattern", planned.pattern)
		}

		for _, file := range planned.files {
			relative, _ := filepath.Rel(planned.dir, file)
			result = append(result, filepath.ToSlash(relative))
		}
	case runnerJest:
		bin, ok := binary(planned.dir, "jest")
		if !ok {
			return nil, fmt.Errorf("jest is not installed in %s: run npm install", planned.dir)
		}

		names := map[string]string{"jest-transform.cjs": jestTransform, "jest-setup.cjs": jestSetup, "jest-reporter.cjs": jestReporter}
		paths := map[string]string{}
		for name, text := range names {
			if paths[name], err = write(name, text); err != nil {
				return nil, err
			}
		}

		config, err := write("jest-"+strconv.Itoa(index)+".config.cjs", fmt.Sprintf(jestConfig, planned.dir, paths["jest-transform.cjs"], paths["jest-setup.cjs"], paths["jest-reporter.cjs"]))
		if err != nil {
			return nil, err
		}

		result = []string{bin, "--config", config, "--rootDir", planned.dir, "--no-cache", "--watchman=false"}
		if planned.pattern != "" {
			result = append(result, "--testNamePattern", planned.pattern)
		}

		result = append(append(result, "--runTestsByPath"), planned.files...)
	default:
		hook, err := write("node-hook.mjs", nodeHook)
		if err != nil {
			return nil, err
		}

		reporter, err := write("node-reporter.mjs", nodeReporter)
		if err != nil {
			return nil, err
		}

		result = []string{node, "--test", "--import", fileURL(hook), "--test-reporter", fileURL(reporter), "--test-reporter-destination", "stdout"}
		if planned.pattern != "" {
			result = append(result, "--test-name-pattern", planned.pattern)
		}

		result = append(result, planned.files...)
	}

	return result, nil
}

// fileURL gives a file's path as a file URL, as Node's --import takes it.
func fileURL(name string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(name)}).String()
}

// read takes what the run's tests recorded into lines and run, for the
// files the run loaded instrumented.
func (this *instrumented) read(follow *follower, lines map[string]map[int]bool, run *app.RunCoverage) {
	type record struct {
		File   string   `json:"f"`
		Titles []string `json:"p"`
		Shared bool     `json:"s"`
		Hits   [][2]int `json:"h"`
	}

	names, _ := filepath.Glob(filepath.Join(this.dir, "records", "*.jsonl"))
	var records []coverage.Record
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			continue
		}

		for line := range bytes.SplitSeq(data, []byte("\n")) {
			var each record
			if json.Unmarshal(line, &each) != nil || len(each.Titles) == 0 {
				continue
			}

			module := follow.names.module(each.File)
			if module == "" {
				continue
			}

			name, _, _ := follow.names.name(each.File, each.Titles)
			records = append(records, coverage.Record{Module: module, Test: name, Shared: each.Shared, Hits: each.Hits})
		}
	}

	probes := slices.Clone(this.probes)
	index := map[string]int{}
	for each, file := range this.files {
		index[file] = each
		if _, failed := this.warned[each]; failed {
			probes[each] = nil
		}
	}

	include := func(file string) bool {
		_, failed := this.warned[index[file]]
		return follow.loaded[index[file]] && !failed
	}

	coverage.Collect(records, this.files, probes, include, coverage.Run{Probes: run.Probes, Hits: run.Hits, Shared: run.Shared, Lines: lines})
}
