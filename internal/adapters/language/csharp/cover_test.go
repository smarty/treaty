package csharp

import (
	"context"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/smarty/treaty/internal/app"
	"github.com/smarty/treaty/internal/graph"
	"github.com/smarty/treaty/internal/rules"
)

// textTree is a library with a constant, a condition with two operands and
// a condition with three, and an xUnit project testing it.
var textTree = map[string]string{
	"src/Lib/Lib.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework><Nullable>enable</Nullable><TreatWarningsAsErrors>true</TreatWarningsAsErrors></PropertyGroup></Project>`,
	"src/Lib/Text.cs": `namespace Lib;

public static class Text
{
    public const int MaxLength = 4;

    // Truncate cuts a value to MaxLength.
    public static string Truncate(string value)
    {
        if (value.Length > MaxLength)
        {
            return value[..MaxLength];
        }

        return value;
    }

    // Kind names a value.
    public static string Kind(string? value, bool loud)
    {
        if (value == null || value == "" || loud)
            return "special";

        return "plain";
    }

    static int Helper() => 1;
}
`,
	"tests/Lib.Tests/Lib.Tests.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework><IsPackable>false</IsPackable></PropertyGroup>
<ItemGroup><PackageReference Include="Microsoft.NET.Test.Sdk" Version="17.11.1" /><PackageReference Include="xunit" Version="2.9.2" /><PackageReference Include="xunit.runner.visualstudio" Version="2.8.2" /></ItemGroup>
<ItemGroup><ProjectReference Include="../../src/Lib/Lib.csproj" /></ItemGroup></Project>`,
	"tests/Lib.Tests/TextTests.cs": `using Xunit;

namespace Lib.Tests;

public class TextTests
{
    [Fact]
    public void Truncate()
    {
        foreach (var value in new[] { "abc", "abcd", "abcde" })
        {
            Assert.True(Text.Truncate(value).Length <= Text.MaxLength);
        }
    }

    [Theory]
    [InlineData("")]
    [InlineData("x")]
    public void Kind(string value)
    {
        Assert.Equal("special", Text.Kind(value, false));
    }
}
`,
}

// requireDotnet skips a test when the dotnet command is missing.
func requireDotnet(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("dotnet"); err != nil {
		t.Skip("dotnet is not installed")
	}
}

// instrumented rewrites a method body for a test and gives the rewritten
// body's lines, without the lines that let it stand in for the original.
func instrumentedBody(t *testing.T, body string, constants map[string]string) string {
	t.Helper()
	src := "class C\n{\n    int M(int x, string s)\n    {\n" + body + "\n    }\n}\n"
	out, _, err := instrument([]byte(src), "/tree/C.cs", 0, "R", constants)
	if err != nil {
		t.Fatal(err)
	}

	_, rest, _ := strings.Cut(string(out), "#line 1 \"/tree/C.cs\"\n")
	if strings.Count(rest, "\n") != strings.Count(src, "\n") {
		t.Errorf("every edit stays on its line:\n%s", rest)
	}

	return rest
}

func TestInstrumentKeepsWhatTheCompilerProves(t *testing.T) {
	for name, each := range map[string]struct {
		body, want, unwanted string
	}{
		"a statement without braces gets them": {
			body: "        if (x > 1) return 1; else return 2;",
			want: "if (R.D(0, 1, x > 1)) {R.H(0, 3); return 1; } else {R.H(0, 4); return 2; }",
		},
		"a loop that never ends still never ends": {
			body:     "        while (true) { x++; }",
			want:     "while (true) {R.H(0, 1);",
			unwanted: "R.D(",
		},
		"stacked case labels count as the last": {
			body: "        switch (x) { case 1: case 2: return 1; default: return 0; }",
			want: "case 1: case 2:R.H(0, 1); return 1; default:R.H(0, 2); return 0;",
		},
		"an out argument past && is not wrapped": {
			body:     "        if (s != \"\" && int.TryParse(s, out int n)) return n;",
			want:     "R.D(0, 1, (s != \"\"))",
			unwanted: "R.D(0, 1, s != \"\" &&",
		},
		"a pattern's variable is not wrapped": {
			body:     "        if (s is { Length: > 0 } t && x > 0) return t.Length;",
			unwanted: "R.D(0, 1, s is",
		},
		"a comparison by >= is a boundary": {
			body: "        if (x >= C.Max) return 1;",
			want: "if (R.D(0, 1, R.V(0, 3, x, C.Max) >= C.Max))",
		},
		"a lambda's block is a block": {
			body: "        System.Func<int, int> f = y => { return y; };",
			want: "y => {R.H(0, 1); return y; }",
		},
		"an expression-bodied local function is not a body": {
			body:     "        C Make(int y) => new() { };",
			unwanted: "new() {R.H",
		},
		"a local function's block is a block": {
			body: "        int Twice(int y) { return y * 2; }",
			want: "int Twice(int y) {R.H(0, 1); return y * 2; }",
		},
	} {
		got := instrumentedBody(t, each.body, map[string]string{"C.Max": "cs:.:C.Max"})
		if each.want != "" && !strings.Contains(got, each.want) {
			t.Errorf("%s: want %q in:\n%s", name, each.want, got)
		}

		if each.unwanted != "" && strings.Contains(got, each.unwanted) {
			t.Errorf("%s: do not want %q in:\n%s", name, each.unwanted, got)
		}
	}
}

func TestInstrumentTestsStartsARunInEachTest(t *testing.T) {
	src := "namespace N;\n\npublic class T\n{\n    [Fact]\n    public async Task<int> Works() { return 1; }\n\n    public class Inner\n    {\n        [Test] public void Also() { }\n    }\n}\n"
	out, err := instrumentTests([]byte(src), "/tree/T.cs", "R", map[string]testHook{"T.Works": {"cs:t", "T.Works"}, "T.Inner.Also": {"cs:t", "T.Inner.Also"}})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`Works() {using var __treaty = R.S("cs:t", "T.Works"); return 1; }`, `Also() {using var __treaty = R.S("cs:t", "T.Inner.Also"); }`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("want %q in:\n%s", want, out)
		}
	}
}

func TestDiscoverFindsTestsAndWhatTheyUse(t *testing.T) {
	root := writeTree(t, textTree)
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
		"cs:tests/Lib.Tests#TextTests.Truncate": {"cs:src/Lib:Text", "cs:src/Lib:Text.MaxLength", "cs:src/Lib:Text.Truncate(string)"},
		"cs:tests/Lib.Tests#TextTests.Kind":     {"cs:src/Lib:Text", "cs:src/Lib:Text.Kind(string?,bool)"},
	}

	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("tests and their targets:\n%v\nwant\n%v", got, want)
	}
}

func TestRunMeasuresReachDecisionsAndBoundaries(t *testing.T) {
	requireDotnet(t)
	root := writeTree(t, textTree)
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

	outcomes := map[string]app.TestOutcome{}
	run, err := NewTestSuite().Run(context.Background(), root, []app.TestRequest{{Module: "cs:tests/Lib.Tests"}}, func(outcome app.TestOutcome) { outcomes[outcome.Name] = outcome })
	if err != nil {
		t.Fatal(err)
	}

	if outcomes["TextTests.Truncate"].Status != app.TestPassed || outcomes["TextTests.Kind"].Status != app.TestFailed || !strings.Contains(outcomes["TextTests.Kind"].Output, `Kind(value: "x")`) {
		t.Errorf("a theory fails when one of its rows does, naming the row: %+v", outcomes)
	}

	modules, contracts := rules.Exercise(g, tests, run.Probes, run.Hits, run.Shared)
	check := func(what string, got rules.Exercised, want [6]int) {
		t.Helper()
		if values := [6]int{got.Blocks, got.BlocksRun, got.Outcomes, got.OutcomesRun, got.Boundaries, got.BoundariesSeen}; values != want {
			t.Errorf("%s: blocks, run, outcomes, run, boundaries, seen = %v, want %v", what, values, want)
		}
	}

	check("Truncate saw 3, 4 and 5 against MaxLength 4", contracts["cs:src/Lib:Text.Truncate(string)"], [6]int{3, 3, 2, 2, 1, 1})
	check("Kind never saw the condition false or null, and short-circuiting skipped loud", contracts["cs:src/Lib:Text.Kind(string?,bool)"], [6]int{3, 3, 8, 6, 0, 0})
	check("the module counts both", modules["cs:src/Lib"], [6]int{6, 6, 10, 8, 1, 1})

	code := rules.UnderTest(g, tests, []string{"cs:tests/Lib.Tests#TextTests.Truncate"}, run.Probes, run.Hits)
	if len(code.Files) != 1 || code.Files[0].File != "src/Lib/Text.cs" || !slices.Equal(run.Lines["src/Lib/Text.cs"].Covered, []int{10, 12, 15, 21, 22, 24}) {
		t.Errorf("Truncate ran one file, and the run covered every statement line: %+v, %+v", code.Files, run.Lines)
	}
}

func TestRunEachFramework(t *testing.T) {
	requireDotnet(t)
	for name, files := range map[string]map[string]string{
		"NUnit": {
			"tests/Lib.Tests/Lib.Tests.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup>
<ItemGroup><PackageReference Include="Microsoft.NET.Test.Sdk" Version="17.11.1" /><PackageReference Include="NUnit" Version="4.2.2" /><PackageReference Include="NUnit3TestAdapter" Version="4.6.0" /></ItemGroup>
<ItemGroup><ProjectReference Include="../../src/Lib/Lib.csproj" /></ItemGroup></Project>`,
			"tests/Lib.Tests/TextTests.cs": `using NUnit.Framework;

namespace Lib.Tests;

public class TextTests
{
    [Test]
    public void Truncate() { Assert.That(Text.Truncate("abcde"), Is.EqualTo("abcd")); }

    [TestCase("")]
    [TestCase("x")]
    public void Kind(string value) { Assert.That(Text.Kind(value, false), Is.EqualTo("special")); }

    public class Nested
    {
        [Test]
        public void Later() { Assert.That(Text.Kind("y", false), Is.EqualTo("plain")); }
    }
}
`},
		"MSTest": {
			"tests/Lib.Tests/Lib.Tests.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup>
<ItemGroup><PackageReference Include="Microsoft.NET.Test.Sdk" Version="17.11.1" /><PackageReference Include="MSTest.TestFramework" Version="3.6.1" /><PackageReference Include="MSTest.TestAdapter" Version="3.6.1" /></ItemGroup>
<ItemGroup><ProjectReference Include="../../src/Lib/Lib.csproj" /></ItemGroup></Project>`,
			"tests/Lib.Tests/TextTests.cs": `using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace Lib.Tests;

[TestClass]
public class TextTests
{
    [TestMethod]
    public void Truncate() { Assert.AreEqual("abcd", Text.Truncate("abcde")); }

    [DataTestMethod]
    [DataRow("")]
    [DataRow("x")]
    public void Kind(string value) { Assert.AreEqual("special", Text.Kind(value, false)); }

    [TestMethod]
    public async System.Threading.Tasks.Task Later() { await System.Threading.Tasks.Task.Yield(); Assert.AreEqual("plain", Text.Kind("y", false)); }
}
`},
	} {
		tree := maps.Clone(textTree)
		maps.Copy(tree, files)
		root := writeTree(t, tree)
		later := "TextTests.Later"
		if name == "NUnit" {
			later = "TextTests.Nested.Later"
		}

		outcomes := map[string]string{}
		run, err := NewTestSuite().Run(context.Background(), root, []app.TestRequest{{Module: "cs:tests/Lib.Tests", Names: []string{"TextTests.Kind", later}}}, func(outcome app.TestOutcome) {
			outcomes[outcome.Name] = outcome.Status
		})

		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		want := map[string]string{"TextTests.Kind": app.TestFailed, later: app.TestPassed}
		if !maps.Equal(outcomes, want) {
			t.Errorf("%s runs only the tests named, a row failing its test: %v", name, outcomes)
		}

		if len(run.Hits["cs:tests/Lib.Tests#"+later]["src/Lib/Text.cs"]) == 0 {
			t.Errorf("%s measures what each test reaches: %v", name, run.Hits)
		}
	}
}

func TestRunReportsWhyAProjectDoesNotBuild(t *testing.T) {
	requireDotnet(t)
	tree := maps.Clone(textTree)
	tree["src/Lib/Broken.cs"] = "namespace Lib;\n\npublic static class Broken\n{\n    public static int Value() => Missing;\n}\n"
	root := writeTree(t, tree)
	var module app.TestOutcome
	if _, err := NewTestSuite().Run(context.Background(), root, []app.TestRequest{{Module: "cs:tests/Lib.Tests"}}, func(outcome app.TestOutcome) {
		if outcome.Name == "" {
			module = outcome
		}
	}); err != nil {
		t.Fatal(err)
	}

	if module.Status != app.TestFailed || !strings.Contains(module.Output, "src/Lib/Broken.cs(5,34): error CS0103") {
		t.Errorf("a module that does not build fails, naming the tree's file: %+v", module)
	}
}

func TestConstantsAreOrderedAndNamedByType(t *testing.T) {
	g := graph.New()
	g.AddSymbol(&graph.Symbol{ID: "cs:a:Limits.Max", Module: "cs:a", Name: "Limits.Max", Parent: "Limits", Kind: graph.KindValue, File: "a/Limits.cs", Signature: "public const int Max = 10"})
	g.AddSymbol(&graph.Symbol{ID: "cs:a:Limits.Name", Module: "cs:a", Name: "Limits.Name", Parent: "Limits", Kind: graph.KindValue, File: "a/Limits.cs", Signature: "public const string Name = \"x\""})
	g.AddSymbol(&graph.Symbol{ID: "cs:a:Limits.Min", Module: "cs:a", Name: "Limits.Min", Parent: "Limits", Kind: graph.KindValue, File: "a/Limits.cs", Signature: "public static readonly int Min = 1"})
	if got := constantsFor(g, "a/Limits.cs"); !maps.Equal(got, map[string]string{"Limits.Max": "cs:a:Limits.Max", "Max": "cs:a:Limits.Max"}) {
		t.Errorf("only ordered constants, by Type.Name and, in their own file, Name: %v", got)
	}

	if got := constantsFor(g, "b/Other.cs"); !maps.Equal(got, map[string]string{"Limits.Max": "cs:a:Limits.Max"}) {
		t.Errorf("another file names a constant by its type: %v", got)
	}
}
