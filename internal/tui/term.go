package tui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// term owns the controlling terminal: raw mode through stty (standard library only), the alternate screen, and a
// key reader that can be paused while another program (hc attach) has the terminal.
type term struct {
	saved string
	keys  chan key

	mu      sync.Mutex
	paused  bool
	reading bool
	idle    *sync.Cond
}

func stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func openTerm() (*term, error) {
	saved, err := stty("-g")
	if err != nil {
		return nil, errors.New("inkwell needs a terminal; use a subcommand instead (inkwell help)")
	}
	t := &term{saved: saved, keys: make(chan key, 64)}
	t.idle = sync.NewCond(&t.mu)
	if err := t.enter(); err != nil {
		return nil, err
	}
	go t.read()
	return t, nil
}

// enter puts the terminal in raw mode. "min 0 time 1" makes a read return after 100 ms with nothing, so the reader can
// notice a pause instead of stealing keys from an attached program.
func (t *term) enter() error {
	if _, err := stty("-icanon", "-echo", "-isig", "-ixon", "-icrnl", "min", "0", "time", "1"); err != nil {
		return fmt.Errorf("stty: %w", err)
	}
	os.Stdout.WriteString("\x1b[?1049h\x1b[?2004h\x1b[?25l\x1b[H\x1b[2J")
	return nil
}

func (t *term) leave() {
	os.Stdout.WriteString("\x1b[?2004l\x1b[?25h\x1b[?1049l")
	_, _ = stty(t.saved)
}

// suspend stops reading keys and gives the terminal back in its original mode.
func (t *term) suspend() {
	t.mu.Lock()
	t.paused = true
	for t.reading {
		t.idle.Wait()
	}
	t.mu.Unlock()
	t.leave()
}

func (t *term) resume() error {
	err := t.enter()
	t.mu.Lock()
	t.paused = false
	t.idle.Broadcast()
	t.mu.Unlock()
	return err
}

func (t *term) close() {
	t.suspend()
}

func (t *term) read() {
	var p parser
	buf := make([]byte, 4096)
	for {
		t.mu.Lock()
		for t.paused {
			t.idle.Wait()
		}
		t.reading = true
		t.mu.Unlock()

		n, err := os.Stdin.Read(buf)

		t.mu.Lock()
		t.reading = false
		t.idle.Broadcast()
		t.mu.Unlock()

		if n > 0 {
			for _, k := range p.feed(buf[:n]) {
				t.keys <- k
			}
		} else {
			// Nothing for 100 ms: a lone ESC is the Esc key, not the start of a sequence.
			for _, k := range p.flush() {
				t.keys <- k
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func size() (rows, cols int) {
	out, err := stty("size")
	if err == nil {
		if _, err := fmt.Sscanf(out, "%d %d", &rows, &cols); err == nil && rows > 0 && cols > 0 {
			return rows, cols
		}
	}
	return 24, 80
}

// Key kinds.
const (
	keyRune = iota
	keyEnter
	keyBackspace
	keyDelete
	keyTab
	keyBacktab
	keyUp
	keyDown
	keyLeft
	keyRight
	keyHome
	keyEnd
	keyEsc
	keyCtrl
	keyPaste
)

type key struct {
	kind int
	r    rune   // keyRune: the rune; keyCtrl: the letter ('c' for ctrl+c)
	text string // keyPaste
}

// parser turns terminal input bytes into keys. It keeps an unfinished escape sequence or UTF-8 rune for the next feed.
type parser struct {
	pending []byte
	paste   *strings.Builder
}

func (p *parser) feed(b []byte) []key {
	p.pending = append(p.pending, b...)
	var out []key
	for len(p.pending) > 0 {
		if p.paste != nil {
			i := strings.Index(string(p.pending), "\x1b[201~")
			if i < 0 {
				// Keep a possible partial end marker for the next feed.
				keep := 0
				for k := 1; k < 6 && k <= len(p.pending); k++ {
					if strings.HasPrefix("\x1b[201~", string(p.pending[len(p.pending)-k:])) {
						keep = k
					}
				}
				p.paste.Write(p.pending[:len(p.pending)-keep])
				p.pending = p.pending[len(p.pending)-keep:]
				return out
			}
			p.paste.Write(p.pending[:i])
			out = append(out, key{kind: keyPaste, text: p.paste.String()})
			p.paste = nil
			p.pending = p.pending[i+6:]
			continue
		}
		k, n, ok := p.one()
		if !ok {
			break
		}
		p.pending = p.pending[n:]
		if k != nil {
			out = append(out, *k)
		}
	}
	return out
}

// flush ends a lone ESC (or any stuck partial sequence) when no more input came.
func (p *parser) flush() []key {
	if p.paste != nil || len(p.pending) == 0 {
		return nil
	}
	var out []key
	if p.pending[0] == 0x1b {
		out = append(out, key{kind: keyEsc})
	}
	p.pending = nil
	return out
}

// one parses one key from the front of pending. ok is false when more bytes are needed.
func (p *parser) one() (*key, int, bool) {
	b := p.pending
	c := b[0]
	switch {
	case c == 0x1b:
		if len(b) == 1 {
			return nil, 0, false
		}
		if b[1] == '[' || b[1] == 'O' {
			end := -1
			for i := 2; i < len(b); i++ {
				if b[i] >= 0x40 && b[i] <= 0x7e {
					end = i
					break
				}
			}
			if end < 0 {
				return nil, 0, false
			}
			seq := string(b[2 : end+1])
			n := end + 1
			switch seq {
			case "A":
				return &key{kind: keyUp}, n, true
			case "B":
				return &key{kind: keyDown}, n, true
			case "C":
				return &key{kind: keyRight}, n, true
			case "D":
				return &key{kind: keyLeft}, n, true
			case "H", "1~", "7~":
				return &key{kind: keyHome}, n, true
			case "F", "4~", "8~":
				return &key{kind: keyEnd}, n, true
			case "3~":
				return &key{kind: keyDelete}, n, true
			case "Z":
				return &key{kind: keyBacktab}, n, true
			case "200~":
				p.paste = &strings.Builder{}
				return nil, n, true
			}
			return nil, n, true // unknown sequence: drop it
		}
		return &key{kind: keyEsc}, 1, true
	case c == '\r' || c == '\n':
		return &key{kind: keyEnter}, 1, true
	case c == '\t':
		return &key{kind: keyTab}, 1, true
	case c == 0x7f || c == 0x08:
		return &key{kind: keyBackspace}, 1, true
	case c < 0x20:
		return &key{kind: keyCtrl, r: rune('a' + c - 1)}, 1, true
	}
	if !utf8.FullRune(b) {
		return nil, 0, false
	}
	r, n := utf8.DecodeRune(b)
	return &key{kind: keyRune, r: r}, n, true
}

// runeWidth is the number of columns r takes: 2 for East Asian wide and emoji, 0 for combining marks.
func runeWidth(r rune) int {
	switch {
	case r == 0 || unicode.Is(unicode.Mn, r) || r == 0x200d:
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf && r != 0x303f, r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func textWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-_]`)

// clean makes text safe to draw: escape sequences removed, tabs expanded, other control characters dropped.
func clean(s string) string {
	s = ansi.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// wrap breaks text into lines of at most width columns.
func wrap(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	var out []string
	for _, para := range strings.Split(clean(s), "\n") {
		var line strings.Builder
		w := 0
		for _, r := range para {
			rw := runeWidth(r)
			if w+rw > width {
				out = append(out, line.String())
				line.Reset()
				w = 0
			}
			line.WriteRune(r)
			w += rw
		}
		out = append(out, line.String())
	}
	return out
}

// fit cuts s to width columns, keeping escape sequences intact and not counting them.
func fit(s string, width int) string {
	var b strings.Builder
	w := 0
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			// fast path below
		} else if loc := ansi.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
			b.WriteString(s[i : i+loc[1]])
			i += loc[1]
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		rw := runeWidth(r)
		if w+rw > width {
			break
		}
		b.WriteRune(r)
		w += rw
		i += n
	}
	return b.String() + "\x1b[0m"
}
