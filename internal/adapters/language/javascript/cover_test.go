package javascript

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/smarty/treaty/internal/app"
	"github.com/smarty/treaty/internal/rules"
)

// textTree is a TypeScript package with an exported constant, a condition
// with three operands, and node:test tests of it, one of them taking
// values.
var textTree = map[string]string{
	"package.json": `{"name": "text", "type": "module"}`,
	"src/text.ts": `export const MAX_LENGTH = 4

export function truncate(value: string): string {
  if (value.length > MAX_LENGTH) {
    return value.slice(0, MAX_LENGTH)
  }

  return value
}

export function kind(value: string | null, loud: boolean): string {
  if (value === null || value === "" || loud) {
    return "special"
  }

  return "plain"
}

export function helper(): number {
  return 1
}
`,
	"src/text.test.ts": `import { describe, it, test } from 'node:test'
import assert from 'node:assert'
import { MAX_LENGTH, kind, truncate } from './text.ts'

test('truncate', () => {
  for (const value of ['abc', 'abcd', 'abcde']) {
    assert.ok(truncate(value).length <= MAX_LENGTH)
  }
})

describe('kind', () => {
  it('is special when empty', () => {
    assert.equal(kind('', false), 'special')
  })

  for (const value of ['', 'x/y']) {
    it(` + "`is special for ${value}`" + `, () => {
      assert.equal(kind(value, false), 'special')
    })
  }
})
`,
}

// writeFiles writes a tree into a temporary directory.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return root
}

// requireNode skips a test when Node is missing, or too old to run
// TypeScript or hook require.
func requireNode(t *testing.T) {
	t.Helper()
	if exec.Command("node", "-e", "process.exit(require('node:module').registerHooks && process.features.typescript ? 0 : 1)").Run() != nil {
		t.Skip("node 22.18 or later is not installed")
	}
}

// instrumentedBody rewrites a function body for a test, checking every edit
// stayed on its line.
func instrumentedBody(t *testing.T, body string, typed bool) string {
	t.Helper()
	src := "function f(x, s) {\n" + body + "\n}\n"
	out, _ := instrument([]byte(src), typed, !typed, 0, map[string]string{"LIMIT": "ts:.:LIMIT", "c.LIMIT": "ts:.:LIMIT"})
	if strings.Count(string(out), "\n") != strings.Count(src, "\n") {
		t.Errorf("every edit stays on its line:\n%s", out)
	}

	return string(out)
}

func TestInstrumentCountsBlocksDecisionsAndBoundaries(t *testing.T) {
	for name, each := range map[string]struct {
		body, want string
		typed      bool
	}{
		"a statement counts its block": {
			body: "  x += 1",
			want: "  __tc__().H(0); x += 1",
		},
		"an empty function counts inside its braces": {
			body: "",
			want: "function f(x, s) { __tc__().H(0); ",
		},
		"a directive stays first": {
			body: "  'use strict'\n  return x",
			want: "  'use strict'\n  __tc__().H(0); return x",
		},
		"a condition counts its outcomes and its operands'": {
			body: "  if (x > 1 && s) return 1",
			want: "if (__tc__().D(0, (__tc__().D(2, (x > 1)) && __tc__().D(4, (s))))) { __tc__().H(6); return 1 }",
		},
		"the statement after a compound one starts a block": {
			body: "  while (x) x--\n  return s",
			want: "  __tc__().H(4); return s",
		},
		"a comparison with a constant is a boundary": {
			body: "  if (x >= LIMIT) {}",
			want: "if (__tc__().D(0, (__tc__().V(2, (x), LIMIT) >= LIMIT))) { __tc__().H(5); }",
		},
		"a constant of an imported module is a boundary": {
			body: "  if (c.LIMIT === x) {}",
			want: "if (__tc__().D(0, (c.LIMIT === __tc__().V(2, (x), c.LIMIT)))) {",
		},
		"a for loop counts its condition": {
			body: "  for (let i = 0; i < x; i++) s()",
			want: "for (let i = 0; __tc__().D(0, (i < x)); i++) { __tc__().H(2); s() }",
		},
		"a conditional expression is one operand": {
			body: "  if (x ? s : x && s) {}",
			want: "if (__tc__().D(0, (x ? s : x && s))) {",
		},
		"an arrow function's expression body counts through I": {
			body: "  return s.map((v) => v * 2)",
			want: "s.map((v) => __tc__().I((v * 2), 0))",
		},
		"an else if is part of its if": {
			body: "  if (x) {} else if (s) {} else {}",
			want: "else if (__tc__().D(",
		},
		"a case's statements count": {
			body: "  switch (x) {\n  case 1:\n    return s\n  default:\n  }",
			want: "  case 1:\n    __tc__().H(0); return s",
		},
		"types stay types": {
			body:  "  const g: (a: number) => { b: number } = (a) => ({ b: a })\n  return g as unknown as { h: () => void }",
			want:  "const g: (a: number) => { b: number } = (a) => __tc__().I((({ b: a })), 0)\n  return g as unknown as { h: () => void }",
			typed: true,
		},
		"an object's methods count": {
			body: "  return { m() { return 1 }, get n() { return 2 } }",
			want: "{ m() { __tc__().H(0); return 1 }, get n() { __tc__().H(1); return 2 } }",
		},
		"JSX is one value": {
			body: "  return <div onClick={() => x()}>{s}</div>",
			want: "<div onClick={() => __tc__().I((x()), 0)}>{s}</div>",
		},
	} {
		got := instrumentedBody(t, each.body, each.typed)
		if !strings.Contains(got, each.want) {
			t.Errorf("%s: want %q in:\n%s", name, each.want, got)
		}
	}
}

func TestInstrumentStartsWithItsCounter(t *testing.T) {
	out, probes := instrument([]byte("\"use client\"\nexport const f = () => 1\n"), true, true, 7, nil)
	if !strings.HasPrefix(string(out), "\"use client\"\nvar __tc__v: any; function __tc__(): any {") || !strings.Contains(string(out), "globalThis.__treatyCover(7, 1)") || len(probes) != 1 {
		t.Errorf("the counter comes after the directives, naming the file and its probes:\n%s", out)
	}

	if out, probes := instrument([]byte("export const x = 1\n"), false, true, 0, nil); string(out) != "export const x = 1\n" || probes != nil {
		t.Errorf("a file with no function is left as it is:\n%s", out)
	}
}

func TestDiscoverFindsTestsAndWhatTheyUse(t *testing.T) {
	root := writeFiles(t, textTree)
	g, err := NewExtractor().Extract(root)
	if err != nil {
		t.Fatal(err)
	}

	cases, err := NewTestSuite(LanguageTypeScript).Discover(root, g)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string][]string{}
	for _, each := range cases {
		got[each.Module+"#"+each.Name] = each.Targets
	}

	want := map[string][]string{
		"ts:src#text.test > truncate":                       {"ts:src:MAX_LENGTH", "ts:src:truncate"},
		"ts:src#text.test > kind > is special when empty":   {"ts:src:kind"},
		"ts:src#text.test > kind > is special for ${value}": {"ts:src:kind"},
	}

	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("tests and their targets:\n%v\nwant\n%v", got, want)
	}

	if cases, _ := NewTestSuite(LanguageJavaScript).Discover(root, g); len(cases) != 0 {
		t.Errorf("the js suite finds only js modules' tests: %v", cases)
	}
}

func TestRunMeasuresReachDecisionsAndBoundaries(t *testing.T) {
	requireNode(t)
	root := writeFiles(t, textTree)
	g, err := NewExtractor().Extract(root)
	if err != nil {
		t.Fatal(err)
	}

	suite := NewTestSuite(LanguageTypeScript)
	cases, err := suite.Discover(root, g)
	if err != nil {
		t.Fatal(err)
	}

	var tests []rules.TestUse
	for _, each := range cases {
		tests = append(tests, rules.TestUse{ID: each.Module + "#" + each.Name, Kind: each.Kind, Targets: each.Targets})
	}

	outcomes := map[string]string{}
	run, err := suite.Run(context.Background(), root, []app.TestRequest{{Module: "ts:src"}}, func(outcome app.TestOutcome) { outcomes[outcome.Name] = outcome.Status })
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"text.test > truncate":                                          "pass",
		"text.test > kind > is special when empty":                      "pass",
		"text.test > kind > is special for ${value}":                    "fail",
		"text.test > kind > is special for ${value}/is special for ":    "pass",
		"text.test > kind > is special for ${value}/is special for x∕y": "fail",
	}

	if !maps.Equal(outcomes, want) {
		t.Errorf("a test that takes values has its cases as subtests, and fails when one does: %v", outcomes)
	}

	modules, contracts := rules.Exercise(g, tests, run.Probes, run.Hits, run.Shared)
	check := func(what string, got rules.Exercised, want [6]int) {
		t.Helper()
		if values := [6]int{got.Blocks, got.BlocksRun, got.Outcomes, got.OutcomesRun, got.Boundaries, got.BoundariesSeen}; values != want {
			t.Errorf("%s: blocks, run, outcomes, run, boundaries, seen = %v, want %v", what, values, want)
		}
	}

	check("truncate saw 3, 4 and 5 against MAX_LENGTH 4", contracts["ts:src:truncate"], [6]int{3, 3, 2, 2, 1, 1})
	check("kind never saw null, and short-circuiting saw loud only false", contracts["ts:src:kind"], [6]int{3, 3, 8, 6, 0, 0})
	check("the module counts helper, which nothing ran", modules["ts:src"], [6]int{7, 6, 10, 8, 1, 1})
	if lines := run.Lines["src/text.ts"]; !slices.Equal(lines.Uncovered, []int{20}) {
		t.Errorf("only helper's line went unrun: %+v", lines)
	}
}

func TestRunNamesWhatDoesNotLoad(t *testing.T) {
	requireNode(t)
	files := maps.Clone(textTree)
	files["src/broken.test.ts"] = "import { missing } from './nowhere.ts'\nimport { test } from 'node:test'\n\ntest('never', () => { missing() })\n"
	root := writeFiles(t, files)
	var module app.TestOutcome
	if _, err := NewTestSuite(LanguageTypeScript).Run(context.Background(), root, []app.TestRequest{{Module: "ts:src", Names: []string{"broken.test > never"}}}, func(outcome app.TestOutcome) {
		if outcome.Name == "" {
			module = outcome
		}
	}); err != nil {
		t.Fatal(err)
	}

	if module.Module != "ts:src" || module.Status != app.TestFailed || !strings.Contains(module.Output, "nowhere") {
		t.Errorf("a test file that does not load fails its module, saying why: %+v", module)
	}
}

// runnerTree is textTree with its tests written for Vitest or Jest, their
// cases from test.each, and the runner's packages linked in from the
// node_modules an environment variable names, or else the test is skipped.
func runnerTree(t *testing.T, variable string, files map[string]string) string {
	t.Helper()
	modules := os.Getenv(variable)
	if modules == "" {
		t.Skipf("set %s to a node_modules directory that has the runner installed", variable)
	}

	requireNode(t)
	tree := maps.Clone(textTree)
	delete(tree, "src/text.test.ts")
	maps.Copy(tree, files)
	root := writeFiles(t, tree)
	if err := os.Symlink(modules, filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}

	return root
}

// runnerTests are textTree's tests with test.each, for Vitest's or Jest's
// imports.
func runnerTests(imports string) string {
	return imports + `import { MAX_LENGTH, kind, truncate } from './text'

test('truncate', () => {
  for (const value of ['abc', 'abcd', 'abcde']) {
    expect(truncate(value).length).toBeLessThanOrEqual(MAX_LENGTH)
  }
})

describe('kind', () => {
  it('is special when empty', () => {
    expect(kind('', false)).toBe('special')
  })

  it.each(['', 'x/y'])('is special for %s', (value) => {
    expect(kind(value, false)).toBe('special')
  })
})
`
}

// checkRunner runs a runner's tree and checks its outcomes and measures.
func checkRunner(t *testing.T, root string) {
	t.Helper()
	g, err := NewExtractor().Extract(root)
	if err != nil {
		t.Fatal(err)
	}

	suite := NewTestSuite(LanguageTypeScript)
	cases, err := suite.Discover(root, g)
	if err != nil {
		t.Fatal(err)
	}

	var tests []rules.TestUse
	for _, each := range cases {
		tests = append(tests, rules.TestUse{ID: each.Module + "#" + each.Name, Kind: each.Kind, Targets: each.Targets})
	}

	outcomes := map[string]string{}
	run, err := suite.Run(context.Background(), root, []app.TestRequest{{Module: "ts:src"}}, func(outcome app.TestOutcome) { outcomes[outcome.Name] = outcome.Status })
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"text.test > truncate":                                    "pass",
		"text.test > kind > is special when empty":                "pass",
		"text.test > kind > is special for %s":                    "fail",
		"text.test > kind > is special for %s/is special for ":    "pass",
		"text.test > kind > is special for %s/is special for x∕y": "fail",
	}

	if !maps.Equal(outcomes, want) {
		t.Errorf("test.each's cases are subtests, and the test fails when one does: %v", outcomes)
	}

	_, contracts := rules.Exercise(g, tests, run.Probes, run.Hits, run.Shared)
	if got := contracts["ts:src:truncate"]; [6]int{got.Blocks, got.BlocksRun, got.Outcomes, got.OutcomesRun, got.Boundaries, got.BoundariesSeen} != [6]int{3, 3, 2, 2, 1, 1} {
		t.Errorf("truncate's measures: %+v", got)
	}

	if got := contracts["ts:src:kind"]; [6]int{got.Blocks, got.BlocksRun, got.Outcomes, got.OutcomesRun} != [6]int{3, 3, 8, 6} {
		t.Errorf("kind's measures: %+v", got)
	}

	outcomes = map[string]string{}
	if _, err := suite.Run(context.Background(), root, []app.TestRequest{{Module: "ts:src", Names: []string{"text.test > kind > is special when empty"}}}, func(outcome app.TestOutcome) { outcomes[outcome.Name] = outcome.Status }); err != nil {
		t.Fatal(err)
	}

	if outcomes["text.test > kind > is special when empty"] != "pass" || outcomes["text.test > truncate"] == "pass" {
		t.Errorf("a named test runs alone: %v", outcomes)
	}
}

func TestRunWithVitest(t *testing.T) {
	root := runnerTree(t, "TREATY_VITEST_MODULES", map[string]string{
		"package.json":     `{"name": "text", "type": "module", "devDependencies": {"vitest": "*"}}`,
		"vitest.config.ts": "import { defineConfig } from 'vitest/config'\nexport default defineConfig({ test: { include: ['src/**/*.test.ts'] } })\n",
		"src/text.test.ts": runnerTests("import { describe, it, test, expect } from 'vitest'\n"),
	})

	checkRunner(t, root)
}

func TestRunWithJest(t *testing.T) {
	root := runnerTree(t, "TREATY_JEST_MODULES", map[string]string{
		"package.json":     `{"name": "text", "devDependencies": {"jest": "*", "ts-jest": "*"}}`,
		"jest.config.js":   "module.exports = { preset: 'ts-jest', testEnvironment: 'node' }\n",
		"tsconfig.json":    `{"compilerOptions": {"types": ["jest"], "esModuleInterop": true, "strict": true}}`,
		"src/text.test.ts": runnerTests(""),
	})

	checkRunner(t, root)
}

func TestRunWithVitestProjects(t *testing.T) {
	root := runnerTree(t, "TREATY_VITEST_MODULES", map[string]string{
		"package.json":     `{"name": "text", "type": "module", "devDependencies": {"vitest": "*"}}`,
		"vitest.config.ts": "import { defineConfig } from 'vitest/config'\nexport default defineConfig({ test: { projects: [{ test: { name: 'unit', include: ['src/**/*.test.ts'] } }] } })\n",
		"src/text.test.ts": runnerTests("import { describe, it, test, expect } from 'vitest'\n"),
	})

	checkRunner(t, root)
}

func TestNamerReadsWhatRunnersCallATest(t *testing.T) {
	state := &fileState{sourceFile: &sourceFile{}, path: "src/text.test.ts", module: "ts:src"}
	tests := []testCall{
		{state: state, titles: []string{"kind", "is empty"}, template: -1},
		{state: state, titles: []string{"kind", "is %s"}, template: 1},
	}

	for index := range tests {
		tests[index].pattern = titlePattern(tests[index].titles, tests[index].template, "\x00")
		tests[index].spaced = titlePattern(tests[index].titles, tests[index].template, " ")
	}

	names := newNamer("/repo", tests, []*fileState{state})
	for _, each := range []struct {
		titles    []string
		name, sub string
		known     bool
	}{
		{[]string{"kind", "is empty"}, "text.test > kind > is empty", "", true},
		{[]string{"kind is empty"}, "text.test > kind > is empty", "", true},
		{[]string{"kind", "is a/b"}, "text.test > kind > is %s", "is a∕b", true},
		{[]string{"kind is a/b"}, "text.test > kind > is %s", "is a∕b", true},
		{[]string{"other"}, "text.test > other", "", false},
	} {
		name, sub, known := names.name("/repo/src/text.test.ts", each.titles)
		if name != each.name || sub != each.sub || known != each.known {
			t.Errorf("%q: got %q, %q, %v", each.titles, name, sub, known)
		}
	}
}
