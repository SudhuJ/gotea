package tools

import (
	"fmt"
	"strings"
)

// Small models often reproduce a snippet almost exactly: right words, wrong
// whitespace (spaces for tabs, one blank line for two). An exact-match-only
// edit tool turns that into a loop of failed retries. findLoose matches
// line by line ignoring indentation, trailing spaces and blank lines, and
// accepts the result only when it is unique.

type lineRef struct {
	norm   string
	idx    int // index into the original line slice
	indent string
}

func splitLines(s string) []string { return strings.Split(s, "\n") }

func nonBlank(lines []string) []lineRef {
	var out []lineRef
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		out = append(out, lineRef{norm: strings.Join(strings.Fields(t), " "), idx: i, indent: leadingWS(l)})
	}
	return out
}

func leadingWS(s string) string { return s[:len(s)-len(strings.TrimLeft(s, " \t"))] }

type looseMatch struct {
	startLine, endLine int // inclusive range of content lines
	indents            map[string]string
}

// findLoose returns all whitespace-insensitive matches of old in content.
func findLoose(content, old string) []looseMatch {
	cl := splitLines(content)
	c, o := nonBlank(cl), nonBlank(splitLines(old))
	if len(o) == 0 {
		return nil
	}
	var out []looseMatch
	for i := 0; i+len(o) <= len(c); i++ {
		ok := true
		for j := range o {
			if c[i+j].norm != o[j].norm {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		// Map old_string indentation to the file's, per matched line.
		ind := map[string]string{}
		for j := range o {
			if _, seen := ind[o[j].indent]; !seen {
				ind[o[j].indent] = c[i+j].indent
			}
		}
		out = append(out, looseMatch{startLine: c[i].idx, endLine: c[i+len(o)-1].idx, indents: ind})
	}
	return out
}

// applyLoose replaces the matched lines with new, re-indenting new's lines
// with the file's indentation style where the mapping is known.
func applyLoose(content string, m looseMatch, newStr string) string {
	lines := splitLines(content)
	var repl []string
	for _, l := range splitLines(strings.TrimRight(newStr, "\n")) {
		ws := leadingWS(l)
		if fileWS, ok := m.indents[ws]; ok {
			l = fileWS + l[len(ws):]
		}
		repl = append(repl, l)
	}
	out := append([]string{}, lines[:m.startLine]...)
	out = append(out, repl...)
	out = append(out, lines[m.endLine+1:]...)
	return strings.Join(out, "\n")
}

// mismatchHint explains where old_string stops matching the file, so the
// model can fix its snippet instead of retrying the same one.
func mismatchHint(content, old string) string {
	c, o := nonBlank(splitLines(content)), nonBlank(splitLines(old))
	if len(o) == 0 {
		return ""
	}
	bestLen, bestAt := 0, -1
	for i := range c {
		n := 0
		for n < len(o) && i+n < len(c) && c[i+n].norm == o[n].norm {
			n++
		}
		if n > bestLen {
			bestLen, bestAt = n, i
		}
	}
	var b strings.Builder
	if bestLen == 0 {
		fmt.Fprintf(&b, "The first line of old_string (%q) does not appear in the file.", clip(o[0].norm))
	} else {
		fmt.Fprintf(&b, "old_string matches the file for %d line(s), then differs: old_string has %q", bestLen, clip(o[bestLen].norm))
		if bestAt+bestLen < len(c) {
			fmt.Fprintf(&b, " but the file has %q", clip(c[bestAt+bestLen].norm))
		} else {
			b.WriteString(" but the file ends there")
		}
		b.WriteString(".")
	}
	if len(o) > 8 {
		b.WriteString(" Use a much smaller old_string: only the few lines you are changing.")
	}
	return b.String()
}

func clip(s string) string {
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}

// exactStarts returns the 0-based line of each occurrence of old in content.
func exactStarts(content, old string) []int {
	var out []int
	for off := 0; ; {
		i := strings.Index(content[off:], old)
		if i < 0 {
			return out
		}
		out = append(out, strings.Count(content[:off+i], "\n"))
		off += i + max(len(old), 1)
	}
}

// ambiguityHint lists where an ambiguous old_string matches, with the
// nearest non-blank line above each match: the line a model needs to add to
// make it unique (e.g. "func Add" versus "func Sub" above the same
// "return a - b"). A bare "matches 2 places" led to identical retries.
func ambiguityHint(content string, starts []int) string {
	lines := splitLines(content)
	var b strings.Builder
	b.WriteString("Matches start at:")
	for i, s := range starts {
		if i == 5 {
			fmt.Fprintf(&b, " … and %d more", len(starts)-5)
			break
		}
		above := ""
		for j := s - 1; j >= 0; j-- {
			if t := strings.TrimSpace(lines[j]); t != "" {
				above = t
				break
			}
		}
		fmt.Fprintf(&b, "\n  line %d, below %q", s+1, above)
	}
	b.WriteString("\nStart old_string with the line above the one you mean, so it matches only once.")
	return b.String()
}
