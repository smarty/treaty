package python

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

// textTree is a package with a module constant, a condition with two
// operands and one with three, and pytest tests of it.
var textTree = map[string]string{
	"pyproject.toml":   "[project]\nname = \"text\"\n",
	"text/__init__.py": "",
	"text/text.py": `"""Text helpers."""

MAX_LENGTH = 4


def truncate(value):
    """Truncate cuts a value to MAX_LENGTH."""
    if len(value) > MAX_LENGTH:
        return value[:MAX_LENGTH]

    return value


def kind(value, loud):
    if value is None or value == "" or loud:
        return "special"

    return "plain"


def helper():
    return 1
`,
	"tests/test_text.py": `import pytest

from text.text import MAX_LENGTH, kind, truncate


def test_truncate():
    for value in ["abc", "abcd", "abcde"]:
        assert len(truncate(value)) <= MAX_LENGTH


class TestKind:
    def test_empty(self):
        assert kind("", False) == "special"


@pytest.mark.parametrize("value", ["", "x/y"])
def test_cases(value):
    assert kind(value, False) == "special"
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

// requirePytest gives the Python to run tests with, TREATY_PYTHON or
// python3, and skips a test when pytest is not installed for it.
func requirePytest(t *testing.T) string {
	t.Helper()
	python := os.Getenv("TREATY_PYTHON")
	if python == "" {
		python = "python3"
	}

	if exec.Command(python, "-c", "import pytest").Run() != nil {
		t.Skipf("pytest is not installed for %s; set TREATY_PYTHON to a Python that has it", python)
	}

	return python
}

// instrumentedBody rewrites a function body for a test, checking every edit
// stayed on its line.
func instrumentedBody(t *testing.T, body string, constants map[string]string) string {
	t.Helper()
	src := "def f(x, s):\n" + body + "\n"
	out, _ := instrument([]byte(src), constants)
	if strings.Count(string(out), "\n") != strings.Count(src, "\n") {
		t.Errorf("every edit stays on its line:\n%s", out)
	}

	return string(out)
}

func TestInstrumentCountsThroughWhatPythonAllows(t *testing.T) {
	for name, each := range map[string]struct {
		body, want string
	}{
		"a simple statement counts its block": {
			body: "    x += 1",
			want: "    __tc__.H(0); x += 1",
		},
		"a docstring stays first": {
			body: "    \"\"\"Docs.\"\"\"\n    return x",
			want: "    \"\"\"Docs.\"\"\"; __tc__.H(0)\n",
		},
		"a block that starts with if counts through its condition": {
			body: "    if x > 1 and s:\n        return 1",
			want: "if __tc__.D(1, (__tc__.D(3, (x > 1)) and __tc__.D(5, (s))), 0):\n        __tc__.H(7); return 1",
		},
		"a block that starts with for counts through its iterable": {
			body: "    for each in s, x:\n        pass",
			want: "for each in __tc__.I((s, x), 0):",
		},
		"a block that starts with try counts at the try's first statement": {
			body: "    try:\n        x()\n    except E:\n        pass",
			want: "        __tc__.H(0, 1); x()",
		},
		"a block that starts with a def counts at the next statement": {
			body: "    def g():\n        return 1\n    return g",
			want: "    __tc__.H(1); return g",
		},
		"a while right after a word gets a space": {
			body: "    while(x):\n        x -= 1",
			want: "while __tc__.D(1, ((x)), 0):",
		},
		"a comparison with a constant is a boundary": {
			body: "    if x >= LIMIT:\n        return 1",
			want: "if __tc__.D(1, (__tc__.V(3, (x), LIMIT) >= LIMIT), 0):",
		},
		"a conditional expression is one operand": {
			body: "    if a and b if c else d:\n        pass",
			want: "if __tc__.D(1, (a and b if c else d), 0):",
		},
		"an f-string's field is not split": {
			body: "    if f\"{x and s}\":\n        pass",
			want: "if __tc__.D(1, (f\"{x and s}\"), 0):",
		},
	} {
		got := instrumentedBody(t, each.body, map[string]string{"LIMIT": "py:.:LIMIT"})
		if !strings.Contains(got, each.want) {
			t.Errorf("%s: want %q in:\n%s", name, each.want, got)
		}
	}
}

func TestDiscoverFindsTestsAndWhatTheyUse(t *testing.T) {
	root := writeFiles(t, textTree)
	g, err := NewExtractor().Extract(root)
	if err != nil {
		t.Fatal(err)
	}

	cases, err := NewTestSuite().Discover(root, g)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string][]string{}
	for _, each := range cases {
		got[each.Module+"#"+each.Name] = each.Targets
	}

	want := map[string][]string{
		"py:tests#test_text.test_truncate":       {"py:text:MAX_LENGTH", "py:text:truncate"},
		"py:tests#test_text.TestKind.test_empty": {"py:text:kind"},
		"py:tests#test_text.test_cases":          {"py:text:kind"},
	}

	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("tests and their targets:\n%v\nwant\n%v", got, want)
	}
}

func TestRunMeasuresReachDecisionsAndBoundaries(t *testing.T) {
	python := requirePytest(t)
	root := writeFiles(t, textTree)
	g, err := NewExtractor().Extract(root)
	if err != nil {
		t.Fatal(err)
	}

	suite := &TestSuite{python: python}
	cases, err := suite.Discover(root, g)
	if err != nil {
		t.Fatal(err)
	}

	var tests []rules.TestUse
	for _, each := range cases {
		tests = append(tests, rules.TestUse{ID: each.Module + "#" + each.Name, Kind: each.Kind, Targets: each.Targets})
	}

	outcomes := map[string]string{}
	run, err := suite.Run(context.Background(), root, []app.TestRequest{{Module: "py:tests"}}, func(outcome app.TestOutcome) { outcomes[outcome.Name] = outcome.Status })
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{"test_text.test_truncate": "pass", "test_text.TestKind.test_empty": "pass", "test_text.test_cases": "fail", "test_text.test_cases/": "pass", "test_text.test_cases/x\u2215y": "fail"}
	if !maps.Equal(outcomes, want) {
		t.Errorf("a parametrized test's cases are its subtests, and it fails when one does: %v", outcomes)
	}

	modules, contracts := rules.Exercise(g, tests, run.Probes, run.Hits, run.Shared)
	check := func(what string, got rules.Exercised, want [6]int) {
		t.Helper()
		if values := [6]int{got.Blocks, got.BlocksRun, got.Outcomes, got.OutcomesRun, got.Boundaries, got.BoundariesSeen}; values != want {
			t.Errorf("%s: blocks, run, outcomes, run, boundaries, seen = %v, want %v", what, values, want)
		}
	}

	check("truncate saw 3, 4 and 5 against MAX_LENGTH 4", contracts["py:text:truncate"], [6]int{3, 3, 2, 2, 1, 1})
	check("kind never saw the condition false or None, and short-circuiting skipped loud", contracts["py:text:kind"], [6]int{3, 3, 8, 6, 0, 0})
	check("the module counts helper, which nothing ran", modules["py:text"], [6]int{7, 6, 10, 8, 1, 1})
	if lines := run.Lines["text/text.py"]; !slices.Equal(lines.Uncovered, []int{22}) {
		t.Errorf("only helper's line went unrun: %+v", lines)
	}
}

func TestRunNamesWhatDoesNotCollect(t *testing.T) {
	python := requirePytest(t)
	files := maps.Clone(textTree)
	files["tests/test_broken.py"] = "from text.text import missing\n\n\ndef test_never():\n    pass\n"
	root := writeFiles(t, files)
	var module app.TestOutcome
	if _, err := (&TestSuite{python: python}).Run(context.Background(), root, []app.TestRequest{{Module: "py:tests", Names: []string{"test_broken.test_never"}}}, func(outcome app.TestOutcome) {
		if outcome.Name == "" {
			module = outcome
		}
	}); err != nil {
		t.Fatal(err)
	}

	if module.Module != "py:tests" || module.Status != app.TestFailed || !strings.Contains(module.Output, "missing") {
		t.Errorf("a test file that does not import fails its module, saying why: %+v", module)
	}
}
