package tui

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

type field struct {
	value   string
	cursor  int
	invalid bool
}

func (f *field) set(s string) { f.value, f.cursor, f.invalid = s, len(s), false }

func (f *field) edit(k tea.KeyMsg) {
	s := f.value
	i := f.cursor
	prev := func() int {
		_, n := utf8.DecodeLastRuneInString(s[:i])
		return i - n
	}
	next := func() int {
		_, n := utf8.DecodeRuneInString(s[i:])
		return i + n
	}
	switch k.Type {
	case tea.KeyHome, tea.KeyCtrlA:
		f.cursor = 0
	case tea.KeyEnd, tea.KeyCtrlE:
		f.cursor = len(s)
	case tea.KeyLeft:
		f.cursor = prev()
	case tea.KeyRight:
		f.cursor = next()
	case tea.KeyBackspace:
		f.cursor = prev()
		f.value, f.invalid = s[:f.cursor]+s[i:], false
	case tea.KeyDelete:
		f.value, f.invalid = s[:i]+s[next():], false
	case tea.KeyCtrlU:
		f.set("")
	case tea.KeyRunes, tea.KeySpace:
		if k.Alt {
			return
		}
		text := string(k.Runes)
		if k.Type == tea.KeySpace {
			text = " "
		}
		// Reject a multiline or control-bearing paste instead of rewriting its path.
		for _, r := range text {
			if terminalControl(r) {
				f.invalid = true
				return
			}
		}
		f.value, f.invalid = s[:i]+text+s[i:], false
		f.cursor += len(text)
	}
}

func (f field) display(width int) string {
	prefix := safeText(f.value[:f.cursor])
	suffix := safeText(f.value[f.cursor:])
	// Keep the insertion point in view even for a path wider than the terminal.
	if n := ansi.StringWidth(prefix); width > 1 && n > width/2 {
		prefix = "…" + ansi.Cut(prefix, n-width/2+1, n)
	}
	return prefix + "│" + suffix
}

func terminalControl(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

func safeText(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, terminalControl) < 0 {
		return s
	}
	var b strings.Builder
	for len(s) != 0 {
		r, n := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[0])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case terminalControl(r):
			switch {
			case r < 128:
				fmt.Fprintf(&b, `\x%02x`, r)
			case r <= 0xffff:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteString(s[:n])
		}
		s = s[n:]
	}
	return b.String()
}
