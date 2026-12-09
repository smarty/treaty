package golang

import (
	"context"
	"errors"
	"fmt"
	goparser "go/parser"
	gotoken "go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smarty/treaty/internal/app"
	"github.com/smarty/treaty/internal/rules"
)

func TestRunMeasuresReachDecisionsAndBoundaries(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"text/text.go": `package text

const MaxLength = 4

// Truncate cuts a value to MaxLength.
func Truncate(value string) string {
	if len(value) > MaxLength {
		return value[:MaxLength]
	}

	return value
}

// Kind names a value.
func Kind(value string, loud bool) string {
	if value == "" || loud {
		return "special"
	}

	return "plain"
}

func helper() int { return 1 }
`,
		"text/text_test.go": `package text

import "testing"

func TestTruncate(t *testing.T) {
	for _, value := range []string{"abc", "abcd", "abcde"} {
		if len(Truncate(value)) > MaxLength {
			t.Fatal(value)
		}
	}
}

func TestKind(t *testing.T) {
	if Kind("", false) != "special" {
		t.Fatal("kind")
	}
}

func TestParallelA(t *testing.T) {
	t.Parallel()
	_ = helper()
}

func TestParallelB(t *testing.T) {
	t.Parallel()
	_ = helper()
}
`,
	})

	g, err := NewExtractor().Extract(root)
	if err != nil {
		t.Fatal(err)
	}

	cases, err := NewTestSuite().Discover(root, g)
	if err != nil {
		t.Fatal(err)
	}

	var tests []rules.TestUse
	for _, each := range cases {
		tests = append(tests, rules.TestUse{ID: each.Module + "#" + each.Name, Kind: each.Kind, Targets: each.Targets})
	}

	coverage, err := NewTestSuite().Run(context.Background(), root, []app.TestRequest{{Module: "go:text"}}, func(app.TestOutcome) {})
	if err != nil {
		t.Fatal(err)
	}

	if !coverage.Shared["go:text#TestParallelA"] || !coverage.Shared["go:text#TestParallelB"] || coverage.Shared["go:text#TestTruncate"] {
		t.Errorf("only tests that ran alongside others are shared: %v", coverage.Shared)
	}

	modules, contracts := rules.Exercise(g, tests, coverage.Probes, coverage.Hits, coverage.Shared)
	check := func(what string, got rules.Exercised, want [6]int) {
		t.Helper()
		if values := [6]int{got.Blocks, got.BlocksRun, got.Outcomes, got.OutcomesRun, got.Boundaries, got.BoundariesSeen}; values != want {
			t.Errorf("%s: blocks, run, outcomes, run, boundaries, seen = %v, want %v", what, values, want)
		}
	}

	check("Truncate saw 3, 4 and 5 against MaxLength 4", contracts["go:text:Truncate"], [6]int{3, 3, 2, 2, 1, 1})
	check("Kind never saw the condition false, and short-circuiting skipped loud", contracts["go:text:Kind"], [6]int{3, 2, 6, 2, 0, 0})
	check("the module counts only tests that use its contracts", modules["go:text"], [6]int{7, 5, 8, 4, 1, 1})

	code := rules.UnderTest(g, tests, []string{"go:text#TestKind"}, coverage.Probes, coverage.Hits)
	if len(code.Files) != 1 || code.Files[0].File != "text/text.go" || len(code.Ran) != 1 {
		t.Fatalf("TestKind ran one file: %+v", code)
	}

	file := code.Files[0]
	if len(file.Ranges) != 1 || file.Ranges[0] != [2]int{15, 21} {
		t.Errorf("only Kind is shown, the code TestKind reached and uses: %v", file.Ranges)
	}

	lines := map[int]rules.LineUnderTest{}
	for _, line := range file.Lines {
		lines[line.Line] = line
	}

	condition := lines[16]
	if len(condition.Probes) != 7 || condition.Reached != 3 {
		t.Errorf("the condition's line holds its block, both outcomes and both operands' outcomes, and TestKind reached the block, true and the first operand's true: %d of %d", condition.Reached, len(condition.Probes))
	}

	for _, probe := range condition.Probes {
		if probe.Kind != rules.ProbeBlock && probe.Column == 0 {
			t.Errorf("a condition's probes span their expression: %+v", probe)
		}

		if probe.Operand && probe.Kind == rules.ProbeTrue && probe.Column == 5 && (probe.EndColumn != 16 || len(probe.Tests) != 1) {
			t.Errorf("value == \"\" spans columns 5 to 16 and TestKind reached its true: %+v", probe)
		}
	}

	if lines[17].Reached != 1 || lines[20].Reached != 0 || len(lines[20].Probes) != 1 {
		t.Errorf("the special return ran and the plain one did not: %+v, %+v", lines[17], lines[20])
	}
}

func TestInstrumentSkipsCompositeLiteralTypesInHeaders(t *testing.T) {
	for name, header := range map[string]string{
		"a slice of an unnamed struct":      "for _, each := range []struct{ a, b int }{{1, 2}, {3, 4}} {",
		"a map to an unnamed struct":        "for key := range map[string]struct{}{\"a\": {}} {",
		"a slice of an empty interface":     "for _, each := range []interface{}{1, \"a\"} {",
		"a slice of an interface":           "for _, each := range []interface{ String() string }{} {",
		"a struct with a field of its own":  "for _, each := range []struct{ inner struct{ a int } }{{}} {",
		"a struct in a switch":              "switch len([]struct{ a int }{{1}}) {\n\tcase 1:",
		"a struct in an if":                 "if each := []struct{ a int }{{1}}; len(each) > 0 {",
		"a slice of a named type":           "for _, each := range []int{1, 2} {",
		"a slice of functions":              "for _, each := range []func() int{func() int { return 1 }} {",
		"a slice of functions with results": "for _, each := range []func(int) (int, error){nil} {",
		"a map to functions":                "for _, each := range map[string]func(){\"a\": nil} {",
		"a slice of channels":               "for _, each := range []chan int{nil} {",
		"a slice of slices":                 "for _, each := range [][]int{{1}} {",
		"a slice of pointers":               "for _, each := range []*int{nil} {",
		"a slice of a generic type":         "for _, each := range []List[int]{{}} {",
		"a slice of a qualified type":       "for _, each := range []strings.Builder{{}} {",
		"an unnamed struct":                 "for _, each := range struct{ a []int }{[]int{1}}.a {",
		"an indexed value":                  "for _, each := range lists[0] {",
	} {
		src := "package p\n\nfunc F() {\n\t" + header + "\n\t\t_ = 1\n\t}\n}\n"
		out, probes := instrument([]byte(src), 0, "example.com/m/treatycover", nil)
		if _, err := goparser.ParseFile(gotoken.NewFileSet(), "p.go", out, 0); err != nil {
			t.Errorf("%s: the instrumented file does not parse: %v\n%s", name, err, out)
			continue
		}

		before, _, _ := strings.Cut(string(out), "\n\t\t_ = 1")
		if !strings.HasSuffix(before, ");") || len(probes) < 2 {
			t.Errorf("%s: the block after the header is counted:\n%s", name, out)
		}
	}
}

func TestInvokeReportsWhyOnlyTheInstrumentedBuildFailed(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":            "module example.com/m\n\ngo 1.22\n",
		"text/text.go":      "package text\n\nfunc Upper(value string) string { return value }\n",
		"text/text_test.go": "package text\n\nimport \"testing\"\n\nfunc TestUpper(t *testing.T) {\n\tif Upper(\"a\") != \"a\" {\n\t\tt.Fatal(\"upper\")\n\t}\n}\n",
	})

	_, roots, err := goFiles(root, false)
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.go")
	overlay := filepath.Join(dir, "overlay.json")
	replace := fmt.Sprintf(`{"Replace": {%q: %q}}`, filepath.Join(resolved, "text", "text.go"), broken)
	if os.WriteFile(broken, []byte("package text\n\nfunc Upper(value string) string { return value\n"), 0o644) != nil || os.WriteFile(overlay, []byte(replace), 0o644) != nil {
		t.Fatal("could not write the overlay")
	}

	var outcomes []app.TestOutcome
	coverage := app.RunCoverage{Probes: map[string][]rules.Probe{}, Hits: map[string]map[string][]int{}, Shared: map[string]bool{}}
	lines := map[string]map[int]bool{}
	each := plan(roots, []app.TestRequest{{Module: "go:text"}})[0]
	err = NewTestSuite().invoke(context.Background(), root, roots, each, func(outcome app.TestOutcome) { outcomes = append(outcomes, outcome) }, lines, &instrumented{overlay: overlay, dir: dir, sources: map[string]string{broken: "text/text.go"}}, &coverage)
	if !errors.Is(err, ErrNotInstrumented) || !strings.Contains(err.Error(), "\ntext/text.go:4:1: syntax error") {
		t.Errorf("the error says the instrumented build failed, with its output: %v", err)
	}

	if last := outcomes[len(outcomes)-1]; last.Status != app.TestPassed || len(lines["text/text.go"]) == 0 {
		t.Errorf("the tests still ran plainly, measuring lines: %+v, %v", last, lines)
	}
}
