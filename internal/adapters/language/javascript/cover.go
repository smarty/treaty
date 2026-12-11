package javascript

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/smarty/treaty/internal/coverage"
	"github.com/smarty/treaty/internal/graph"
	"github.com/smarty/treaty/internal/rules"
)

// coverName is the function an instrumented file counts through. It is a
// hoisted function declaration, so code that runs before the file's own
// body, through a circular import, still counts.
const coverName = "__tc__"

// comparisons are the operators a boundary probe can stand in for.
var comparisons = []string{"<", "<=", ">", ">=", "==", "===", "!=", "!=="}

// assignments are the operators, besides =, that assign.
var assignments = []string{"+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "**=", "&&=", "||=", "??=", "<<=", ">>=", ">>>="}

// numeric matches an exported constant's signature whose value is a number.
var numeric = regexp.MustCompile(`^export const [A-Z][A-Z0-9_]*(\s*:[^=]*)?\s*=\s*-?\d[\d_]*(\.[\d_]*)?([eE][-+]?\d+)?$`)

// instrumenter rewrites one JavaScript or TypeScript file so it counts
// what runs in its functions: every block, every outcome of an if, while,
// do or for condition and of each operand of && or || in one, and where a
// value falls against an exported constant a condition compares it with.
// Every edit stays on its line, so lines keep their numbers.
//
// A body that is a single statement, as in if (x) return, is wrapped in
// braces so it can count; an arrow function's expression body counts
// through a call that returns its value.
type instrumenter struct {
	src         []byte
	tokens      []token
	closes      map[int]int
	expressions [][2]int
	typed       bool
	constants   map[string]string
	probes      coverage.Probes
	edits       []coverage.Edit
	level       int
}

// newInstrumenter lexes a file, with a marker token where each JSX element
// opens and closes, so an element reads as one value.
func newInstrumenter(src []byte, typed, jsx bool, constants map[string]string) *instrumenter {
	tokens, spans := lexSpans(src, jsx)
	for _, element := range spans.elements {
		tokens = append(tokens,
			token{kind: tokenJSX, text: "<", start: element[0], end: element[0] + 1},
			token{kind: tokenJSX, text: ">", start: element[1] - 1, end: element[1]})
	}

	slices.SortStableFunc(tokens, func(a, b token) int { return a.start - b.start })
	var breaks []int
	for index, each := range src {
		if each == '\n' {
			breaks = append(breaks, index)
		}
	}

	this := &instrumenter{src: src, tokens: tokens, closes: map[int]int{}, typed: typed, constants: constants}
	var open []int
	previous := 0
	for index := range tokens {
		current := &tokens[index]
		current.newline = index == 0 || bytes.ContainsRune(src[min(previous, current.start):current.start], '\n')
		previous = max(previous, current.end)
		if current.kind != tokenJSX {
			continue
		}

		current.line = sort.SearchInts(breaks, current.start) + 1
		if current.text == "<" {
			open = append(open, index)
		} else if len(open) > 0 {
			this.closes[open[len(open)-1]] = index
			open = open[:len(open)-1]
		}
	}

	// A template literal's head, as in `a${, closes at its tail, as in }b`.
	var heads []int
	for index, current := range tokens {
		if current.kind != tokenString || len(current.text) < 2 {
			continue
		}

		switch head, tail := strings.HasSuffix(current.text, "${"), strings.HasPrefix(current.text, "}"); {
		case head && !tail:
			heads = append(heads, index)
		case tail && !head && len(heads) > 0:
			this.closes[heads[len(heads)-1]] = index
			heads = heads[:len(heads)-1]
		}
	}

	starts := func(offset int) int {
		return sort.Search(len(tokens), func(index int) bool { return tokens[index].start >= offset })
	}

	for _, each := range spans.expressions {
		if from, to := starts(each[0]), starts(each[1]); from < to {
			this.expressions = append(this.expressions, [2]int{from, to})
		}
	}

	slices.SortFunc(this.expressions, func(a, b [2]int) int { return a[0] - b[0] })
	return this
}

// at gives the token at index, or an empty operator past either end.
func (this *instrumenter) at(index int) token {
	if index < 0 || index >= len(this.tokens) {
		return token{kind: tokenOperator}
	}

	return this.tokens[index]
}

// opens reports whether a token opens a bracket, a JSX element or a
// template literal's code.
func (this *instrumenter) opens(index int) bool {
	current := this.tokens[index]
	if current.is("(") || current.is("[") || current.is("{") {
		return true
	}

	_, ok := this.closes[index]
	return ok
}

// closer reports whether a token closes a bracket.
func closer(current token) bool {
	return current.is(")") || current.is("]") || current.is("}")
}

// match finds what closes the bracket or element opening at index, before
// to.
func (this *instrumenter) match(index, to int) int {
	if end, ok := this.closes[index]; ok {
		return min(end, to-1)
	}

	return min(matching(this.tokens, index), to-1)
}

// starts reports whether a token on a new line, after one that ends an
// expression, starts a new statement.
func (this *instrumenter) starts(current token) bool {
	return startsStatement(current) || current.is("{") || current.is("!") || current.is("~") || current.is("++") || current.is("--") || current.kind == tokenJSX && current.text == "<"
}

// breaks reports whether a statement or expression ends before the token
// at index, from, because it starts a line that cannot continue it. A >
// ends an expression when it closes type arguments, which touch it, as in
// Map<K, V>, rather than comparing, as in a >.
func (this *instrumenter) breaks(index, from int) bool {
	if index <= from || !this.tokens[index].newline || !this.starts(this.tokens[index]) {
		return false
	}

	return this.ends(index - 1)
}

// ends reports whether the token at index can end an expression. A >
// does when it closes type arguments, which touch it, as in Map<K, V>,
// rather than comparing, as in a >.
func (this *instrumenter) ends(index int) bool {
	current := this.tokens[index]
	return endsExpression(current) && (!current.is(">") || index < 1 || current.start == this.tokens[index-1].end)
}

// statementEnd finds where a statement ends: after its semicolon, before a
// line that starts a new statement, or before the bracket that closes the
// block it is in.
func (this *instrumenter) statementEnd(from, to int) int {
	current := this.at(from)
	restricted := current.is("return") || current.is("break") || current.is("continue")
	for index := from; index < to; index++ {
		current := this.tokens[index]
		if restricted && index == from+1 && current.newline || this.breaks(index, from) {
			return index
		}

		switch {
		case this.opens(index):
			index = this.match(index, to)
		case current.is(";"):
			return index + 1
		case closer(current):
			return index
		}
	}

	return to
}

// expressionEnd finds where an arrow function's expression body ends.
// In a conditional expression's then branch, the body ends at its colon.
func (this *instrumenter) expressionEnd(from, to int, ternary bool) int {
	questions := 0
	for index := from; index < to; index++ {
		current := this.tokens[index]
		if this.breaks(index, from) {
			return index
		}

		switch {
		case current.is("("):
			// In a conditional expression, a colon after parentheses is
			// its else rather than an arrow function's result type.
			open := index
			index = this.match(index, to)
			if arrow := this.arrowAfter(open, index, to); arrow > 0 && (questions == 0 && !ternary || this.at(index+1).is("=>") || this.parameters(open, index)) {
				index = arrow
			}
		case this.opens(index):
			index = this.match(index, to)
		case current.is("?"):
			questions++
		case current.is(":"):
			if questions == 0 {
				return index
			}

			questions--
		case current.is(",") || current.is(";") || closer(current):
			return index
		case this.typed && (current.is("as") || current.is("satisfies")):
			index = this.typeSkip(index+1, to) - 1
		case this.typed && current.is("<"):
			if end := this.angled(index, to); end > 0 {
				index = end
			}
		}
	}

	return to
}

// angled finds the > closing type syntax that opens with the < at index,
// or -1: type arguments, as in f<T>(x) or Map<K, V>, after a name; or,
// where no operand comes before it, a generic arrow function's type
// parameters or a type assertion, as in <T>x.
func (this *instrumenter) angled(index, to int) int {
	switch previous := this.at(index - 1); {
	case previous.kind == tokenIdent && !isKeyword(previous.text):
		return this.generic(index, to)
	case previous.is(">") || previous.is(")") || previous.is("]") || previous.kind == tokenNumber || previous.kind == tokenString:
		return this.typeArguments(index, to)
	}

	if end := this.angleEnd(index, to); end < to && this.tokens[end].is(">") && this.typeLike(index+1, end) {
		return end
	}

	return -1
}

// typeArguments finds the > closing type arguments that open at index, as
// in f<T>(x), or -1 when the < there is not one.
func (this *instrumenter) typeArguments(index, to int) int {
	previous := this.at(index - 1)
	if !(previous.kind == tokenIdent && !isKeyword(previous.text) || previous.is(">")) {
		return -1
	}

	depth := 0
	for each := index; each < to; each++ {
		current := this.tokens[each]
		switch {
		case this.opens(each):
			each = this.match(each, to)
		case current.is("<"):
			depth++
		case current.is(">"):
			if depth--; depth == 0 {
				if next := this.at(each + 1); next.is("(") || next.kind == tokenString && strings.HasPrefix(next.text, "`") {
					return each
				}

				return -1
			}
		case current.is(";") || current.is("&&") || current.is("||") || closer(current):
			return -1
		}
	}

	return -1
}

// angleEnd finds the > closing the < at index, before to.
func (this *instrumenter) angleEnd(index, to int) int {
	depth := 0
	for each := index; each < to; each++ {
		switch current := this.tokens[each]; {
		case this.opens(each):
			each = this.match(each, to)
		case current.is("<"):
			depth++
		case current.is(">"):
			if depth--; depth == 0 {
				return each
			}
		}
	}

	return to - 1
}

// typeSkip finds where a type after as or satisfies ends.
func (this *instrumenter) typeSkip(from, to int) int {
	end := min(typeEnd(this.tokens, from, false), to)
	for index := from; index < end; index++ {
		current := this.tokens[index]
		switch {
		case this.opens(index):
			index = this.match(index, end)
		case current.is("&&") || current.is("||") || current.is("??") || current.is("?") || current.is(":") || current.is("as") || current.is("satisfies"):
			return index
		}
	}

	return max(end, from)
}

// operatorAt reads the operator at index, joining the < and > the lexer
// gives one at a time with what touches them, as in <= or >>.
func (this *instrumenter) operatorAt(index, to int) (text string, width int) {
	text, width = this.tokens[index].text, 1
	if this.tokens[index].kind != tokenOperator || text != "<" && text != ">" {
		return text, width
	}

	for index+width < to {
		next := this.tokens[index+width]
		if next.start != this.tokens[index+width-1].end || next.kind != tokenOperator || next.text != "<" && next.text != ">" && next.text != "=" && next.text != "==" {
			break
		}

		text += next.text
		width++
	}

	return text, width
}

// split cuts tokens[from:to] at each separator outside brackets.
func (this *instrumenter) split(from, to int, separator string) (result [][2]int) {
	start := from
	for index := from; index < to; index++ {
		current := this.tokens[index]
		switch {
		case this.opens(index):
			index = this.match(index, to)
		case current.is(separator):
			result = append(result, [2]int{start, index})
			start = index + 1
		case this.typed && (current.is("as") || current.is("satisfies")):
			index = this.typeSkip(index+1, to) - 1
		case this.typed && current.is("<"):
			if end := this.angled(index, to); end > 0 {
				index = end
			}
		}
	}

	return append(result, [2]int{start, to})
}

// spaced puts a space before text inserted right after a word, so the two
// do not run together.
func (this *instrumenter) spaced(at int, text string) string {
	if at > 0 {
		if previous := this.src[at-1]; previous == '_' || previous == '$' || previous >= 'a' && previous <= 'z' || previous >= 'A' && previous <= 'Z' || previous >= '0' && previous <= '9' {
			return " " + text
		}
	}

	return text
}

// columns spans tokens[from:to] on the line they start on, in characters
// from 1.
func (this *instrumenter) columns(from, to int) (column, endColumn int) {
	first, last := this.tokens[from], this.tokens[to-1]
	return coverage.Columns(this.src, first.start, last.end, last.line == first.line)
}

// count makes a block probe on a line.
func (this *instrumenter) count(line int, replace bool) int {
	block := this.probes.Block(line)
	this.probes.Claim(line, block, replace)
	return block
}

// insert adds an edit at the current nesting.
func (this *instrumenter) insert(at int, text string, closes bool, offset int) {
	this.edits = append(this.edits, coverage.Edit{At: at, Text: text, Closer: closes, Depth: this.level*3 + offset})
}

// suite instruments the statements of tokens[from:to], one block's, as
// Go's cover tool does: the statements after a compound statement start a
// block of their own, since the one before may not let control reach them.
// A block starts counting at its first statement that runs. A function's
// directives, such as "use strict", stay first. Statements count only when
// counting is set, as in a function; the functions in them count anyway.
//
// Returns:
//   - placed: some statement counts a block.
func (this *instrumenter) suite(from, to int, counting, function bool) (placed bool) {
	block, starts, directives := -1, true, function
	for index := from; index < to; {
		current := this.tokens[index]
		if directives && current.kind == tokenString && this.directive(index, to) {
			index = this.statementEnd(index, to)
			continue
		}

		directives = false
		end, compound, runtime := this.statement(index, to, counting)
		if counting && runtime {
			if starts {
				block, starts, placed = this.count(current.line, true), false, true
				this.insert(current.start, this.spaced(current.start, fmt.Sprintf("%s().H(%d); ", coverName, block)), false, 0)
			} else if block >= 0 {
				this.probes.Claim(current.line, block, false)
			}
		}

		starts = starts || compound
		index = max(end, index+1)
	}

	return placed
}

// directive reports whether the string at index is a statement of its own,
// as "use strict" is.
func (this *instrumenter) directive(index, to int) bool {
	end := this.statementEnd(index, to)
	return end == index+1 || end == index+2 && this.at(index+1).is(";")
}

// empty counts a block with no statements, inside its opening brace.
func (this *instrumenter) empty(open int) {
	block := this.count(this.tokens[open].line, false)
	this.insert(this.tokens[open].end, fmt.Sprintf(" %s().H(%d); ", coverName, block), false, 0)
}

// body instruments the body of a compound statement, a block or a single
// statement, and returns the index after it. A single statement is wrapped
// in braces that count it.
func (this *instrumenter) body(index, to int, counting bool) int {
	if index >= to {
		return to
	}

	this.level++
	defer func() { this.level-- }()
	if this.tokens[index].is("{") {
		end := this.match(index, to)
		if !this.suite(index+1, end, counting, false) && counting {
			this.empty(index)
		}

		return end + 1
	}

	end, _, _ := this.statement(index, to, counting)
	end = max(end, index+1)
	if counting {
		first := this.tokens[index]
		block := this.count(first.line, first.line != this.at(index-1).line)
		this.insert(first.start, this.spaced(first.start, fmt.Sprintf("{ %s().H(%d); ", coverName, block)), false, 0)
		this.insert(this.tokens[end-1].end, " }", true, 0)
	}

	return end
}

// functionBody instruments a function's body, the block from open to its
// closing brace.
func (this *instrumenter) functionBody(open, close int) {
	this.level++
	if !this.suite(open+1, close, true, true) {
		this.empty(open)
	}

	this.level--
}

// statement instruments the statement at index, with the clauses that
// continue it.
//
// Returns:
//   - end: the index after it.
//   - compound: it holds blocks, after which control may not reach what
//     follows.
//   - runtime: it runs, so it can count a block, rather than declaring a
//     type, a function or an import.
func (this *instrumenter) statement(index, to int, counting bool) (end int, compound, runtime bool) {
	current, next := this.tokens[index], this.at(index+1)
	switch {
	case current.is(";"):
		return index + 1, false, false
	case current.is("{"):
		end := this.match(index, to)
		this.level++
		this.suite(index+1, end, counting, false)
		this.level--
		return end + 1, true, false
	case current.is("@"):
		at := index
		for at < to && this.at(at).is("@") {
			at = skipDecorator(this.tokens, at)
		}

		if at >= to {
			return to, false, false
		}

		return this.statement(at, to, counting)
	case current.is("if") && next.is("("):
		return this.ifStatement(index, to, counting), true, true
	case current.is("for") && (next.is("(") || next.is("await")):
		return this.forStatement(index, to, counting), true, true
	case current.is("while") && next.is("("):
		close := this.match(index+1, to)
		this.condition(index+2, close, counting)
		return this.body(close+1, to, counting), true, true
	case current.is("do"):
		end := this.body(index+1, to, counting)
		if this.at(end).is("while") && this.at(end+1).is("(") {
			close := this.match(end+1, to)
			this.condition(end+2, close, counting)
			if end = close + 1; end < to && this.at(end).is(";") {
				end++
			}
		}

		return end, true, true
	case current.is("switch") && next.is("("):
		return this.switchStatement(index, to, counting), true, true
	case current.is("try") && next.is("{"):
		end := this.body(index+1, to, counting)
		if this.at(end).is("catch") {
			if end++; this.at(end).is("(") {
				end = this.match(end, to) + 1
			}

			end = this.body(end, to, counting)
		}

		if this.at(end).is("finally") {
			end = this.body(end+1, to, counting)
		}

		return end, true, true
	case current.is("with") && next.is("("):
		close := this.match(index+1, to)
		this.scan(index+2, close)
		return this.body(close+1, to, counting), true, true
	case current.kind == tokenIdent && !isKeyword(current.text) && next.is(":") && index+2 < to:
		end, compound, _ := this.statement(index+2, to, counting)
		return end, compound, true
	case current.is("function") || current.is("async") && next.is("function"):
		at := index
		if current.is("async") {
			at++
		}

		if end := this.function(at, to); this.at(end - 1).is("}") {
			return end, false, false
		}

		return this.statementEnd(index, to), false, false
	case current.is("class") || current.is("abstract") && next.is("class"):
		if current.is("abstract") {
			index++
		}

		return this.class(index, to), false, true
	case current.is("export"):
		return this.export(index, to, counting)
	case current.is("import") && !next.is("(") && !next.is("."):
		return this.statementEnd(index, to), false, false
	case current.is("else") || current.is("catch") || current.is("finally") || current.is("case") || current.is("default"):
		return this.statementEnd(index, to), false, false
	case this.typed && this.typeStatement(index):
		return this.typeDeclaration(index, to)
	case current.is("var") || current.is("let") || current.is("const") || current.is("using") && next.kind == tokenIdent ||
		current.is("await") && next.is("using"):
		end := this.statementEnd(index, to)
		for _, each := range this.split(index+1, end, ",") {
			for at := each[0]; at < each[1]; at++ {
				if this.opens(at) {
					at = this.match(at, each[1])
				} else if this.typed && this.tokens[at].is(":") {
					at = min(typeEnd(this.tokens, at+1, false), each[1]) - 1
				} else if this.tokens[at].is("=") {
					this.scan(at+1, each[1])
					break
				}
			}
		}

		return end, false, true
	}

	end = this.statementEnd(index, to)
	this.scan(index, end)
	return end, false, true
}

// typeStatement reports whether the statement at index only declares
// types, or is an enum or namespace, as TypeScript has.
func (this *instrumenter) typeStatement(index int) bool {
	current, next := this.tokens[index], this.at(index+1)
	switch {
	case current.is("interface") || current.is("enum") || current.is("declare"):
		return next.kind == tokenIdent
	case current.is("type"):
		return next.kind == tokenIdent && (this.at(index+2).is("=") || this.at(index+2).is("<"))
	case current.is("const"):
		return next.is("enum")
	case current.is("namespace") || current.is("module"):
		return next.kind == tokenIdent || next.kind == tokenString
	}

	return false
}

// typeDeclaration skips a statement typeStatement accepts. A namespace's
// functions are instrumented; an enum runs, but holds nothing to count.
func (this *instrumenter) typeDeclaration(index, to int) (end int, compound, runtime bool) {
	current := this.tokens[index]
	switch {
	case current.is("interface"):
		brace := min(heritageEnd(this.tokens, index+1, ""), to)
		if brace >= to {
			return to, false, false
		}

		return this.match(brace, to) + 1, false, false
	case current.is("enum") || current.is("const"):
		at := index
		for at < to && !this.tokens[at].is("{") {
			at++
		}

		if at >= to {
			return to, false, false
		}

		return this.match(at, to) + 1, false, true
	case current.is("namespace") || current.is("module"):
		at := index + 1
		for at < to && (this.tokens[at].kind == tokenIdent || this.tokens[at].kind == tokenString || this.tokens[at].is(".")) {
			at++
		}

		if !this.at(at).is("{") || at >= to {
			return this.statementEnd(index, to), false, false
		}

		close := this.match(at, to)
		this.suite(at+1, close, false, false)
		return close + 1, false, false
	}

	return this.statementEnd(index, to), false, false
}

// export instruments what an export statement declares.
func (this *instrumenter) export(index, to int, counting bool) (end int, compound, runtime bool) {
	next, after := this.at(index+1), this.at(index+2)
	switch {
	case next.is("default"):
		if after.is("function") || after.is("class") || after.is("abstract") || after.is("@") || after.is("async") && this.at(index+3).is("function") {
			end, _, _ := this.statement(index+2, to, counting)
			return end, false, false
		}

		end := this.statementEnd(index, to)
		this.scan(index+2, end)
		return end, false, false
	case next.is("{") || next.is("*") || next.is("=") || next.is("as") || next.is("type") && after.is("{") || next.is("import"):
		end := this.statementEnd(index, to)
		this.scan(index+1, end)
		return end, false, false
	case index+1 < to:
		end, _, _ := this.statement(index+1, to, counting)
		return end, false, false
	}

	return to, false, false
}

// ifStatement instruments an if statement and its else clauses, an else
// if being part of the same statement.
func (this *instrumenter) ifStatement(index, to int, counting bool) int {
	close := this.match(index+1, to)
	this.condition(index+2, close, counting)
	end := this.body(close+1, to, counting)
	if end >= to || !this.tokens[end].is("else") {
		return end
	}

	if this.at(end+1).is("if") && this.at(end+2).is("(") {
		return this.ifStatement(end+1, to, counting)
	}

	return this.body(end+1, to, counting)
}

// forStatement instruments a for statement, counting the outcomes of a
// three-part loop's condition.
func (this *instrumenter) forStatement(index, to int, counting bool) int {
	open := index + 1
	if this.at(open).is("await") {
		open++
	}

	close := this.match(open, to)
	if parts := this.split(open+1, close, ";"); len(parts) == 3 {
		this.scan(parts[0][0], parts[0][1])
		this.condition(parts[1][0], parts[1][1], counting)
		this.scan(parts[2][0], parts[2][1])
	} else {
		this.scan(open+1, close)
	}

	return this.body(close+1, to, counting)
}

// switchStatement instruments a switch statement, each case's statements
// being a suite of their own.
func (this *instrumenter) switchStatement(index, to int, counting bool) int {
	close := this.match(index+1, to)
	this.scan(index+2, close)
	brace := close + 1
	if !this.at(brace).is("{") || brace >= to {
		return this.statementEnd(index, to)
	}

	end := this.match(brace, to)
	this.level++
	defer func() { this.level-- }()
	for at := brace + 1; at < end; {
		if !this.tokens[at].is("case") && !(this.tokens[at].is("default") && this.at(at+1).is(":")) {
			at++
			continue
		}

		colon := this.caseColon(at+1, end)
		this.scan(at+1, colon)
		clause := this.clauseEnd(colon+1, end)
		this.suite(colon+1, clause, counting, false)
		at = max(clause, at+1)
	}

	return end + 1
}

// caseColon finds the colon that ends a case label.
func (this *instrumenter) caseColon(from, to int) int {
	questions := 0
	for index := from; index < to; index++ {
		switch current := this.tokens[index]; {
		case this.opens(index):
			index = this.match(index, to)
		case current.is("?"):
			questions++
		case current.is(":"):
			if questions == 0 {
				return index
			}

			questions--
		}
	}

	return to
}

// clauseEnd finds where a case's statements end: at the next case or
// default, or the end of the switch.
func (this *instrumenter) clauseEnd(from, to int) int {
	for index := from; index < to; index++ {
		current := this.tokens[index]
		switch {
		case this.opens(index):
			index = this.match(index, to)
		case current.is("case") || current.is("default") && this.at(index+1).is(":"):
			return index
		}
	}

	return to
}

// condition counts a condition's outcomes, its operands' outcomes when it
// joins several with && or ||, and the comparisons with constants among
// them. Each passes through a call that returns its value, so the
// condition means what it did.
func (this *instrumenter) condition(from, to int, counting bool) {
	if from >= to {
		return
	}

	if counting {
		first, last := this.tokens[from], this.tokens[to-1]
		column, endColumn := this.columns(from, to)
		group := this.probes.Decision(first.line, column, endColumn, false)
		this.insert(first.start, this.spaced(first.start, fmt.Sprintf("%s().D(%d, (", coverName, group)), false, 0)
		this.insert(last.end, "))", true, 0)
		operands := this.operands(from, to)
		for _, operand := range operands {
			if len(operands) > 1 {
				column, endColumn := this.columns(operand[0], operand[1])
				group := this.probes.Decision(this.tokens[operand[0]].line, column, endColumn, true)
				at := this.tokens[operand[0]].start
				this.insert(at, this.spaced(at, fmt.Sprintf("%s().D(%d, (", coverName, group)), false, 1)
				this.insert(this.tokens[operand[1]-1].end, "))", true, 1)
			}

			this.boundary(operand[0], operand[1])
		}
	}

	this.scan(from, to)
}

// operands splits tokens[from:to] at the && and || outside brackets. A
// condition holding a conditional expression, an arrow function, a comma,
// ?? or an assignment at its top is one operand, since splitting it would
// change what it means.
func (this *instrumenter) operands(from, to int) (result [][2]int) {
	whole := [][2]int{{from, to}}
	start := from
	for index := from; index < to; index++ {
		current := this.tokens[index]
		switch {
		case this.opens(index):
			index = this.match(index, to)
		case this.typed && current.is("<") && this.typeArguments(index, to) > 0:
			index = this.typeArguments(index, to)
		case current.kind != tokenOperator && !current.is("yield"):
		case current.is("?") || current.is("=>") || current.is(",") || current.is("??") || current.is("=") || current.is("yield") || slices.Contains(assignments, current.text):
			return whole
		case current.is("&&") || current.is("||"):
			if index == start {
				return whole
			}

			result = append(result, [2]int{start, index})
			start = index + 1
		default:
			text, width := this.operatorAt(index, to)
			if slices.Contains(assignments, text) {
				return whole
			}

			index += width - 1
		}
	}

	if start >= to {
		return whole
	}

	return append(result, [2]int{start, to})
}

// boundary counts where a comparison's value falls against a constant,
// when tokens[from:to] hold exactly one comparison, of a constant with
// something that is not one. The value passes through V, which records
// where it fell and returns it, so the comparison is unchanged.
func (this *instrumenter) boundary(from, to int) {
	op, width := -1, 0
	for index := from; index < to; index++ {
		current := this.tokens[index]
		switch {
		case this.opens(index):
			index = this.match(index, to)
		case this.typed && current.is("<") && this.typeArguments(index, to) > 0:
			index = this.typeArguments(index, to)
		case current.is("in") || current.is("instanceof"):
			return
		case current.kind == tokenOperator:
			text, size := this.operatorAt(index, to)
			if slices.Contains(comparisons, text) {
				if op >= 0 {
					return
				}

				op, width = index, size
			}

			index += size - 1
		}
	}

	if op <= from || op+width >= to {
		return
	}

	left, right := this.constant(from, op), this.constant(op+width, to)
	if (left == "") == (right == "") {
		return
	}

	value, constant, id := [2]int{from, op}, [2]int{op + width, to}, right
	if left != "" {
		value, constant, id = [2]int{op + width, to}, [2]int{from, op}, left
	}

	if !this.variable(value[0], value[1]) {
		return
	}

	line := this.tokens[op].line
	column, endColumn := this.columns(from, to)
	if this.tokens[from].line != line {
		column, endColumn = 0, 0
	}

	text, _ := this.operatorAt(op, to)
	group := this.probes.Boundary(line, id, text != "<" && text != "<=" && text != ">" && text != ">=", column, endColumn)
	constantText := string(this.src[this.tokens[constant[0]].start:this.tokens[constant[1]-1].end])
	at := this.tokens[value[0]].start
	this.insert(at, this.spaced(at, fmt.Sprintf("%s().V(%d, (", coverName, group)), false, 2)
	this.insert(this.tokens[value[1]-1].end, "), "+constantText+")", true, 2)
}

// constant names the exported constant tokens[from:to] are, as NAME or
// alias.NAME, by symbol id, or is empty.
func (this *instrumenter) constant(from, to int) string {
	tokens := this.tokens[from:to]
	switch {
	case len(tokens) == 1 && tokens[0].kind == tokenIdent:
		return this.constants[tokens[0].text]
	case len(tokens) == 3 && tokens[0].kind == tokenIdent && tokens[1].is(".") && tokens[2].kind == tokenIdent:
		return this.constants[tokens[0].text+"."+tokens[2].text]
	}

	return ""
}

// variable reports whether tokens[from:to] could hold a value that varies:
// they name something, rather than being only literals.
func (this *instrumenter) variable(from, to int) bool {
	for _, each := range this.tokens[from:to] {
		if each.kind == tokenIdent && (!isKeyword(each.text) || each.text == "this") {
			return true
		}
	}

	return false
}

// scan finds the functions in an expression, tokens[from:to], and
// instruments their bodies.
func (this *instrumenter) scan(from, to int) {
	questions := 0
	for index := from; index < to; index++ {
		current, previous := this.tokens[index], this.at(index-1)
		switch {
		case current.is("?"):
			questions++
		case current.is(":") && questions > 0:
			questions--
		case current.kind == tokenJSX && current.text == "<":
			end := this.match(index, to)
			this.element(index, end)
			index = end
		case current.kind == tokenString && this.opens(index):
			end := this.match(index, to)
			this.scan(index+1, end)
			index = end
		case previous.is(".") || previous.is("?."):
		case current.is("function"):
			index = this.function(index, to) - 1
		case current.is("class"):
			index = this.class(index, to) - 1
		case current.kind == tokenIdent && this.at(index+1).is("=>"):
			index = this.arrow(index+1, to, questions > 0) - 1
		case current.is("("):
			end := this.match(index, to)
			if arrow := this.arrowAfter(index, end, to); arrow > 0 && (questions == 0 || arrow == end+1 || this.parameters(index, end)) {
				index = this.arrow(arrow, to, questions > 0) - 1
				continue
			}

			this.scan(index+1, end)
			index = end
		case current.is("["):
			end := this.match(index, to)
			this.scan(index+1, end)
			index = end
		case current.is("{"):
			end := this.match(index, to)
			for _, each := range this.split(index+1, end, ",") {
				this.member(each[0], each[1], false)
			}

			index = end
		case current.is("=>"):
			index = this.arrow(index, to, questions > 0) - 1
		case this.typed && (current.is("as") || current.is("satisfies")):
			index = this.typeSkip(index+1, to) - 1
		case this.typed && current.is("<"):
			if end := this.angled(index, to); end > 0 {
				index = end
			}
		}
	}
}

// element scans the expressions embedded in a JSX element, from its
// opening marker to its closing one.
func (this *instrumenter) element(open, close int) {
	at := sort.Search(len(this.expressions), func(index int) bool { return this.expressions[index][0] > open })
	reached := open
	for ; at < len(this.expressions) && this.expressions[at][0] < close; at++ {
		if each := this.expressions[at]; each[0] >= reached && each[1] <= close {
			this.scan(each[0], each[1])
			reached = each[1]
		}
	}
}

// arrowAfter finds the => of an arrow function whose parameters open at
// open and close at end, after a result type in TypeScript, or -1.
// Parentheses right after what can be called hold arguments, not
// parameters.
func (this *instrumenter) arrowAfter(open, end, to int) int {
	next := end + 1
	if next >= to {
		return -1
	}

	previous := this.at(open - 1)
	postfix := previous.is("!") && open > 1 && previous.start == this.tokens[open-2].end
	if previous.kind == tokenIdent && !isKeyword(previous.text) && previous.text != "async" || previous.is(")") || previous.is("]") || previous.is("?.") || postfix {
		if !this.tokens[next].is("=>") {
			return -1
		}
	}

	if this.tokens[next].is("=>") {
		return next
	}

	if this.typed && this.tokens[next].is(":") {
		if at := this.resultEnd(next+1, to); at < to && this.tokens[at].is("=>") && this.typeLike(next+1, at) {
			return at
		}
	}

	return -1
}

// parameters reports whether the parentheses from open to close can only
// be an arrow function's parameters, not an expression: they are empty,
// follow async, or hold a typed parameter's colon outside a conditional.
func (this *instrumenter) parameters(open, close int) bool {
	if close == open+1 || this.at(open-1).is("async") {
		return true
	}

	colon := false
	for index := open + 1; index < close; index++ {
		switch current := this.tokens[index]; {
		case this.opens(index):
			index = this.match(index, close)
		case current.is("?"):
			return false
		case current.is(":"):
			colon = true
		}
	}

	return colon
}

// typeLike reports whether tokens[from:to] could be a type: they hold no
// operator only an expression has.
func (this *instrumenter) typeLike(from, to int) bool {
	for index := from; index < to; index++ {
		current := this.tokens[index]
		switch {
		case this.opens(index) && current.kind != tokenString:
			index = this.match(index, to)
		case current.kind != tokenOperator:
		case slices.Contains([]string{"===", "==", "!==", "!=", "&&", "||", "+", "-", "*", "/", "%", "!", ";", "++", "--", "??"}, current.text):
			return false
		}
	}

	return true
}

// generic finds the > closing a type's arguments, as in Map<K, V>, when
// the < at index opens them, or -1.
func (this *instrumenter) generic(index, to int) int {
	if previous := this.at(index - 1); previous.kind != tokenIdent || isKeyword(previous.text) {
		return -1
	}

	if end := this.angleEnd(index, to); end < to && this.tokens[end].is(">") && this.typeLike(index+1, end) {
		return end
	}

	return -1
}

// resultEnd finds where an arrow function's result type, from from, ends.
// A function type, as in (x: T) => U, holds a => of its own.
func (this *instrumenter) resultEnd(from, to int) int {
	at := from
	if this.at(at).is("<") {
		at = this.angleEnd(at, to) + 1
	}

	if this.at(at).is("new") {
		at++
	}

	if at < to && this.tokens[at].is("(") {
		if close := this.match(at, to); this.at(close + 1).is("=>") {
			if end := this.resultEnd(close+2, to); this.at(end).is("=>") {
				return end
			}
		}
	}

	return min(typeEnd(this.tokens, from, true), to)
}

// arrow instruments the body of the arrow function whose => is at index,
// in a conditional expression's then branch when ternary is set, and
// returns the index after it.
func (this *instrumenter) arrow(index, to int, ternary bool) int {
	body := index + 1
	if body >= to {
		return to
	}

	if this.tokens[body].is("{") {
		end := this.match(body, to)
		this.functionBody(body, end)
		return end + 1
	}

	end := this.expressionEnd(body, to, ternary)
	if end <= body {
		return body
	}

	this.level++
	first := this.tokens[body]
	block := this.count(first.line, false)
	this.insert(first.start, this.spaced(first.start, coverName+"().I(("), false, 0)
	this.insert(this.tokens[end-1].end, fmt.Sprintf("), %d)", block), true, 0)
	this.scan(body, end)
	this.level--
	return end
}

// function instruments the body of the function whose function keyword is
// at index, and returns the index after it, or after its signature when it
// has no body.
func (this *instrumenter) function(index, to int) int {
	at := index + 1
	if this.at(at).is("*") {
		at++
	}

	if this.at(at).kind == tokenIdent {
		at++
	}

	if this.typed && this.at(at).is("<") {
		at = this.angleEnd(at, to) + 1
	}

	if at >= to || !this.tokens[at].is("(") {
		return index + 1
	}

	body := this.match(at, to) + 1
	if this.typed && this.at(body).is(":") {
		body = min(typeEnd(this.tokens, body+1, false), to)
	}

	if body >= to || !this.tokens[body].is("{") {
		return body
	}

	end := this.match(body, to)
	this.functionBody(body, end)
	return end + 1
}

// class instruments the members of the class whose class keyword is at
// index, and returns the index after it.
func (this *instrumenter) class(index, to int) int {
	brace := min(heritageEnd(this.tokens, index+1, ""), to)
	if brace >= to {
		return to
	}

	end := this.match(brace, to)
	for at := brace + 1; at < end; {
		switch {
		case this.tokens[at].is(";"):
			at++
		case this.tokens[at].is("@"):
			at = skipDecorator(this.tokens, at)
		default:
			next := this.memberEnd(at, end)
			this.member(at, next, true)
			at = max(next, at+1)
		}
	}

	return end + 1
}

// memberEnd finds where a class member ends.
func (this *instrumenter) memberEnd(from, to int) int {
	for index := from; index < to; index++ {
		current := this.tokens[index]
		if index > from && current.newline && this.ends(index-1) && startsMember(current) {
			return index
		}

		switch {
		case this.opens(index):
			index = this.match(index, to)
		case current.is(";") || closer(current):
			return index
		}
	}

	return to
}

// member instruments one member of a class or object literal: a method's
// body, a static block, or the functions in a value.
func (this *instrumenter) member(from, to int, class bool) {
	if from >= to {
		return
	}

	switch first := this.tokens[from]; {
	case first.is("..."):
		this.scan(from+1, to)
		return
	case class && first.is("static") && this.at(from+1).is("{"):
		this.functionBody(from+1, this.match(from+1, to))
		return
	}

	at := from
	for at+1 < to && this.tokens[at].kind == tokenIdent && memberModifier(this.tokens[at].text) && !nameEnds(this.tokens[at+1]) {
		at++
	}

	if this.at(at).is("*") {
		at++
	}

	if this.at(at).is("[") {
		at = this.match(at, to)
	}

	at++
	if this.typed && (this.at(at).is("?") || this.at(at).is("!")) {
		at++
	}

	if this.typed && this.at(at).is("<") {
		at = this.angleEnd(at, to) + 1
	}

	if at < to && this.tokens[at].is("(") {
		body := this.match(at, to) + 1
		if this.typed && this.at(body).is(":") {
			body = min(typeEnd(this.tokens, body+1, false), to)
		}

		if body < to && this.tokens[body].is("{") {
			this.functionBody(body, this.match(body, to))
		}

		return
	}

	value := "="
	if !class {
		value = ":"
	}

	for index := at; index < to; index++ {
		if this.opens(index) {
			index = this.match(index, to)
		} else if this.tokens[index].is(value) {
			this.scan(index+1, to)
			return
		}
	}
}

// header is what an instrumented file starts with: the function its probes
// count through, which reaches the run's counters for the file, or counts
// nothing when the file runs outside a run.
func header(file, size int, typed bool) string {
	annotation := ""
	if typed {
		annotation = ": any"
	}

	return fmt.Sprintf("var %[1]sv%[2]s; function %[1]s()%[2]s { return %[1]sv || (%[1]sv = globalThis.__treatyCover ? globalThis.__treatyCover(%[3]d, %[4]d) : "+
		"{ H() {}, D(p%[2]s, v%[2]s) { return v }, I(v%[2]s) { return v }, V(p%[2]s, v%[2]s) { return v } }) } ", coverName, annotation, file, size)
}

// instrument rewrites a JavaScript or TypeScript file's source to count
// what runs in its functions.
//
// Parameters:
//   - src: the file's source.
//   - typed: the file is TypeScript.
//   - jsx: the file may hold JSX.
//   - file: the file's index among the run's instrumented files.
//   - constants: how the file may name an exported constant, as NAME or
//     alias.NAME, mapped to its symbol id.
//
// Returns:
//   - result: the rewritten source, or src when it has nothing to count.
//   - probes: what it counts, by counter index.
func instrument(src []byte, typed, jsx bool, file int, constants map[string]string) (result []byte, probes []rules.Probe) {
	this := newInstrumenter(src, typed, jsx, constants)
	this.suite(0, len(this.tokens), false, false)
	probes = this.probes.List()
	first := 0
	for first < len(this.tokens) && this.tokens[first].kind == tokenString && this.directive(first, len(this.tokens)) {
		first = this.statementEnd(first, len(this.tokens))
	}

	if len(probes) == 0 || first >= len(this.tokens) {
		return src, nil
	}

	this.edits = append(this.edits, coverage.Edit{At: this.tokens[first].start, Text: header(file, len(probes), typed), Depth: -1})
	return coverage.Apply(src, this.edits), probes
}

// constantsFor maps how a file may name each exported constant whose
// value is a number to its symbol id: NAME in its own file and where
// imported by name, and alias.NAME where its module is imported whole.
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
		switch {
		case bound.file == nil:
		case bound.imported == "*":
			for _, name := range bound.file.exportedNames() {
				if id := bound.file.export(name, map[string]bool{}); constant(id) {
					result[local+"."+name] = id
				}
			}
		default:
			if id := bound.file.export(bound.imported, map[string]bool{}); constant(id) {
				result[local] = id
			}
		}
	}

	return result
}

// flow reports whether a JavaScript file holds Flow types, which read as
// TypeScript's do: its leading comment says @flow.
func flow(src []byte) bool {
	return bytes.Contains(src[:min(len(src), 2048)], []byte("@flow"))
}
