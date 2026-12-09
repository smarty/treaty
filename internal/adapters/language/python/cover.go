package python

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/smarty/treaty/internal/coverage"
	"github.com/smarty/treaty/internal/graph"
	"github.com/smarty/treaty/internal/rules"
)

// coverName is the global an instrumented module's code counts through,
// which the plugin puts in the module before running it. A dunder name is
// never mangled in a class body.
const coverName = "__tc__"

// coverPlugin is the source of the pytest plugin a run loads as
// treatycover. When imported, it puts a finder first on sys.meta_path that
// serves the instrumented copy of each file TREATY_COVER_MAP names, compiled
// under the original's name so tracebacks name the tree's files, with no
// bytecode written. A copy that does not compile falls back to the
// original, and the plugin says so.
//
// Each test's run starts when pytest's protocol for it starts and ends when
// it ends; every counter that rose meanwhile is the test's, written as a
// line of JSON to a file of the directory TREATY_COVER_DIR names, one per
// process. Outcomes, loads and warnings are lines of JSON appended to the
// file TREATY_EVENTS names as they happen.
const coverPlugin = `"""Treaty's pytest plugin: instrumented imports and per-test counters."""
import importlib.abc
import importlib.machinery
import json
import os
import sys
import threading

import pytest

_root = os.environ.get("TREATY_ROOT", "")
_lock = threading.Lock()
_counters = {}
_names = {}
_outcomes = {}
_files = {"events": None, "records": None}
_map = {}
if os.environ.get("TREATY_COVER_MAP"):
    with open(os.environ["TREATY_COVER_MAP"], encoding="utf-8") as _file:
        _map = json.load(_file)


def _write(kind, variable, line):
    path = os.environ.get(variable)
    if not path:
        return
    with _lock:
        if _files[kind] is None:
            if kind == "records":
                path = os.path.join(path, "%d.jsonl" % os.getpid())
            _files[kind] = open(path, "a", encoding="utf-8")
        _files[kind].write(json.dumps(line) + "\n")
        _files[kind].flush()


def _emit(event):
    _write("events", "TREATY_EVENTS", event)


class Counters(object):
    def __init__(self, size):
        self.counts = [0] * size

    def H(self, *blocks):
        for block in blocks:
            self.counts[block] += 1

    def D(self, probe, value, *blocks):
        for block in blocks:
            self.counts[block] += 1
        self.counts[probe if value else probe + 1] += 1
        return value

    def I(self, value, *blocks):
        for block in blocks:
            self.counts[block] += 1
        return value

    def V(self, probe, value, constant):
        try:
            if value < constant:
                self.counts[probe] += 1
            elif value == constant:
                self.counts[probe + 1] += 1
            else:
                self.counts[probe + 2] += 1
        except Exception:
            pass
        return value


class _Loader(importlib.abc.Loader):
    def __init__(self, original, entry):
        self.original = original
        self.entry = entry

    def __getattr__(self, name):
        return getattr(self.original, name)

    def create_module(self, spec):
        return None

    def exec_module(self, module):
        path = module.__spec__.origin
        with open(self.entry["src"], "rb") as file:
            source = file.read()
        try:
            code = compile(source, path, "exec", dont_inherit=True)
            counters = Counters(self.entry["size"])
            with _lock:
                _counters[self.entry["file"]] = counters
            module.__dict__["` + coverName + `"] = counters
            _emit({"e": "load", "f": self.entry["file"]})
        except SyntaxError as error:
            _emit({"e": "warn", "f": self.entry["file"], "o": "%s:%s: %s" % (path, error.lineno, error.msg)})
            with open(path, "rb") as file:
                code = compile(file.read(), path, "exec", dont_inherit=True)
        exec(code, module.__dict__)

    def get_source(self, name):
        return self.original.get_source(name)


class _Finder(importlib.abc.MetaPathFinder):
    def find_spec(self, name, path, target=None):
        for finder in sys.meta_path:
            if finder is self or not hasattr(finder, "find_spec"):
                continue
            try:
                spec = finder.find_spec(name, path, target)
            except Exception:
                return None
            if spec is None:
                continue
            entry = _map.get(os.path.realpath(spec.origin)) if spec.origin else None
            if entry is None or spec.loader is None:
                return None
            spec.loader = _Loader(spec.loader, entry)
            return spec
        return None


if _map:
    sys.meta_path.insert(0, _Finder())


def _identify(item):
    relative = os.path.relpath(str(item.path), _root).replace(os.sep, "/")
    directory, file = os.path.split(relative)
    parts = item.nodeid.split("::")[1:]
    last, _, parameters = parts[-1].partition("[")
    name = ".".join([os.path.splitext(file)[0]] + parts[:-1] + [last])
    case = name + "/" + parameters[:-1].replace("/", "∕") if parameters else ""
    return "py:" + (directory or "."), name, case


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_protocol(item, nextitem):
    module, name, case = _identify(item)
    _names[item.nodeid] = (module, name, case)
    _emit({"e": "start", "m": module, "t": case or name})
    with _lock:
        start = {file: list(counters.counts) for file, counters in _counters.items()}
    yield
    hits = []
    with _lock:
        for file, counters in _counters.items():
            before = start.get(file)
            for probe, count in enumerate(counters.counts):
                if count > (before[probe] if before is not None else 0):
                    hits.append([file, probe])
    _write("records", "TREATY_COVER_DIR", {"m": module, "t": name, "s": False, "h": hits})


def pytest_runtest_logreport(report):
    state = _outcomes.setdefault(report.nodeid, {"s": "pass", "d": 0.0, "o": []})
    state["d"] += report.duration
    if report.failed:
        state["s"] = "fail"
        state["o"].append(report.longreprtext)
    elif report.skipped and state["s"] != "fail":
        state["s"] = "skip"
        state["o"].append(report.longreprtext)
    for _, text in report.sections:
        if report.failed and text:
            state["o"].append(text)


def pytest_runtest_logfinish(nodeid, location):
    names = _names.get(nodeid)
    state = _outcomes.pop(nodeid, None)
    if names is None or state is None:
        return
    module, name, case = names
    _emit({"e": "end", "m": module, "t": case or name, "s": state["s"], "d": state["d"], "o": "\n".join(state["o"])[:32768]})


def pytest_collectreport(report):
    if report.failed:
        relative = os.path.relpath(str(report.fspath), _root).replace(os.sep, "/")
        _emit({"e": "module", "m": "py:" + (os.path.dirname(relative) or "."), "o": report.longreprtext[:32768]})
`

// comparisons are the operators a boundary probe can stand in for.
var comparisons = []string{"<", "<=", ">", ">=", "==", "!="}

// numeric matches a module constant's signature whose value is a number.
var numeric = regexp.MustCompile(`^[A-Z][A-Z0-9_]*(\s*:[^=]*)?\s*=\s*-?\d[\d_]*(\.[\d_]*)?([eE][-+]?\d+)?$`)

// instrumenter rewrites one Python file so it counts what runs in its
// functions: every block, every outcome of an if, elif or while condition
// and of each operand of and or or in one, and where a value falls against
// a module constant a condition compares it with. Every edit stays on its
// line, so lines keep their numbers.
//
// Python allows no statement before a compound statement on its line, so a
// block that starts with one counts through it: its condition, the iterable
// of a for, the first item of a with or the subject of a match; a try
// passes the count to its first statement, and a def or class to the next.
type instrumenter struct {
	src       []byte
	lines     []line
	constants map[string]string
	probes    coverage.Probes
	edits     []coverage.Edit
	attach    []int
}

// blocks writes block probes as further arguments of a runtime call.
func blocks(probes []int) string {
	var result strings.Builder
	for _, each := range probes {
		fmt.Fprintf(&result, ", %d", each)
	}

	return result.String()
}

// delta is how far a token moves bracket depth, counting each replacement
// field of an f-string, whose code the lexer gives as tokens, as a bracket.
func delta(current token) int {
	switch {
	case current.is("(") || current.is("[") || current.is("{"):
		return 1
	case current.is(")") || current.is("]") || current.is("}"):
		return -1
	case current.kind != tokenString:
		return 0
	}

	result := 0
	if strings.HasPrefix(current.text, "}") {
		result--
	}

	if run := len(current.text) - len(strings.TrimRight(current.text, "{")); run%2 == 1 {
		result++
	}

	return result
}

// body instruments the suite after the colon at tokens[colon] of line
// index: the indented lines after it, or the simple statements after the
// colon on the same line. Carried probes count when it starts.
func (this *instrumenter) body(index, colon int, carried []int) {
	tokens := this.lines[index].tokens
	if colon < 0 {
		return
	}

	if colon+1 < len(tokens) {
		first := tokens[colon+1]
		block := this.probes.Block(first.line)
		this.probes.Claim(first.line, block, false)
		this.edits = append(this.edits, coverage.Edit{At: first.start, Text: fmt.Sprintf("%s.H(%d%s); ", coverName, block, blocks(carried))})
		return
	}

	this.suite(index+1, blockEnd(this.lines, index), carried, false)
}

// boundary counts where a comparison's value falls against a constant, when
// tokens holds exactly one comparison, of a constant with something that is
// not one. The value passes through V, which records where it fell and
// returns it, so the comparison is unchanged.
func (this *instrumenter) boundary(tokens []token) {
	op, depth := -1, 0
	for index, current := range tokens {
		depth += delta(current)
		switch {
		case depth != 0:
		case current.kind == tokenOperator && slices.Contains(comparisons, current.text), current.is("in"), current.is("is"):
			if op >= 0 {
				return
			}

			op = index
		}
	}

	if op <= 0 || op >= len(tokens)-1 || !slices.Contains(comparisons, tokens[op].text) {
		return
	}

	left, right := this.constant(tokens[:op]), this.constant(tokens[op+1:])
	if (left == "") == (right == "") {
		return
	}

	value, constant, id := tokens[:op], tokens[op+1:], right
	if left != "" {
		value, constant, id = tokens[op+1:], tokens[:op], left
	}

	if !variable(value) {
		return
	}

	line := tokens[op].line
	column, endColumn := this.columns(tokens)
	if tokens[0].line != line {
		column, endColumn = 0, 0
	}

	text := tokens[op].text
	group := this.probes.Boundary(line, id, text == "==" || text == "!=", column, endColumn)
	constantText := string(this.src[constant[0].start:constant[len(constant)-1].end])
	this.edits = append(this.edits,
		coverage.Edit{At: value[0].start, Text: this.spaced(value[0].start, fmt.Sprintf("%s.V(%d, (", coverName, group)), Depth: 2},
		coverage.Edit{At: value[len(value)-1].end, Text: "), " + constantText + ")", Closer: true, Depth: 2})
}

// colon finds the colon that ends a compound statement's header in a line's
// tokens, from tokens[from], or -1.
func colon(tokens []token, from int) int {
	depth := 0
	for index := from; index < len(tokens); index++ {
		depth += delta(tokens[index])
		if depth == 0 && tokens[index].is(":") {
			return index
		}

		if depth == 0 && tokens[index].is("lambda") {
			return -1
		}
	}

	return -1
}

// columns spans tokens on the line they start on, in characters from 1.
func (this *instrumenter) columns(tokens []token) (column, endColumn int) {
	last := tokens[len(tokens)-1]
	return coverage.Columns(this.src, tokens[0].start, last.end, last.line == tokens[0].line)
}

// condition counts a condition's outcomes, its operands' outcomes when it
// joins several with and or or, and the comparisons with constants among
// them. Probes in attach, the blocks the condition's statement starts,
// count with it.
func (this *instrumenter) condition(tokens []token, attach []int) {
	if len(tokens) == 0 {
		if len(attach) > 0 {
			this.attach = attach
		}

		return
	}

	first, last := tokens[0], tokens[len(tokens)-1]
	column, endColumn := this.columns(tokens)
	group := this.probes.Decision(first.line, column, endColumn, false)
	this.edits = append(this.edits,
		coverage.Edit{At: first.start, Text: this.spaced(first.start, fmt.Sprintf("%s.D(%d, (", coverName, group))},
		coverage.Edit{At: last.end, Text: ")" + blocks(attach) + ")", Closer: true})

	operands := operands(tokens)
	for _, operand := range operands {
		if len(operands) > 1 {
			column, endColumn := this.columns(operand)
			group := this.probes.Decision(operand[0].line, column, endColumn, true)
			this.edits = append(this.edits,
				coverage.Edit{At: operand[0].start, Text: this.spaced(operand[0].start, fmt.Sprintf("%s.D(%d, (", coverName, group)), Depth: 1},
				coverage.Edit{At: operand[len(operand)-1].end, Text: "))", Closer: true, Depth: 1})
		}

		this.boundary(operand)
	}
}

// constant names the module constant tokens are, as NAME or alias.NAME, by
// symbol id, or is empty.
func (this *instrumenter) constant(tokens []token) string {
	switch {
	case len(tokens) == 1 && tokens[0].kind == tokenIdent:
		return this.constants[tokens[0].text]
	case len(tokens) == 3 && tokens[0].kind == tokenIdent && tokens[1].is(".") && tokens[2].kind == tokenIdent:
		return this.constants[tokens[0].text+"."+tokens[2].text]
	}

	return ""
}

// definitions finds the functions among lines[from:to], in classes and in
// the blocks of compound statements, and instruments each.
func (this *instrumenter) definitions(from, to int) {
	for index := from; index < to; {
		tokens := this.lines[index].tokens
		end := blockEnd(this.lines, index)
		keyword := tokens[0]
		if keyword.is("async") && len(tokens) > 1 {
			keyword = tokens[1]
		}

		switch {
		case keyword.is("def"):
			this.function(index)
		case colon(tokens, 0) == len(tokens)-1:
			this.definitions(index+1, end)
		}

		index = end
	}
}

// function instruments the body of the def at line index.
func (this *instrumenter) function(index int) {
	tokens := this.lines[index].tokens
	at := colon(tokens, 1)
	if at < 0 {
		return
	}

	if at+1 < len(tokens) {
		this.body(index, at, nil)
		return
	}

	this.suite(index+1, blockEnd(this.lines, index), nil, true)
}

// keyword gives the word a statement starts with, past async.
func keyword(tokens []token) token {
	if tokens[0].is("async") && len(tokens) > 1 {
		return tokens[1]
	}

	return tokens[0]
}

// operands splits tokens at the and and or outside brackets. A condition
// holding a conditional expression or a lambda at its top is one operand,
// since splitting it would change what it means.
func operands(tokens []token) (result [][]token) {
	from, depth := 0, 0
	for index, current := range tokens {
		depth += delta(current)
		switch {
		case depth != 0:
		case current.is("if") || current.is("else") || current.is("lambda"):
			return [][]token{tokens}
		case current.is("and") || current.is("or"):
			result = append(result, tokens[from:index])
			from = index + 1
		}
	}

	return append(result, tokens[from:])
}

// place makes the statement at line index count probes when it starts:
// before a simple statement, after a function's docstring, or through a
// compound statement's own expression. It reports whether it could.
func (this *instrumenter) place(index int, probes []int, docstring bool) bool {
	tokens := this.lines[index].tokens
	word := keyword(tokens)
	switch {
	case docstring && !slices.ContainsFunc(tokens, func(each token) bool { return each.kind != tokenString }):
		this.edits = append(this.edits, coverage.Edit{At: tokens[len(tokens)-1].end, Text: fmt.Sprintf("; %s.H(%d%s)", coverName, probes[0], blocks(probes[1:]))})
	case word.is("def") || word.is("class") || word.is("@"):
		return false
	case word.is("with") && tokens[slices.Index(tokens, word)+1].is("("):
		return false
	case compound(tokens):
		this.attach = probes
	default:
		this.edits = append(this.edits, coverage.Edit{At: tokens[0].start, Text: fmt.Sprintf("%s.H(%d%s); ", coverName, probes[0], blocks(probes[1:]))})
	}

	return true
}

// compoundLine reports whether a line starts a compound statement.
func compoundLine(tokens []token) bool {
	word := keyword(tokens)
	return (word.is("if") || word.is("while") || word.is("for") || word.is("try") || word.is("with") || word.is("match") && matchStatement(tokens)) && colon(tokens, 1) >= 0
}

// matchStatement reports whether a line starting with match is a match
// statement rather than a use of a name match.
func matchStatement(tokens []token) bool {
	return len(tokens) > 2 && tokens[0].is("match") && tokens[len(tokens)-1].is(":") && !tokens[1].is("=") && !tokens[1].is(".") && !tokens[1].is("(") || len(tokens) > 2 && tokens[0].is("match") && tokens[1].is("(") && tokens[len(tokens)-1].is(":")
}

// take hands over the probes a compound statement's expression counts.
func (this *instrumenter) take() []int {
	result := this.attach
	this.attach = nil
	return result
}

// statement instruments the statement at line index, with the clauses that
// continue it, and returns the line after it and whether it holds blocks,
// after which control may not reach what follows.
func (this *instrumenter) statement(index, to int) (next int, branches bool) {
	tokens := this.lines[index].tokens
	indent := this.lines[index].indent
	word := keyword(tokens)
	at := slices.Index(tokens, word)
	end := blockEnd(this.lines, index)
	clauses := func(words ...string) int {
		next := end
		for next < to && this.lines[next].indent == indent && slices.ContainsFunc(words, func(each string) bool { return this.lines[next].tokens[0].is(each) }) {
			clause := this.lines[next].tokens
			header := colon(clause, 1)
			if clause[0].is("elif") && header > 1 {
				this.condition(clause[1:header], nil)
			}

			this.body(next, header, nil)
			next = blockEnd(this.lines, next)
		}

		return next
	}

	switch {
	case tokens[0].is("@"):
		next := index + 1
		for next < to && this.lines[next].tokens[0].is("@") {
			next++
		}

		if next < to {
			return this.statement(next, to)
		}

		return next, false
	case word.is("def"):
		this.function(index)
		return end, false
	case word.is("class"):
		if colon(tokens, at+1) == len(tokens)-1 {
			this.definitions(index+1, end)
		}

		return end, false
	case !compound(tokens):
		this.attach = nil
		return max(end, index+1), false
	case word.is("if") || word.is("while"):
		header := colon(tokens, at+1)
		this.condition(tokens[at+1:header], this.take())
		this.body(index, header, nil)
		if word.is("if") {
			return clauses("elif", "else"), true
		}

		return clauses("else"), true
	case word.is("for"):
		header := colon(tokens, at+1)
		in, depth := -1, 0
		for each := at + 1; each < header && in < 0; each++ {
			depth += delta(tokens[each])
			if depth == 0 && tokens[each].is("in") {
				in = each
			}
		}

		if attach := this.take(); len(attach) > 0 && in > 0 && in+1 < header {
			this.wrap(tokens[in+1:header], attach)
		}

		this.body(index, header, nil)
		return clauses("else"), true
	case word.is("with") || word.is("match"):
		header := colon(tokens, at+1)
		item, depth := header, 0
		for each := at + 1; each < header && word.is("with"); each++ {
			depth += delta(tokens[each])
			if depth == 0 && (tokens[each].is("as") || tokens[each].is(",")) {
				item = each
				break
			}
		}

		if attach := this.take(); len(attach) > 0 && item > at+1 {
			this.wrap(tokens[at+1:item], attach)
		}

		if word.is("match") {
			for each := index + 1; each < end; each = blockEnd(this.lines, each) {
				if clause := this.lines[each].tokens; clause[0].is("case") {
					this.body(each, colon(clause, 1), nil)
				}
			}

			return end, true
		}

		this.body(index, header, nil)
		return end, true
	case word.is("try"):
		this.body(index, colon(tokens, at+1), this.take())
		return clauses("except", "else", "finally"), true
	}

	return end, false
}

// suite instruments the statements of lines[from:to], one block's, as Go's
// cover tool does: the statements after a compound statement start a block
// of their own, since the one before may not let control reach them. A
// block starts counting at its first statement that can count it; carried
// probes, an enclosing block's, count with the first. A function's first
// statement may be its docstring, which stays first.
func (this *instrumenter) suite(from, to int, carried []int, function bool) {
	pending, block, starts := carried, -1, true
	for index := from; index < to; {
		first := this.lines[index].tokens[0]
		if starts && this.placeable(index, function && index == from) {
			block, starts = this.probes.Block(first.line), false
			pending = append(pending, block)
			this.probes.Claim(first.line, block, true)
		}

		if block >= 0 {
			this.probes.Claim(first.line, block, false)
		}

		if len(pending) > 0 && this.place(index, pending, function && index == from) {
			pending = nil
		}

		next, branches := this.statement(index, to)
		starts = starts || branches
		index = next
	}
}

// placeable reports whether the statement at line index can count a block
// when it starts.
func (this *instrumenter) placeable(index int, docstring bool) bool {
	tokens := this.lines[index].tokens
	word := keyword(tokens)
	switch {
	case docstring && !slices.ContainsFunc(tokens, func(each token) bool { return each.kind != tokenString }):
		return true
	case word.is("def") || word.is("class") || word.is("@"):
		return false
	case word.is("with") && len(tokens) > 1 && tokens[slices.Index(tokens, word)+1].is("("):
		return false
	}

	return true
}

// wrap passes an expression through I, which counts probes and returns
// the expression's value.
func (this *instrumenter) wrap(tokens []token, probes []int) {
	this.edits = append(this.edits,
		coverage.Edit{At: tokens[0].start, Text: this.spaced(tokens[0].start, coverName+".I((")},
		coverage.Edit{At: tokens[len(tokens)-1].end, Text: ")" + blocks(probes) + ")", Closer: true})
}

// spaced puts a space before text inserted right after a word, as in
// while(x), so the two do not run together.
func (this *instrumenter) spaced(at int, text string) string {
	if at > 0 {
		if previous := this.src[at-1]; previous == '_' || previous >= 'a' && previous <= 'z' || previous >= 'A' && previous <= 'Z' || previous >= '0' && previous <= '9' {
			return " " + text
		}
	}

	return text
}

// variable reports whether tokens could hold a value that varies: they
// name something, rather than being only literals.
func variable(tokens []token) bool {
	for _, each := range tokens {
		if each.kind == tokenIdent && (!isKeyword(each.text) || each.text == "self" || each.text == "cls") {
			return true
		}
	}

	return false
}

// instrument rewrites a Python file's source to count what runs in its
// functions.
//
// Parameters:
//   - src: the file's source.
//   - constants: how the file may name a module constant, as NAME or
//     alias.NAME, mapped to its symbol id.
//
// Returns:
//   - result: the rewritten source.
//   - probes: what it counts, by counter index.
func instrument(src []byte, constants map[string]string) (result []byte, probes []rules.Probe) {
	this := &instrumenter{src: src, lines: logicalLines(lex(src)), constants: constants}
	this.definitions(0, len(this.lines))
	return coverage.Apply(src, this.edits), this.probes.List()
}

// constantsFor maps how a file may name each module constant whose value
// is a number to its symbol id: NAME in its own file and where imported by
// name, and alias.NAME where its module is imported.
func constantsFor(g *graph.Graph, state *fileState) map[string]string {
	constant := func(id string) bool {
		symbol := g.Symbol(id)
		return symbol != nil && symbol.Kind == graph.KindValue && symbol.Parent == "" && numeric.MatchString(symbol.Signature)
	}

	result := map[string]string{}
	for name, id := range state.symbols {
		if constant(id) {
			result[name] = id
		}
	}

	for local, bound := range state.bindings {
		if bound.at.file == nil {
			continue
		}

		if bound.name != "" {
			if id := bound.at.file.symbols[bound.name]; constant(id) {
				result[local] = id
			}

			continue
		}

		for name, id := range bound.at.file.symbols {
			if constant(id) {
				result[local+"."+name] = id
			}
		}
	}

	return result
}
