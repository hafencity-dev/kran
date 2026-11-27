package workspace

import "strings"

// LeadingCd finds a plain `cd <dir>` at the very start of a shell command
// line, followed by the end, `&&`, `;` or a newline: the directory the
// command works in (SPEC §6.3). start and end are dir's place in text.
// A quoted, escaped or expanded word ($, ~, `, a glob) is not plain, and
// neither is a cd whose failure the line goes on past (`cd x || …`).
func LeadingCd(text string) (dir string, start, end int, ok bool) {
	i := len(text) - len(strings.TrimLeft(text, " \t"))
	if !strings.HasPrefix(text[i:], "cd") {
		return "", 0, 0, false
	}
	i += 2
	j := i + len(text[i:]) - len(strings.TrimLeft(text[i:], " \t"))
	if j == i {
		return "", 0, 0, false // "cdx", or a bare cd
	}
	k := j
	for k < len(text) && !strings.ContainsRune(" \t\n;&|<>()", rune(text[k])) {
		k++
	}
	word := text[j:k]
	if word == "" || strings.ContainsAny(word, "$~`*?[\\'\"{") {
		return "", 0, 0, false
	}
	rest := strings.TrimLeft(text[k:], " \t")
	switch {
	case rest == "", strings.HasPrefix(rest, "&&"), strings.HasPrefix(rest, ";"), strings.HasPrefix(rest, "\n"):
		return word, j, k, true
	}
	return "", 0, 0, false
}
