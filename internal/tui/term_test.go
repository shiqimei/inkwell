package tui

import (
	"strings"
	"testing"
)

func kinds(keys []key) []int {
	var out []int
	for _, k := range keys {
		out = append(out, k.kind)
	}
	return out
}

func TestParserSplitsSequencesAcrossReads(t *testing.T) {
	var p parser
	if got := p.feed([]byte("\x1b[")); len(got) != 0 {
		t.Fatalf("partial CSI produced %v", got)
	}
	got := p.feed([]byte("Aa\r"))
	if k := kinds(got); len(k) != 3 || k[0] != keyUp || k[1] != keyRune || k[2] != keyEnter {
		t.Fatalf("keys = %+v", got)
	}
	// A CJK rune split across reads.
	b := []byte("列")
	if got := p.feed(b[:1]); len(got) != 0 {
		t.Fatal("partial rune produced a key")
	}
	if got := p.feed(b[1:]); len(got) != 1 || got[0].r != '列' {
		t.Fatalf("rune = %+v", got)
	}
}

func TestParserPasteAndEsc(t *testing.T) {
	var p parser
	got := p.feed([]byte("\x1b[200~line one\nline two\x1b[20"))
	if len(got) != 0 {
		t.Fatalf("paste ended early: %+v", got)
	}
	got = p.feed([]byte("1~x"))
	if len(got) != 2 || got[0].kind != keyPaste || got[0].text != "line one\nline two" || got[1].r != 'x' {
		t.Fatalf("paste = %+v", got)
	}
	if got := p.feed([]byte("\x1b")); len(got) != 0 {
		t.Fatal("lone ESC emitted before the timeout")
	}
	if got := p.flush(); len(got) != 1 || got[0].kind != keyEsc {
		t.Fatalf("flush = %+v", got)
	}
	got = p.feed([]byte{0x03})
	if len(got) != 1 || got[0].kind != keyCtrl || got[0].r != 'c' {
		t.Fatalf("ctrl+c = %+v", got)
	}
}

func TestWidths(t *testing.T) {
	if w := textWidth("ab列表"); w != 6 {
		t.Fatalf("width = %d", w)
	}
	lines := wrap("列表刷新太慢", 5)
	if len(lines) != 3 || lines[0] != "列表" {
		t.Fatalf("wrap = %q", lines)
	}
	got := fit("\x1b[1mhello\x1b[0m world", 7)
	if !strings.HasPrefix(got, "\x1b[1mhello\x1b[0m w") || strings.Contains(got, "wo") {
		t.Fatalf("fit = %q", got)
	}
	if c := clean("a\x1b[31mb\tc\x07"); c != "ab    c" {
		t.Fatalf("clean = %q", c)
	}
}

func TestRowCutsAtWidth(t *testing.T) {
	r := &row{max: 5}
	r.add("", "列表刷新")
	if r.w != 4 {
		t.Fatalf("w = %d", r.w)
	}
	r.add("", "ab")
	if r.w != 5 {
		t.Fatalf("w = %d", r.w)
	}
}
