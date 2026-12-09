package csharp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
	// maxOutput is how much of one test's output, or of a build's, is kept.
	maxOutput = 32 * 1024

	// stopGrace is how long dotnet test may take to stop after an interrupt
	// before it is killed.
	stopGrace = 5 * time.Second

	// resultsFile is the name the TRX logger writes each run's results to.
	resultsFile = "treaty.trx"
)

var (
	ErrDotnetTest      = errors.New("dotnet test failed")
	ErrNotInstrumented = coverage.ErrNotInstrumented

	// testAttributes are the attributes that make a method a test in xUnit,
	// NUnit and MSTest.
	testAttributes = map[string]bool{"Fact": true, "Theory": true, "Test": true, "TestCase": true, "TestCaseSource": true, "TestMethod": true, "DataTestMethod": true}
)

// TestSuite finds C# tests in test projects and runs them with dotnet
// test, which runs xUnit, NUnit and MSTest alike.
type TestSuite struct {
	command string
	cache   string
}

// NewTestSuite creates a C# test suite that runs the dotnet command on the
// PATH. Builds go to a cache under ~/.treaty, never to the tree's bin and
// obj directories.
//
// Returns:
//   - result: the suite.
func NewTestSuite() *TestSuite {
	cache := os.TempDir()
	if home, err := os.UserHomeDir(); err == nil {
		cache = filepath.Join(home, ".treaty", "cache")
	}

	return &TestSuite{command: "dotnet", cache: cache}
}

// testMethod is one test a test project declares: its file, module and
// name, Type.Method, its fully qualified name, and that name as dotnet
// test's filter knows it, with a nested type after a +.
type testMethod struct {
	state       *fileState
	declaration *declaration
	module      string
	name        string
	full        string
	filter      string
}

// catalog reads root's C# files, test projects included, and finds their
// tests.
func catalog(root string) (read extraction, tests []testMethod, err error) {
	read, err = NewExtractor().extract(root, true)
	if err != nil {
		return extraction{}, nil, err
	}

	for _, state := range read.states {
		if !state.project.test {
			continue
		}

		for _, each := range state.declarations {
			if each.kind != graph.KindMethod || each.member == memberConstructor || !testAttribute(each.header) {
				continue
			}

			var types []string
			for owner := each.owner; owner != nil; owner = owner.owner {
				types = append([]string{owner.simple}, types...)
			}

			name := strings.Join(append(types, each.simple), ".")
			full, filter := name, strings.Join(types, "+")+"."+each.simple
			if each.namespace != "" {
				full, filter = each.namespace+"."+full, each.namespace+"."+filter
			}

			tests = append(tests, testMethod{state: state, declaration: each, module: state.module, name: name, full: full, filter: filter})
		}
	}

	return read, tests, nil
}

// testAttribute reports whether a member's header carries an attribute that
// makes it a test, by name with or without the Attribute suffix, qualified
// or not, or one deriving its name from Fact or Theory, as SkippableFact.
func testAttribute(header []token) bool {
	depth := 0
	for index, current := range header {
		switch {
		case current.is("["):
			depth++
		case current.is("]"):
			depth--
		case depth == 1 && current.kind == tokenIdent && (index+1 == len(header) || !header[index+1].is(".")):
			name := strings.TrimSuffix(identifier(current.text), "Attribute")
			if testAttributes[name] || strings.HasSuffix(name, "Fact") || strings.HasSuffix(name, "Theory") {
				return true
			}
		case depth == 0 && !current.is("["):
			return false
		}
	}

	return false
}

// Discover finds every test method in the tree's test projects and the
// symbols each one uses, directly or through helpers in test projects.
//
// Parameters:
//   - root: the repository root.
//   - g: the graph of root.
//
// Returns:
//   - result: the tests, without ids.
//   - err: a file could not be read.
func (this *TestSuite) Discover(root string, g *graph.Graph) (result []app.TestCase, err error) {
	read, tests, err := catalog(root)
	if err != nil {
		return nil, err
	}

	helpers, members, uses := map[string]bool{}, map[string][]string{}, map[string][]string{}
	for _, symbol := range read.graph.Symbols {
		if owner := read.projects.owner(symbol.File); owner != nil && owner.test {
			helpers[symbol.ID] = true
		}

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

	types := map[string][]*graph.Symbol{}
	for _, symbol := range g.Symbols {
		if symbol.Kind == graph.KindType || symbol.Kind == graph.KindInterface {
			types[symbol.Name] = append(types[symbol.Name], symbol)
		}
	}

	for _, each := range tests {
		var targets []string
		for _, target := range coverage.Reach(read.made.ids[each.declaration], uses, members, helpers) {
			if g.Symbol(target) != nil {
				targets = append(targets, target)
			}
		}

		// A test class is named for what it tests, as OrderTests for Order.
		owner := ""
		if each.declaration.owner != nil {
			owner = each.declaration.owner.simple
		}

		for _, suffix := range []string{"Tests", "Test"} {
			if rest, ok := strings.CutSuffix(owner, suffix); ok {
				if named := types[rest]; len(named) == 1 && !slices.Contains(targets, named[0].ID) {
					targets = append(targets, named[0].ID)
				}

				break
			}
		}

		slices.Sort(targets)
		result = append(result, app.TestCase{Module: each.module, Name: each.name, Kind: "test", File: each.state.path, Line: each.declaration.line, Targets: targets})
	}

	return result, nil
}

// Language is cs.
//
// Returns:
//   - result: the id prefix of C# modules.
func (this *TestSuite) Language() string {
	return Language
}

// Run runs C# tests with dotnet test, one run per test project, measuring
// what each test reaches.
//
// Notes:
//   - Each run builds the test project and the projects it references with
//     their files instrumented, swapped in by an MSBuild target, so the
//     working tree is never touched; see instrument. A run whose
//     instrumented build fails runs again plainly, measuring nothing, and
//     reports why.
//   - dotnet test reports results when the run ends, so every test of a
//     run is running until then.
//   - The rows of a theory or test case make one test, which fails when
//     any of them does.
//   - Tests that fail are not an error: they are outcomes.
//
// Parameters:
//   - ctx: cancels the run; dotnet test is interrupted, then killed.
//   - root: the repository root.
//   - requests: the tests to run, by module.
//   - report: receives every outcome.
//
// Returns:
//   - run: the lines covered and missed, and what each test reached, by
//     file.
//   - err: dotnet test could not run.
//
// Errors:
//   - ErrDotnetTest: dotnet test could not start, or ran nothing.
//   - ErrNotInstrumented: a project could not be instrumented, or only its
//     instrumented build failed, so its tests ran without coverage; the
//     error holds why, such as the build's errors.
func (this *TestSuite) Run(ctx context.Context, root string, requests []app.TestRequest, report func(app.TestOutcome)) (run app.RunCoverage, err error) {
	run = app.RunCoverage{Lines: map[string]app.LineCoverage{}, Probes: map[string][]rules.Probe{}, Hits: map[string]map[string][]int{}, Shared: map[string]bool{}}
	read, tests, err := catalog(root)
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

	lines := map[string]map[int]bool{}
	var failures []string
	var unmeasured []error
	for _, each := range planRuns(read.projects, tests, requests) {
		if ctx.Err() != nil {
			break
		}

		for _, test := range each.tests {
			report(app.TestOutcome{Module: test.module, Name: test.name, Status: app.TestRunning})
		}

		switch err := this.invoke(ctx, base, read, each, report, lines, &run); {
		case errors.Is(err, ErrNotInstrumented):
			unmeasured = append(unmeasured, err)
		case err != nil:
			failures = append(failures, err.Error())
		}
	}

	for file, hits := range lines {
		covered, uncovered := coverage.Split(hits)
		run.Lines[file] = app.LineCoverage{Covered: covered, Uncovered: uncovered}
	}

	if len(failures) > 0 {
		unmeasured = append([]error{fmt.Errorf("%w: %s", ErrDotnetTest, strings.Join(failures, "; "))}, unmeasured...)
	}

	return run, errors.Join(unmeasured...)
}

// testRun is one dotnet test: a test project and the tests it runs, all of
// the project's when whole.
type testRun struct {
	project *project
	tests   []testMethod
	whole   bool
}

// planRuns turns requests into one run per test project, in project order.
func planRuns(projects *projectSet, tests []testMethod, requests []app.TestRequest) (result []testRun) {
	byProject := map[*project][]testMethod{}
	chosen := map[*project]map[string]bool{}
	for _, test := range tests {
		byProject[test.state.project] = append(byProject[test.state.project], test)
	}

	for _, request := range requests {
		for _, test := range tests {
			if test.module != request.Module {
				continue
			}

			wanted := len(request.Names) == 0
			for _, name := range request.Names {
				top, _, _ := strings.Cut(name, "/")
				wanted = wanted || top == test.name
			}

			if wanted {
				if chosen[test.state.project] == nil {
					chosen[test.state.project] = map[string]bool{}
				}

				chosen[test.state.project][test.full] = true
			}
		}
	}

	for _, each := range projects.sorted() {
		if len(chosen[each]) == 0 {
			continue
		}

		run := testRun{project: each, whole: len(chosen[each]) == len(byProject[each])}
		for _, test := range byProject[each] {
			if chosen[each][test.full] {
				run.tests = append(run.tests, test)
			}
		}

		result = append(result, run)
	}

	return result
}

// filter writes the dotnet test filter that selects a run's tests, or
// nothing when it runs its project whole.
func (this testRun) filter() string {
	if this.whole {
		return ""
	}

	var terms []string
	for _, test := range this.tests {
		escaped := test.filter
		for _, special := range []string{`\`, "(", ")", "&", "|", "=", "!", "~"} {
			escaped = strings.ReplaceAll(escaped, special, `\`+special)
		}

		terms = append(terms, "FullyQualifiedName="+escaped)
	}

	return strings.Join(terms, "|")
}

// invoke runs one test project instrumented, and plainly when its
// instrumented build fails, reporting each test's outcome and adding what
// it covered to lines and run.
func (this *TestSuite) invoke(ctx context.Context, base string, read extraction, each testRun, report func(app.TestOutcome), lines map[string]map[int]bool, run *app.RunCoverage) error {
	cover, coverErr := instrumentRun(base, read, each)
	if cover != nil {
		defer func() { _ = os.RemoveAll(cover.dir) }()
		out := filepath.Join(cover.dir, "records")
		if err := os.MkdirAll(out, 0o755); err != nil {
			return err
		}

		results, output, err := this.dotnetTest(ctx, base, each, []string{"-p:CustomAfterMicrosoftCommonTargets=" + cover.targets}, "instrumented", []string{"TREATY_COVER_DIR=" + out})
		if err != nil {
			return err
		}

		if results != nil {
			settle(each, results, "", report)
			cover.read(out, lines, run)
			return nil
		}

		coverErr = fmt.Errorf("the instrumented build failed:\n%s", buildErrors(output))
	}

	results, output, err := this.dotnetTest(ctx, base, each, nil, "plain", nil)
	switch {
	case err != nil:
		return err
	case results == nil && ctx.Err() == nil:
		settle(each, nil, strings.TrimSpace(output), report)
		return nil
	}

	settle(each, results, "", report)
	if coverErr != nil && ctx.Err() == nil {
		return fmt.Errorf("%w: %s: %w", ErrNotInstrumented, each.project.path, coverErr)
	}

	return nil
}

// buildErrors keeps the error lines of a build's output, once each, or the
// whole output when it has none.
func buildErrors(output string) string {
	var kept []string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, ": error ") && !slices.Contains(kept, line) {
			kept = append(kept, line)
		}
	}

	if len(kept) == 0 {
		return strings.TrimSpace(output)
	}

	return strings.Join(kept, "\n")
}

// dotnetTest runs dotnet test on a run's project with extra arguments and
// environment, building into a cache directory of the given flavor.
//
// Returns:
//   - results: each test's outcome, or nil when the run wrote none, as
//     when the build failed.
//   - output: what dotnet test printed, cut at maxOutput.
//   - err: it could not start.
func (this *TestSuite) dotnetTest(ctx context.Context, base string, each testRun, extra []string, flavor string, env []string) (results map[string]trxOutcome, output string, err error) {
	resultsDir, err := os.MkdirTemp("", "treaty-dotnet-*")
	if err != nil {
		return nil, "", err
	}

	defer func() { _ = os.RemoveAll(resultsDir) }()
	sum := sha256.Sum256([]byte(base))
	artifacts := filepath.Join(this.cache, hex.EncodeToString(sum[:])[:12], "dotnet", flavor)
	args := []string{"test", filepath.Join(base, filepath.FromSlash(each.project.path)), "--nologo",
		"--logger", "trx;LogFileName=" + resultsFile, "--results-directory", resultsDir, "--artifacts-path", artifacts}
	if filter := each.filter(); filter != "" {
		args = append(args, "--filter", filter)
	}

	command := exec.CommandContext(ctx, this.command, append(args, extra...)...)
	command.Dir = base
	command.Env = append(append(os.Environ(), "DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1"), env...)
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = stopGrace
	var printed capped
	command.Stdout, command.Stderr = &printed, &printed
	if err := command.Start(); err != nil {
		return nil, "", err
	}

	_ = command.Wait()
	names, _ := filepath.Glob(filepath.Join(resultsDir, "*.trx"))
	if len(names) == 0 {
		return nil, printed.String(), nil
	}

	results = map[string]trxOutcome{}
	for _, name := range names {
		if data, err := os.ReadFile(name); err == nil {
			readTRX(data, results)
		}
	}

	return results, printed.String(), nil
}

// capped keeps the first maxOutput bytes written to it.
type capped struct {
	bytes.Buffer
}

// Write keeps what fits and claims to have taken all of it.
func (this *capped) Write(data []byte) (int, error) {
	if room := maxOutput - this.Len(); room > 0 {
		this.Buffer.Write(data[:min(room, len(data))])
	}

	return len(data), nil
}

// trxOutcome is what a TRX file says of one test, with the rows of a
// theory or test case folded together.
type trxOutcome struct {
	status  string
	elapsed float64
	output  []string
}

// readTRX adds the outcomes a TRX file records to results, by the fully
// qualified name of each test method.
func readTRX(data []byte, results map[string]trxOutcome) {
	var parsed struct {
		Results []struct {
			TestID   string `xml:"testId,attr"`
			TestName string `xml:"testName,attr"`
			Outcome  string `xml:"outcome,attr"`
			Duration string `xml:"duration,attr"`
			StdOut   string `xml:"Output>StdOut"`
			Message  string `xml:"Output>ErrorInfo>Message"`
			Stack    string `xml:"Output>ErrorInfo>StackTrace"`
		} `xml:"Results>UnitTestResult"`
		Definitions []struct {
			ID     string `xml:"id,attr"`
			Method struct {
				Class string `xml:"className,attr"`
				Name  string `xml:"name,attr"`
			} `xml:"TestMethod"`
		} `xml:"TestDefinitions>UnitTest"`
	}

	if xml.Unmarshal(data, &parsed) != nil {
		return
	}

	names := map[string]string{}
	for _, each := range parsed.Definitions {
		method, _, _ := strings.Cut(each.Method.Name, "(")
		if at := strings.LastIndex(method, "."); at >= 0 {
			method = method[at+1:]
		}

		names[each.ID] = strings.ReplaceAll(each.Method.Class, "+", ".") + "." + method
	}

	for _, each := range parsed.Results {
		full := names[each.TestID]
		if full == "" {
			continue
		}

		status := app.TestFailed
		switch each.Outcome {
		case "Passed":
			status = app.TestPassed
		case "NotExecuted", "Inconclusive", "Skipped":
			status = app.TestSkipped
		}

		outcome := results[full]
		switch {
		case outcome.status == "" || outcome.status == app.TestSkipped:
			outcome.status = status
		case status == app.TestFailed:
			outcome.status = app.TestFailed
		}

		outcome.elapsed += duration(each.Duration)
		if text := strings.TrimSpace(strings.Join([]string{each.Message, each.Stack, each.StdOut}, "\n")); text != "" {
			outcome.output = append(outcome.output, each.TestName+"\n"+text)
		}

		results[full] = outcome
	}
}

// duration reads a TRX duration such as 00:00:01.25 in seconds.
func duration(text string) float64 {
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return 0
	}

	hours, _ := strconv.ParseFloat(parts[0], 64)
	minutes, _ := strconv.ParseFloat(parts[1], 64)
	seconds, _ := strconv.ParseFloat(parts[2], 64)
	return hours*3600 + minutes*60 + seconds
}

// settle reports each test of a run as the results have it. With no
// results, every module of the run fails with the build's output.
func settle(each testRun, results map[string]trxOutcome, failure string, report func(app.TestOutcome)) {
	if results == nil {
		var modules []string
		for _, test := range each.tests {
			if !slices.Contains(modules, test.module) {
				modules = append(modules, test.module)
				report(app.TestOutcome{Module: test.module, Status: app.TestFailed, Output: failure})
			}
		}

		return
	}

	for _, test := range each.tests {
		outcome, ok := results[test.full]
		if !ok {
			continue
		}

		output := strings.Join(outcome.output, "\n\n")
		if len(output) > maxOutput {
			output = output[:maxOutput]
		}

		report(app.TestOutcome{Module: test.module, Name: test.name, Status: outcome.status, Elapsed: outcome.elapsed, Output: output})
	}
}

// instrumented is one run's instrumentation: the directory holding its
// files, the MSBuild targets that swap them in, and the instrumented files
// with their probes, by the file index records name.
type instrumented struct {
	dir     string
	targets string
	files   []string
	probes  [][]rules.Probe
}

// read takes what the run's tests recorded in a directory into lines and
// run.
func (this *instrumented) read(out string, lines map[string]map[int]bool, run *app.RunCoverage) {
	names, _ := filepath.Glob(filepath.Join(out, "*.jsonl"))
	var records []coverage.Record
	for _, name := range names {
		if data, err := os.ReadFile(name); err == nil {
			records = append(records, coverage.ParseRecords(data)...)
		}
	}

	include := func(string) bool { return true }
	coverage.Collect(records, this.files, this.probes, include, coverage.Run{Probes: run.Probes, Hits: run.Hits, Shared: run.Shared, Lines: lines})
}

// instrumentRun instruments a run's test project and every project it
// references into a temporary directory, and writes the MSBuild targets
// that compile them in place of the originals, each project with its own
// runtime class.
//
// Returns:
//   - result: the run's instrumentation, or nil when it cannot be made.
//   - err: a file could not be read or written.
func instrumentRun(base string, read extraction, each testRun) (result *instrumented, err error) {
	dir, err := os.MkdirTemp("", "treaty-instrument-*")
	if err != nil {
		return nil, err
	}

	result = &instrumented{dir: dir, targets: filepath.Join(dir, "treaty.targets")}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
			result = nil
		}
	}()

	hooks := map[string]map[string]testHook{}
	for _, test := range each.tests {
		if hooks[test.state.path] == nil {
			hooks[test.state.path] = map[string]testHook{}
		}

		hooks[test.state.path][test.name] = testHook{module: test.module, name: test.name}
	}

	closure := read.projects.closure(each.project)
	var projects []*project
	for _, candidate := range read.projects.sorted() {
		if closure[candidate] {
			projects = append(projects, candidate)
		}
	}

	var targets strings.Builder
	targets.WriteString("<Project>\n")
	for index, current := range projects {
		class := "Runtime" + strconv.Itoa(index)
		runtime := "global::TreatyCover." + class
		var replaced [][2]string
		var files, sizes []string
		local := 0
		for _, state := range read.states {
			if state.project != current {
				continue
			}

			original := filepath.Join(base, filepath.FromSlash(state.path))
			src, err := os.ReadFile(original)
			if err != nil {
				return nil, err
			}

			var out []byte
			switch {
			case current.test && hooks[state.path] != nil:
				if out, err = instrumentTests(src, original, runtime, hooks[state.path]); err != nil {
					continue
				}
			case !current.test:
				var probes []rules.Probe
				if out, probes, err = instrument(src, original, local, runtime, constantsFor(read.graph, state.path)); err != nil {
					continue
				}

				files, sizes = append(files, strconv.Itoa(len(result.files))), append(sizes, strconv.Itoa(len(probes)))
				result.files, result.probes = append(result.files, state.path), append(result.probes, probes)
				local++
			default:
				continue
			}

			target := filepath.Join(dir, strconv.Itoa(len(replaced))+"-"+strconv.Itoa(index)+".cs")
			if err := os.WriteFile(target, out, 0o644); err != nil {
				return nil, err
			}

			replaced = append(replaced, [2]string{original, target})
		}

		runtimeFile := filepath.Join(dir, class+".cs")
		if err := os.WriteFile(runtimeFile, fmt.Appendf(nil, coverRuntime, class, strings.Join(files, ", "), strings.Join(sizes, ", ")), 0o644); err != nil {
			return nil, err
		}

		fmt.Fprintf(&targets, "  <Target Name=\"TreatyCover%d\" BeforeTargets=\"CoreCompile\" Condition=\"'$(MSBuildProjectFullPath)' == '%s'\">\n    <ItemGroup>\n", index, msbuildPath(filepath.Join(base, filepath.FromSlash(current.path))))
		for _, pair := range replaced {
			fmt.Fprintf(&targets, "      <Compile Remove=\"@(Compile)\" Condition=\"'%%(FullPath)' == '%s'\" />\n      <Compile Include=\"%s\" />\n", msbuildPath(pair[0]), msbuildPath(pair[1]))
		}

		fmt.Fprintf(&targets, "      <Compile Include=\"%s\" />\n    </ItemGroup>\n  </Target>\n", msbuildPath(runtimeFile))
	}

	targets.WriteString("</Project>\n")
	return result, os.WriteFile(result.targets, []byte(targets.String()), 0o644)
}

// msbuildPath escapes a path for an MSBuild attribute: the characters MSBuild
// gives meaning, then XML's.
func msbuildPath(text string) string {
	for _, special := range []string{"%", "$", "@", ";", "'"} {
		text = strings.ReplaceAll(text, special, fmt.Sprintf("%%%02X", special[0]))
	}

	var escaped bytes.Buffer
	_ = xml.EscapeText(&escaped, []byte(text))
	return escaped.String()
}

// constantsFor maps how a file may name each constant of an ordered type
// to its symbol id: Type.Name anywhere, and Name alone in the file that
// declares it.
func constantsFor(g *graph.Graph, file string) map[string]string {
	result := map[string]string{}
	for _, symbol := range g.Symbols {
		if symbol.Kind != graph.KindValue || symbol.Parent == "" || !orderedConstant(symbol.Signature) {
			continue
		}

		parts := strings.Split(symbol.Name, ".")
		result[strings.Join(parts[max(0, len(parts)-2):], ".")] = symbol.ID
		if symbol.File == file {
			result[parts[len(parts)-1]] = symbol.ID
		}
	}

	return result
}

// orderedConstant reports whether a value's signature declares a constant
// of a numeric or char type, which a boundary probe can compare with.
func orderedConstant(signature string) bool {
	fields := strings.Fields(signature)
	at := slices.Index(fields, "const")
	return at >= 0 && at+1 < len(fields) && orderedTypes[fields[at+1]]
}
