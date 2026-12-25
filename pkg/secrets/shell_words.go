package secrets

import (
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"
)

// Private-use characters stand in the text of a word for what is no text of the
// command. inert takes them out of the command itself, so it cannot write them.
const (
	// computed is what the shell works out when the command runs.
	computed = "\uE000"
	// fieldBreak is where an unquoted expansion splits a word.
	fieldBreak = "\uE001"
	// carriageReturn is an ordinary character to bash, but a blank to the parser.
	carriageReturn = '\uE002'
	// firstHeld numbers the parts of a word that braces cannot split.
	firstHeld = 0xF0000
)

func inert(r rune) rune {
	switch {
	case r == '\r':
		return carriageReturn
	case unicode.Is(unicode.Co, r):
		return 'x'
	}
	return r
}

// words are the arguments one word of the script becomes: braces make several
// of it, and an unquoted expansion splits.
func (r *commandReader) words(word *syntax.Word) []string {
	var text strings.Builder
	var held []string
	for _, part := range word.Parts {
		if literal, ok := part.(*syntax.Lit); ok {
			text.WriteString(literal.Value)
			continue
		}
		text.WriteRune(rune(firstHeld + len(held))) // #nosec G115 -- a command has at most 4096 parts.
		held = append(held, r.part(part, unquoted))
	}
	var out []string
	for _, alternative := range r.braces(text.String()) {
		joined := r.fill(alternative, held)
		if !strings.Contains(joined, fieldBreak) {
			out = append(out, joined)
			continue
		}
		out = append(out, strings.FieldsFunc(joined, func(c rune) bool { return string(c) == fieldBreak })...)
	}
	return out
}

// fill removes the escapes of the literal text and puts the held parts back.
func (r *commandReader) fill(text string, held []string) string {
	var out strings.Builder
	escaped := false
	for _, char := range text {
		value := string(char)
		switch index := int(char) - firstHeld; {
		case index >= 0 && index < len(held):
			value = held[index]
		case char == '\\' && !escaped:
			escaped = true
			continue
		}
		escaped = false
		if !r.spend(len(value)) {
			return ""
		}
		out.WriteString(value)
	}
	return out.String()
}

var braceSequence = regexp.MustCompile(`^(-?[0-9]+|[A-Za-z])\.\.(?:-?[0-9]+|[A-Za-z])(?:\.\.-?[0-9]+)?$`)

// braces is the brace expansion of a word; of {a..z} it takes the first.
func (r *commandReader) braces(text string) []string {
	if !r.spend(len(text)) {
		return nil
	}
	for at := 0; at < len(text); at++ {
		if text[at] == '\\' {
			at++
			continue
		}
		if text[at] != '{' {
			continue
		}
		choices, end := braceChoices(text[at+1:])
		if len(choices) == 1 {
			sequence := braceSequence.FindStringSubmatch(choices[0])
			if sequence == nil {
				continue
			}
			choices = sequence[1:]
		}
		if len(choices) == 0 {
			continue
		}
		var out []string
		for _, choice := range choices {
			for _, tail := range r.braces(choice + text[at+1+end:]) {
				out = append(out, text[:at]+tail)
			}
		}
		return out
	}
	return []string{text}
}

// braceChoices splits what follows a { at its commas and says where the } ends.
// Like bash it takes a } before any comma for text.
func braceChoices(text string) (choices []string, end int) {
	depth, from := 0, 0
	for at := 0; at < len(text); at++ {
		switch text[at] {
		case '\\':
			at++
		case '{':
			depth++
		case ',':
			if depth == 0 {
				choices = append(choices, text[from:at])
				from = at + 1
			}
		case '}':
			if depth == 0 && len(choices) == 0 && !braceSequence.MatchString(text[:at]) {
				continue
			}
			if depth == 0 {
				return append(choices, text[from:at]), at + 1
			}
			depth--
		}
	}
	return nil, 0
}

type quoting int

const (
	unquoted     quoting = iota
	inAssignment         // behind =: escapes as in a bare word, but no splitting
	inQuotes
	inDocument
	inLiteralDocument // its end sign was quoted
)

// joined is the text of a word where nothing splits it: in quotes, behind = or
// in a here-document.
func (r *commandReader) joined(word *syntax.Word, how quoting) string {
	if word == nil {
		return ""
	}
	return r.parts(word.Parts, how)
}

func (r *commandReader) parts(parts []syntax.WordPart, how quoting) string {
	var out strings.Builder
	for _, part := range parts {
		value := r.part(part, how)
		if !r.spend(len(value)) {
			return ""
		}
		out.WriteString(value)
	}
	return out.String()
}

func (r *commandReader) part(part syntax.WordPart, how quoting) string {
	value := computed
	switch part := part.(type) {
	case *syntax.Lit:
		return unescape(part.Value, how)
	case *syntax.SglQuoted:
		if part.Dollar {
			return unescapeANSI(part.Value, ansiEscape)
		}
		return part.Value
	case *syntax.DblQuoted:
		return r.parts(part.Parts, inQuotes)
	case *syntax.ExtGlob:
		return part.Op.String() + part.Pattern.Value + ")"
	case *syntax.CmdSubst:
		value = r.echoed(part)
	case *syntax.ParamExp:
		value = r.expansion(part, how)
	}
	if how == unquoted && strings.ContainsAny(value, r.separators) {
		return strings.Map(func(c rune) rune {
			if strings.ContainsRune(r.separators, c) {
				return []rune(fieldBreak)[0]
			}
			return c
		}, value)
	}
	return value
}

func unescape(text string, how quoting) string {
	if how == inLiteralDocument || !strings.Contains(text, `\`) {
		return text
	}
	var out strings.Builder
	for at := 0; at < len(text); at++ {
		if text[at] == '\\' && at+1 < len(text) {
			switch next := text[at+1]; {
			case next == '\n':
				at++
				continue
			case how <= inAssignment, strings.IndexByte("$`\\", next) >= 0, how == inQuotes && next == '"':
				at++
			}
		}
		out.WriteByte(text[at])
	}
	return out.String()
}

// expansion is what a variable stands for, as far as the script itself says so:
// its own assignment or the text the expansion falls back to.
//
//nolint:gocyclo // One case per operator of an expansion.
func (r *commandReader) expansion(p *syntax.ParamExp, how quoting) string {
	if p.Param == nil || p.Excl || p.Length || p.Width || p.Names != 0 {
		return computed
	}
	value := r.known[p.Param.Value]
	if p.Repl != nil && p.Repl.With != nil {
		if with := r.joined(p.Repl.With, how); with != "" {
			value += computed + with
		}
	}
	if p.Exp != nil && p.Exp.Word != nil {
		switch p.Exp.Op {
		case syntax.AlternateUnset, syntax.AlternateUnsetOrNull:
			value = r.joined(p.Exp.Word, how)
		case syntax.AssignUnset, syntax.AssignUnsetOrNull:
			if value == "" {
				value = r.joined(p.Exp.Word, how)
				r.learn(p.Param.Value, value)
			}
		case syntax.DefaultUnset, syntax.DefaultUnsetOrNull:
			if value == "" {
				value = r.joined(p.Exp.Word, how)
			}
		}
	}
	if value == "" {
		return computed
	}
	return value
}

// learn keeps what the script assigns to a variable. A later value that is
// worked out does not replace a written one, because either can be in force.
func (r *commandReader) learn(name, value string) {
	if value == "" || strings.Trim(value, computed) == "" {
		return
	}
	r.known[name] = value
	if name == "IFS" {
		r.separators += value
	}
}

// echoed is the output of $(echo …) and $(printf …), which is no more than text.
func (r *commandReader) echoed(substitution *syntax.CmdSubst) string {
	if len(substitution.Stmts) != 1 || len(substitution.Stmts[0].Redirs) > 0 {
		return computed
	}
	call, ok := substitution.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) < 2 {
		return computed
	}
	var words []string
	for _, arg := range call.Args {
		words = append(words, r.words(arg)...)
	}
	if len(words) == 0 || !writes(path.Base(words[0])) {
		return computed
	}
	text, _ := r.written(path.Base(words[0]), words)
	return strings.TrimRight(text, "\n")
}

func writes(program string) bool { return program == "echo" || program == "printf" }

var directive = regexp.MustCompile(`%%|%\([^)]*\)T|%[-+ #0']*(?:\*|[0-9]+)?(?:\.(?:\*|[0-9]*))?[a-zA-Z]`)

// written is what echo or printf prints, and where among its words the format
// of printf stands.
//
//nolint:gocyclo // echo and printf as bash carries them out.
func (r *commandReader) written(program string, words []string) (text string, format int) {
	first := 1
	if program == "echo" {
		for first < len(words) && echoOption.MatchString(words[first]) {
			first++
		}
		text = strings.Join(words[first:], " ")
		if !r.spend(2 * len(text)) {
			return "", 0
		}
		return withEscapes(text), 0
	}
	if len(words) > 2 && words[1] == "-v" {
		first = 3
	} else if len(words) > 1 && words[1] == "--" {
		first = 2
	}
	if first >= len(words) {
		return "", 0
	}
	form, args := unescapeANSI(words[first], ansiEscape), words[first+1:]
	var out strings.Builder
	for {
		before := len(args)
		line := directive.ReplaceAllStringFunc(form, func(sign string) string {
			if sign == "%%" {
				return "%"
			}
			if len(args) == 0 {
				return ""
			}
			value := args[0]
			args = args[1:]
			return value
		})
		if !r.spend(len(line) + len(form)) {
			return "", 0
		}
		out.WriteString(line)
		if len(args) == 0 || len(args) == before {
			break
		}
	}
	text = withEscapes(out.String())
	if len(words) > first+1 && strings.Trim(words[first], computed) == "" {
		// Without its quotes an empty variable is no argument.
		behind, _ := r.written(program, words[first:])
		text += "\n" + behind
	}
	return text, first
}

// withEscapes adds the reading in which echo -e and %b resolve their escapes.
func withEscapes(text string) string {
	if plain := unescapeANSI(text, echoEscape); plain != text {
		return text + "\n" + plain
	}
	return text
}

var (
	echoOption = regexp.MustCompile(`^-[neE]+$`)
	ansiEscape = regexp.MustCompile(`(?s)\\(?:x[0-9a-fA-F]{1,2}|u[0-9a-fA-F]{1,4}|U[0-9a-fA-F]{1,8}|[0-7]{1,3}|c.|.)`)
	echoEscape = regexp.MustCompile(`(?s)\\(?:x[0-9a-fA-F]{1,2}|u[0-9a-fA-F]{1,4}|U[0-9a-fA-F]{1,8}|0[0-7]{0,3}|[1-7][0-7]{0,2}|.)`)
)

// unescapeANSI resolves the escapes of $'…' and of a printf format.
func unescapeANSI(text string, escapes *regexp.Regexp) string {
	if !strings.Contains(text, `\`) {
		return text
	}
	return escapes.ReplaceAllStringFunc(text, func(escape string) string {
		digits, base := escape[2:], 16
		switch kind := escape[1]; {
		case strings.IndexByte("xuU", kind) >= 0 && digits != "":
		case kind >= '0' && kind <= '7':
			digits, base = escape[1:], 8
		case kind == 'n':
			return "\n"
		case kind == 't':
			return "\t"
		case strings.IndexByte(`\'"?`, kind) >= 0:
			return escape[1:]
		case strings.IndexByte("abcefvrE", kind) >= 0:
			return string(carriageReturn) // a control character, no blank to a shell
		default:
			return escape
		}
		code, err := strconv.ParseInt(digits, base, 32)
		if err != nil {
			return escape
		}
		return string(inert(rune(code)))
	})
}
