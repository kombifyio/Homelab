package secrets

import (
	"regexp"
	"strings"
)

// expressions are the tools that take a search expression, in which a name and a
// sign after it are no credential. Each keeps of the words behind the tool what
// can still carry one: what it runs, and what it writes.
var expressions = map[string]func(words []string) []string{
	"grep": searched, "egrep": searched, "fgrep": searched, "zgrep": searched, "ag": searched, "rg": ripgrepWords,
	"sed": sedWords, "awk": awkWords, "gawk": awkWords, "mawk": awkWords, "jq": jqWords,
	"find": findWords, "git": gitWords, "journalctl": journalWords,
}

func searched([]string) []string { return nil }

func ripgrepWords(words []string) []string {
	for index, word := range words {
		if strings.HasPrefix(word, "--pre") || strings.HasPrefix(word, "--hostname-bin") {
			return words[index:]
		}
	}
	return nil
}

func gitWords(words []string) []string {
	if len(words) > 0 && words[0] == "grep" {
		return nil
	}
	return words
}

func journalWords(words []string) []string { return without(words, "-g", "--grep") }

func findWords(words []string) []string {
	return without(words, "-name", "-iname", "-path", "-ipath", "-wholename", "-iwholename", "-regex", "-iregex", "-lname", "-ilname")
}

// without drops the values of the options that take a pattern.
func without(words []string, options ...string) []string {
	var kept []string
	for index := 0; index < len(words); index++ {
		kept = append(kept, words[index])
		for _, name := range options {
			if words[index] == name {
				index++
				break
			}
			if strings.HasPrefix(name, "--") && strings.HasPrefix(words[index], name+"=") {
				kept[len(kept)-1] = name
			}
		}
	}
	return kept
}

var (
	sedOption = regexp.MustCompile(`^(?:-[a-zA-Z]*e|--expression=)`)
	// sedGroup is what a replacement takes over from the text it found.
	sedGroup = regexp.MustCompile(`\\[0-9]|&`)
	// mask is what somebody writes to hide a value.
	mask       = regexp.MustCompile(`(?i)=+[ "']*(?:\*+|x{3,}|\[?(?:redacted|hidden|masked|removed)\]?|<[^<>]*>)`)
	searchName = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_.-]*)["'\\)]*(?:\\s\*?|[ \t*])*\\?[=:]`)
)

func sedWords(words []string) []string {
	kept := make([]string, 0, len(words))
	for _, word := range words {
		kept = append(kept, sedText(word[len(sedOption.FindString(word)):]))
	}
	return kept
}

// sedText is a sed script without the expressions it only searches for: what it
// inserts, runs and replaces stays.
//
//nolint:gocyclo // One pass over a sed script, a case per command.
func sedText(script string) string {
	var out strings.Builder
	start := true // where a command or its address can begin
	for at := 0; at < len(script); {
		c := script[at]
		custom := c == '\\' && at+1 < len(script) && script[at+1] != '\n'
		switch {
		case start && (c == '/' || custom):
			if custom {
				at++
			}
			_, end := delimited(script, at+1, script[at])
			if end < 0 {
				return out.String() + script[at:]
			}
			at = end
		case start && c == 's' && at+1 < len(script):
			search, middle := delimited(script, at+2, script[at+1])
			replacement, end := "", -1
			if middle >= 0 {
				replacement, end = delimited(script, middle, script[at+1])
			}
			if end < 0 {
				return out.String() + script[at:]
			}
			out.WriteString("\n" + replaced(search, replacement) + "\n")
			at, start = end, false
		case start && strings.IndexByte("aice", c) >= 0:
			line, _, _ := strings.Cut(script[at+1:], "\n")
			out.WriteString("\n" + strings.TrimLeft(line, `\ `))
			at += 1 + len(line)
		default:
			out.WriteByte(c)
			start = strings.IndexByte(";{}\n", c) >= 0 || start && strings.IndexByte("0123456789$,~+!I \t", c) >= 0
			at++
		}
	}
	return out.String()
}

// delimited is the text up to the next delimiter that is not escaped, and where
// it goes on behind it, or -1.
func delimited(text string, from int, delimiter byte) (string, int) {
	for at := from; at < len(text); at++ {
		switch text[at] {
		case '\\':
			at++
		case delimiter:
			return text[from:at], at + 1
		}
	}
	return "", -1
}

// replaced is a replacement as it will stand in the file: a name taken over from
// the text it replaces is written in, and a mask is no value.
func replaced(search, replacement string) string {
	if name := searchName.FindStringSubmatch(search); name != nil && sedGroup.MatchString(replacement) {
		first := sedGroup.FindStringIndex(replacement)
		replacement = replacement[:first[0]] + name[1] + "=" + replacement[first[1]:]
	}
	return mask.ReplaceAllString(sedGroup.ReplaceAllString(replacement, computed), "=")
}

var awkJoined = regexp.MustCompile(`"\s+"`)

// awkWords are the texts in an awk program. One that runs commands is taken as a
// whole, because a quote in an expression can turn its texts inside out.
func awkWords(words []string) []string {
	var kept []string
	for _, word := range words {
		runs := strings.Contains(word, "system") || strings.Contains(word, "getline") || strings.Contains(word, "|")
		for index, text := range strings.Split(strings.ReplaceAll(awkJoined.ReplaceAllString(word, ""), `\"`, "'"), `"`) {
			if runs || index%2 == 1 {
				kept = append(kept, text)
			}
		}
	}
	return kept
}

var jqValue = regexp.MustCompile(`([A-Za-z0-9_-]+)["'\])]*\s*(?::|\|?=)\s*"((?:[^"\\]|\\.)*)"`)

var jqFilled = regexp.MustCompile(`\\\([^()]*\)`)

// jqWords are the values a jq filter writes, as NAME=value. A comparison is none.
func jqWords(words []string) []string {
	var kept []string
	for index, word := range words {
		if (word == "--arg" || word == "--argjson") && index+2 < len(words) {
			kept = append(kept, words[index+1]+"="+words[index+2])
		}
		for _, value := range jqValue.FindAllStringSubmatch(jqFilled.ReplaceAllString(word, computed), -1) {
			kept = append(kept, value[1]+"="+value[2])
		}
	}
	return kept
}
