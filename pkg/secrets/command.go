package secrets

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

// ErrCommandNotShowable refuses a command that carries a credential as text, or
// that cannot be read to its end to rule one out. The caller says how to write
// it instead.
var ErrCommandNotShowable = errors.New("the command carries a credential as text, and its receipt shows a command as it runs")

// ReceiptCommand is the form of a shell command a person reads in a receipt: the
// command itself, with every character that does not show itself written as its
// code point. Nothing is replaced or left out, because the receipt is what the
// owner has instead of a question before the command. A command that carries a
// recognized credential as text is therefore refused. A credential in a form
// nobody recognizes is shown.
func ReceiptCommand(command string) (string, error) {
	if !utf8.ValidString(command) || carriesCredential(command) {
		return "", ErrCommandNotShowable
	}
	return visible(command), nil
}

// carriesCredential reports a credential written out in the command, or a command
// that cannot be read to its end. It reads the words as bash joins them, so that
// quotes, escapes and continued lines inside a word make no difference.
func carriesCredential(command string) bool {
	r := &commandReader{known: map[string]string{"IFS": " \t\n"}, separators: " \t\n", budget: maxWork}
	command = strings.Map(inert, command)
	// The second time around the reader knows every assignment, also one behind
	// the place that uses it.
	for range 2 {
		r.seen, r.commands, r.texts = map[scriptText]bool{}, nil, nil
		r.script(command, true)
	}
	return r.refused || r.feedsPasswords()
}

const (
	// maxNesting bounds scripts inside words of scripts.
	maxNesting = 8
	// maxWork bounds the characters read for one command, whose braces and
	// variables can multiply it. A command of 4096 characters needs a tenth.
	maxWork = 1 << 19
)

// commandReader goes through a command and every script written inside it. What
// it cannot read to the end, it refuses.
type commandReader struct {
	refused bool
	budget  int
	depth   int
	seen    map[scriptText]bool

	// known are the values the script gives its variables, separators where bash
	// splits an unquoted one. overridden is set when a function takes the name of
	// a tool whose arguments are exempt.
	known      map[string]string
	separators string
	overridden bool

	// group numbers the pipeline or statement being read.
	group, groups int
	piped         bool
	certain       bool // the script being read runs as one
	fed           bool // the program of the statement runs what it reads
	commands      []simpleCommand
	texts         []passedText
}

type scriptText struct {
	text    string
	certain bool
}

type simpleCommand struct {
	words []string
	group int
	piped bool // it certainly runs in a pipeline
}

// passedText is what echo, printf or a here-document hands on.
type passedText struct {
	text  string
	group int
}

func (r *commandReader) spend(characters int) bool {
	r.budget -= characters + 1
	r.refused = r.refused || r.budget < 0
	return !r.refused
}

func (r *commandReader) refuseIf(carries bool) { r.refused = r.refused || carries }

// script reads a text as a shell script. Of one that is certain to run as such,
// bash's reading has to be ours, so a text we cannot parse is refused. Only a line
// that merely lacks its end is not, because bash runs nothing of it. The words of
// a text that is no complete script are looked at all the same.
func (r *commandReader) script(text string, certain bool) {
	if key := (scriptText{text, certain}); r.refused || r.seen[key] {
		return
	} else if r.seen[key] = true; r.depth >= maxNesting || !r.spend(len(text)) {
		r.refused = true
		return
	}
	// bash drops a continued line even inside $( and ${, where the parser does not.
	if whole := withoutContinuations(text); whole != text {
		r.script(whole, certain)
	}
	r.depth++
	defer func(outer bool) { r.depth, r.certain = r.depth-1, outer }(r.certain)
	r.certain = certain
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true))
	var statements []*syntax.Stmt
	err := parser.Stmts(strings.NewReader(text), func(statement *syntax.Stmt) bool {
		statements = append(statements, statement)
		return true
	})
	// Only now does every statement have the here-documents of its line.
	for _, statement := range statements {
		r.walk(statement, map[*syntax.Word]bool{})
	}
	if err != nil {
		r.refuseIf(certain && (!syntax.IsIncomplete(err) || strings.ContainsAny(text, "\n`$<")))
		r.loose(text)
	}
}

func withoutContinuations(text string) string {
	if !strings.Contains(text, "\\\n") {
		return text
	}
	var out strings.Builder
	for at := 0; at < len(text); at++ {
		if text[at] == '\\' && at+1 < len(text) {
			if at++; text[at] == '\n' {
				continue
			}
			out.WriteByte('\\')
		}
		out.WriteByte(text[at])
	}
	return out.String()
}

// loose reads a text that is no complete script by its words alone.
func (r *commandReader) loose(text string) {
	r.texts = append(r.texts, passedText{text, r.group})
	text = looseSigns.Replace(variable.ReplaceAllString(text, computed))
	for _, command := range strings.FieldsFunc(text, func(c rune) bool { return strings.ContainsRune(";|&\n(){}<>`", c) }) {
		if words := strings.Fields(command); len(words) > 0 {
			r.command(words)
		}
	}
}

var looseSigns = strings.NewReplacer(`"`, "", "'", "", `\`, "", "$(", computed+"(", "`", computed+"`")

// walk reads a statement and everything in it, down to the commands inside its
// words. The words that are accounted for as part of something else are taken.
func (r *commandReader) walk(root syntax.Node, taken map[*syntax.Word]bool) {
	type place struct {
		group int
		piped bool
	}
	var outer []place
	syntax.Walk(root, func(node syntax.Node) bool {
		if r.refused {
			return false
		}
		if node == nil {
			last := outer[len(outer)-1]
			outer, r.group, r.piped = outer[:len(outer)-1], last.group, last.piped
			return true
		}
		outer = append(outer, place{r.group, r.piped})
		r.node(node, taken)
		return true
	})
}

//nolint:gocyclo // One case per kind of shell syntax.
func (r *commandReader) node(node syntax.Node, taken map[*syntax.Word]bool) {
	switch node := node.(type) {
	case *syntax.Stmt:
		if !r.piped {
			r.groups++
			r.group = r.groups
		}
		pipe, ok := node.Cmd.(*syntax.BinaryCmd)
		r.fed = readsScript(node.Cmd)
		r.piped = r.piped || ok && (pipe.Op == syntax.Pipe || pipe.Op == syntax.PipeAll)
	case *syntax.ProcSubst:
		r.piped = true
		r.refuseIf(substHasHeredocAndSemicolon(node.Stmts))
	case *syntax.CmdSubst:
		// Bash 5.2 drops semicolons at or after a here-document inside $(...)
		// and <(...)/(>...), which can join later words onto an earlier command
		// differently from mvdan.cc/sh (ADR-0058). Refuse fail-closed.
		r.refuseIf(substHasHeredocAndSemicolon(node.Stmts))
	case *syntax.CoprocClause:
		// bash takes the first word for a name only before a compound command.
		_, simple := leftmost(node.Stmt).(*syntax.CallExpr)
		r.refuseIf(node.Name != nil && simple)
	case *syntax.Comment:
		r.data(node.Text, false)
	case *syntax.FuncDecl:
		r.overridden = r.overridden || node.Name == nil || slices.Contains(argumentTools, node.Name.Value) || expressions[node.Name.Value] != nil
	case *syntax.ForClause:
		if loop, ok := node.Loop.(*syntax.WordIter); ok {
			var items []string
			for _, item := range loop.Items {
				items = append(items, r.words(item)...)
			}
			r.learn(loop.Name.Value, strings.Join(items, fieldBreak))
		}
	case *syntax.ParamExp:
		takePatterns(node, taken)
		if node.Slice != nil {
			// syntax.Walk leaves these out.
			for _, bound := range []syntax.ArithmExpr{node.Slice.Offset, node.Slice.Length} {
				if bound != nil {
					r.walk(bound, taken)
				}
			}
		}
	case *syntax.BinaryTest:
		// [[ compares it with a pattern.
		if pattern, ok := node.Y.(*syntax.Word); ok && (node.Op == syntax.TsReMatch || node.Op == syntax.TsMatch || node.Op == syntax.TsNoMatch || node.Op == syntax.TsMatchShort) {
			taken[pattern] = true
		}
	case *syntax.ExtGlob:
		r.script(node.Pattern.Value, false)
	case *syntax.Assign:
		r.assign(node, taken)
	case *syntax.Redirect:
		r.redirect(node, taken)
	case *syntax.CallExpr:
		var words []string
		for _, arg := range node.Args {
			taken[arg] = true
			words = append(words, r.words(arg)...)
		}
		if len(words) > 0 {
			r.command(words)
		}
	case *syntax.Word:
		if !taken[node] {
			for _, word := range r.words(node) {
				r.data(word, true)
			}
		}
	}
}

// leftmost is the first command of a pipeline or list.
func leftmost(statement *syntax.Stmt) syntax.Command {
	for statement != nil {
		list, ok := statement.Cmd.(*syntax.BinaryCmd)
		if !ok {
			return statement.Cmd
		}
		statement = list.X
	}
	return nil
}

// substHasHeredocAndSemicolon reports whether a command or process substitution
// mixes a here-document with a semicolon at or after it (not crossing into
// nested substitutions, which are checked on their own visit).
func substHasHeredocAndSemicolon(stmts []*syntax.Stmt) bool {
	var firstHdoc uint
	hasHdoc := false
	var semicolons []uint
	for _, stmt := range stmts {
		syntax.Walk(stmt, func(n syntax.Node) bool {
			if n == nil {
				return true
			}
			switch n.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst:
				return false
			}
			switch typed := n.(type) {
			case *syntax.Redirect:
				if (typed.Op == syntax.Hdoc || typed.Op == syntax.DashHdoc) && typed.OpPos.IsValid() {
					off := typed.OpPos.Offset()
					if !hasHdoc || off < firstHdoc {
						firstHdoc = off
						hasHdoc = true
					}
				}
			case *syntax.Stmt:
				if typed.Semicolon.IsValid() {
					semicolons = append(semicolons, typed.Semicolon.Offset())
				}
			}
			return true
		})
	}
	if !hasHdoc {
		return false
	}
	for _, off := range semicolons {
		if off >= firstHdoc {
			return true
		}
	}
	return false
}

// takePatterns takes the words an expansion only searches for.
func takePatterns(p *syntax.ParamExp, taken map[*syntax.Word]bool) {
	if p.Repl != nil {
		taken[p.Repl.Orig] = true
	}
	if p.Exp != nil && p.Exp.Op >= syntax.RemSmallSuffix {
		taken[p.Exp.Word] = true
	}
}

func (r *commandReader) assign(assign *syntax.Assign, taken map[*syntax.Word]bool) {
	if assign.Name == nil || assign.Naked {
		return // the word of declare or export is read as any other
	}
	name, value := assign.Name.Value, r.joined(assign.Value, inAssignment)
	taken[assign.Value] = true
	if assign.Array != nil {
		var items []string
		for _, item := range assign.Array.Elems {
			if item.Value != nil {
				items = append(items, r.words(item.Value)...)
			}
		}
		value = strings.Join(items, fieldBreak)
	}
	counter := counts.MatchString(name) && (value == "0" || value == "1")
	r.refuseIf(!counter && carries(name, value))
	r.data(value, true)
	if assign.Append && r.spend(len(r.known[name])) {
		value = r.known[name] + value
	}
	r.learn(name, value)
}

func (r *commandReader) redirect(redirect *syntax.Redirect, taken map[*syntax.Word]bool) {
	var text string
	switch redirect.Op {
	case syntax.WordHdoc:
		text = r.joined(redirect.Word, inAssignment)
	case syntax.Hdoc, syntax.DashHdoc:
		if redirect.Hdoc == nil {
			return // it is empty
		}
		taken[redirect.Hdoc] = true
		how := inDocument
		for _, part := range redirect.Word.Parts {
			if literal, ok := part.(*syntax.Lit); !ok || strings.Contains(literal.Value, `\`) {
				how = inLiteralDocument
			}
		}
		text = r.joined(redirect.Hdoc, how)
		if redirect.Op == syntax.DashHdoc {
			text = leadingTabs.ReplaceAllString(text, "")
		}
	default:
		return
	}
	taken[redirect.Word] = true
	if r.fed {
		r.script(text, true)
	}
	r.passes(text)
	r.refuseIf(settingCarries(references(text)))
}

// readsScript reports a shell without a script of its own.
func readsScript(command syntax.Command) bool {
	call, ok := command.(*syntax.CallExpr)
	return ok && slices.ContainsFunc(call.Args, func(word *syntax.Word) bool {
		return slices.Contains(shells, path.Base(word.Lit()))
	}) && !slices.ContainsFunc(call.Args, func(word *syntax.Word) bool { return commandOption.MatchString(word.Lit()) })
}

var shells = []string{"sh", "bash", "dash", "ash"}

// counts names a counter or a switch, whose 0 or 1 is no credential.
var counts = regexp.MustCompile(`(?i)^(?:pass|(?:allow|disable|enable|force|has|keep|need|no|reset|show|skip|use|with)_\w+)$`)

var leadingTabs = regexp.MustCompile(`(?m)^\t+`)

// passes reads what a program gets to read, or a file to hold.
func (r *commandReader) passes(text string) {
	r.texts = append(r.texts, passedText{text, r.group})
	r.data(text, false)
}

// scriptSigns are in a text that can be a script of its own.
const scriptSigns = " \t\n;|&" + "\uE002"

// data reads a text no shell has to run: it looks for the forms a credential has
// anywhere, and for a script. The shell has resolved an argument, so a $ in it
// is no variable any more, unless the argument is a script again.
//
//nolint:gocyclo // Every form a credential has is asked for in one place.
func (r *commandReader) data(text string, argument bool) {
	if r.refused || text == "" || !r.spend(len(text)) {
		return
	}
	isScript, plain := strings.ContainsAny(text, scriptSigns), text
	if isScript || !argument {
		plain = references(text)
	}
	r.refuseIf(tokenCarries(text) || urlCarries(plain) || fieldCarries(plain) || headerLineCarries(plain) || sqlPasswordCarries(plain) || assignmentCarries(plain, false) ||
		argument && assignmentCarries(text, true))
	if !isScript {
		return
	}
	r.script(text, false)
	// -c'script', --command='script' and NAME='script'
	if len(text) > 2 && text[0] == '-' {
		r.script(text[2:], false)
	}
	if name, value, ok := strings.Cut(text, "="); ok && !strings.ContainsAny(name, scriptSigns) {
		r.script(value, false)
	}
}

// command reads one simple command, and once more as it is when a variable in one
// of its words is empty, as in my${X}sql.
func (r *commandReader) command(words []string) {
	r.arguments(words)
	bare := make([]string, len(words))
	for index, word := range words {
		bare[index] = withoutVariables(word)
	}
	if !slices.Equal(words, bare) {
		r.arguments(bare)
	}
}

// withoutVariables leaves only what is worked out for a whole word or value.
func withoutVariables(word string) string {
	if !strings.Contains(word, computed) || strings.Trim(word, computed) == "" {
		return word
	}
	parts := strings.Split(word, computed)
	out := parts[0]
	for _, part := range parts[1:] {
		if strings.HasSuffix(out, computed) || out != "" && strings.IndexByte("=:@/ \t\n\"'", out[len(out)-1]) >= 0 {
			out += computed
		}
		out += part
	}
	return out
}

// arguments reads the words of a command. Any of them can be a program that a
// program before it runs, so each is looked at as one.
//
//nolint:gocyclo // One pass over the words, so that none is looked at by fewer rules.
func (r *commandReader) arguments(words []string) {
	r.commands = append(r.commands, simpleCommand{words, r.group, r.piped && r.certain})
	r.refuseIf(slices.ContainsFunc(words, tokenCarries))
	at := programAt(words)
	if at >= 0 && !r.overridden {
		if exempt := expressions[path.Base(words[at])]; exempt != nil {
			words = slices.Concat(words[:at+1], exempt(words[at+1:]))
		}
	}
	words = slices.Clone(words)
	scripts := map[int]bool{}
	for index := 0; index < len(words) && r.spend(1); index++ {
		program, rest := path.Base(words[index]), words[index+1:]
		r.runs(program, index+1, rest, scripts)
		if writes(program) {
			r.prints(program, words[index:])
		}
		if certain, ok := scripts[index]; !ok {
			r.data(words[index], true)
		} else if certain {
			r.script(words[index], true)
		} else {
			r.data(words[index], false)
		}
		next := ""
		if len(rest) > 0 {
			next = rest[0]
		}
		r.refuseIf(!opensslSource(words, at, index) && optionCarries(words[index], next) || headerOptionCarries(words[index], next) || programCarries(program, rest))
	}
	if at >= 0 && at < len(words) && strings.ContainsAny(words[at], "*?[") {
		// bash looks for the program whose name fits.
		for _, program := range passwordPrograms {
			r.refuseIf(fits(words[at], program) && programCarries(program, words[at+1:]))
		}
	}
}

// runs marks the words behind a shell, or a program like one, that are a script:
// certain, or among others.
func (r *commandReader) runs(program string, first int, rest []string, scripts map[int]bool) {
	switch program {
	case "eval", "ssh", "watch":
		// They join their words into one script.
		for index := range rest {
			scripts[first+index] = false
		}
		r.script(strings.Join(rest, " "), program == "eval")
	case "trap":
		scripts[first] = true
	case "sh", "bash", "dash", "ash", "su", "runuser", "script", "flock", "sg":
		option := slices.IndexFunc(rest, func(word string) bool { return commandOption.MatchString(word) })
		if option < 0 {
			return
		}
		for option++; option < len(rest); option++ {
			if !strings.HasPrefix(rest[option], "-") && !strings.HasPrefix(rest[option], "+") {
				scripts[first+option] = true
				return
			}
		}
	}
}

var commandOption = regexp.MustCompile(`^(?:-[A-Za-z]*c[A-Za-z]*|--(?:session-)?command)$`)

// prints reads the output of echo or printf. The format of printf says nothing
// without its arguments, so it is looked at with them only.
func (r *commandReader) prints(program string, words []string) {
	text, format := r.written(program, words)
	r.passes(text)
	if format == 0 {
		return
	}
	words[format] = ""
	if words[1] == "-v" {
		r.refuseIf(carries(words[2], text))
		r.learn(words[2], text)
	}
}

// feedsPasswords reports a user:password pair written out in a script that runs
// chpasswd. In what chpasswd itself reads, the password may begin with a blank.
func (r *commandReader) feedsPasswords() bool {
	sets, groups := false, map[int]bool{}
	for _, command := range r.commands {
		if command.setsPasswords(r.overridden) {
			sets, groups[command.group] = true, true
		} else if at := programAt(command.words); at >= 0 && command.piped && strings.Contains(command.words[at], computed) {
			groups[command.group] = true // the server works out which program reads this
		}
	}
	return slices.ContainsFunc(r.texts, func(passed passedText) bool {
		reads := groups[passed.group]
		return (reads || sets) && slices.ContainsFunc(strings.Split(passed.text, "\n"), func(line string) bool {
			user, password, ok := strings.Cut(strings.TrimSpace(line), ":")
			return ok && user != "" && !strings.ContainsAny(user, " \t") && exposed(password) && (reads || !strings.HasPrefix(password, " "))
		})
	})
}

var (
	chpasswd = regexp.MustCompile(`(?:^|[\s/;|&("'=` + "`" + `])chpasswd(?:$|[\s;|&)"'<>` + "`" + `])`)
	lookUp   = regexp.MustCompile(`^-p?[vV]$`)
)

// setsPasswords reports a command that runs chpasswd, or may: only a program
// known to take its words as text does not.
func (c simpleCommand) setsPasswords(overridden bool) bool {
	if len(c.words) > 1 && c.words[0] == "command" && lookUp.MatchString(c.words[1]) {
		return false // it only says where the program is
	}
	if at := programAt(c.words); at >= 0 && !overridden {
		if slices.Contains(argumentTools, path.Base(c.words[at])) {
			return false
		}
		if fits(c.words[at], "chpasswd") {
			return true
		}
	}
	return slices.ContainsFunc(c.words, chpasswd.MatchString)
}

// maxMarks is how many marks may stand on one letter. Accents, vowel signs and
// tones need two; a longer stack can grow over the lines around it.
const maxMarks = 2

// blankSymbols count as printable but have an empty glyph: the Braille blank, the
// null notehead, two hieroglyph blanks and the Khitan filler.
const blankSymbols = "\u2800\U0001D159\U00013441\U00013442\U00016FE4"

// visible writes control characters, line breaks, direction marks and other
// characters without a glyph as ⟦U+000D⟧, and so every mark of a stack after the
// second. Letters of all scripts stay as they are. The bracket itself is written
// the same way, so the form cannot be imitated and can be turned back.
func visible(text string) string {
	var out strings.Builder
	marks := 0
	for _, r := range text {
		if unicode.In(r, unicode.Mn, unicode.Me) {
			marks++
		} else {
			marks = 0
		}
		if r != '⟦' && marks <= maxMarks && unicode.IsPrint(r) && !strings.ContainsRune(blankSymbols, r) && !unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			out.WriteRune(r)
			continue
		}
		fmt.Fprintf(&out, "⟦U+%04X⟧", r)
	}
	return out.String()
}
