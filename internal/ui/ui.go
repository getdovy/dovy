// Package ui draws dovy's terminal output.
package ui

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	Bold   = "1"
	Dim    = "2"
	Red    = "31"
	Green  = "32"
	Yellow = "33"
	Cyan   = "36"
)

const maxWidth = 100

// Rows start at column 2, their details at 4; labels are 12 wide, so text starts at 15.
const (
	indent = "  "
	sub    = "    "
	label  = 12
)

// narrowest is the least room text is wrapped into.
const narrowest = 20

type UI struct {
	Out    io.Writer
	Color  bool
	Width  int
	Wrap   bool // on a terminal: long text continues under its column; logs keep whole lines
	Height int  // the terminal's rows; 0 when not a terminal
}

func New(f *os.File) *UI {
	tty := isTerminal(f)
	u := &UI{
		Out:   f,
		Color: tty && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb",
		Width: min(columns(f), maxWidth),
		Wrap:  tty && os.Getenv("TERM") != "dumb",
	}
	if u.Wrap {
		u.Height = lines(f)
	}
	u.Out = guarded{f}
	if tty && os.Getenv("TERM") != "dumb" && f == os.Stdout { // the live line is drawn there
		term.mu.Lock()
		term.w, term.width, term.color = f, u.Width, u.Color
		term.mu.Unlock()
	}
	return u
}

func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return e == 0
}

func columns(f *os.File) int {
	if n, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && n > 0 {
		return n
	}
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if e == 0 && ws.Col > 0 {
		return int(ws.Col)
	}
	return 80
}

func lines(f *os.File) int {
	if n, err := strconv.Atoi(os.Getenv("LINES")); err == nil && n > 0 {
		return n
	}
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if e == 0 {
		return int(ws.Row)
	}
	return 0
}

func (u *UI) Paint(code, s string) string {
	if !u.Color || code == "" || s == "" {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

func (u *UI) line(s string) { fmt.Fprintln(u.Out, strings.TrimRight(s, " ")) }

func (u *UI) Blank() { fmt.Fprintln(u.Out) }

func width(s string) int { return utf8.RuneCountInString(s) }

func pad(s string, w int) string  { return s + strings.Repeat(" ", max(w-width(s), 0)) }
func rpad(s string, w int) string { return strings.Repeat(" ", max(w-width(s), 0)) + s }

func (u *UI) Rule(color, title string) {
	if _, ok := u.Out.(guarded); ok && term.needBlank() { // a rule never touches the line above it
		u.Blank()
	}
	t := " " + title + " "
	l := (u.Width - width(title) - 2) / 2
	r := max(u.Width-l-width(t), 0)
	u.line(u.Paint(Dim, strings.Repeat("-", max(l, 0))) + u.Paint(color, u.Paint(Bold, t)) + u.Paint(Dim, strings.Repeat("-", r)))
}

// fit splits text to the room left after a prefix of n columns, at spaces and on
// a terminal only; a longer word stays whole.
func (u *UI) fit(n int, text string) []string {
	room := u.Width - n
	if !u.Wrap || room < narrowest || width(text) <= room {
		return []string{text}
	}
	var lines []string
	line := ""
	for _, w := range strings.Fields(text) {
		switch {
		case line == "":
			line = w
		case width(line)+1+width(w) > room:
			lines, line = append(lines, line), w
		default:
			line += " " + w
		}
	}
	return append(lines, line)
}

// column prints text after head (the first line's prefix), its other lines
// under its first character. A text may bring line breaks of its own.
func (u *UI) column(head string, n int, color, text string) {
	for _, part := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		for _, l := range u.fit(n, part) {
			u.line(head + u.Paint(color, l))
			head = strings.Repeat(" ", n)
		}
	}
}

func (u *UI) Say(color, verb, text string) {
	u.column(indent+u.Paint(color, pad(verb, label))+" ", len(indent)+max(label, width(verb))+1, "", text)
}

func (u *UI) Under(text string) { u.Say("", "", text) }

// Raw prints a line to copy as it is: never wrapped.
func (u *UI) Raw(s string) { u.line(sub + u.Paint(Dim, s)) }

func (u *UI) dim(s string) { u.column(sub, len(sub), Dim, s) }

// Tool prints another program's line under the rows, without control sequences.
func (u *UI) Tool(s string) {
	if s = clean(s); s != "" {
		u.dim(s)
	}
}

func (u *UI) KV(k, v string) {
	u.column(indent+u.Paint(Dim, pad(k, label))+" ", len(indent)+max(label, width(k))+1, "", v)
}

// End is a run's last line: verb in color, then what it was about.
func (u *UI) End(color, verb, text string) {
	u.column(u.Paint(color, verb)+" ", width(verb)+1, "", text)
}

// Grace delays the error block: after Ctrl-C a dying tool returns an error, but
// dovy's own handler prints "Cancelled" within this time. Zero in tests.
var Grace time.Duration

// Changed is the system's state once a run has changed it; "unchanged" is no
// longer said.
var Changed atomic.Pointer[string]

func (u *UI) Fail(failed, system, next, log string) {
	if rest, ok := strings.CutPrefix(system, "unchanged"); ok && Changed.Load() != nil {
		system = *Changed.Load() + rest
	}
	time.Sleep(Grace)
	u.Rule(Red, "Error")
	u.KV("Failed", failed)
	u.KV("System", system)
	u.KV("Next", next)
	if log != "" {
		u.KV("Log", log)
	}
}

func (u *UI) Refuse(recipe, reason, found string) {
	time.Sleep(Grace)
	u.Rule(Yellow, "Refused")
	u.KV("Recipe", recipe)
	u.KV("Reason", reason)
	if found != "" {
		u.KV("Found", found)
	}
	system := "unchanged"
	if c := Changed.Load(); c != nil {
		system = *c
	}
	u.KV("System", system)
}

func (u *UI) Cancelled() {
	system := "Nothing changed"
	if c := Changed.Load(); c != nil {
		system = *c
	}
	fmt.Fprintln(u.Out, "Cancelled. "+system+".")
}

func (u *UI) Confirm(in io.Reader) bool {
	fmt.Fprint(u.Out, "Continue? [y/N] ")
	var a []byte
	for b := make([]byte, 1); ; { // no further than the line: a later question reads on
		n, err := in.Read(b)
		if n == 1 && b[0] != '\n' {
			a = append(a, b[0])
		} else if n == 1 || err != nil {
			break
		}
	}
	if f, ok := in.(*os.File); ok && isTerminal(f) {
		Typed()
	} else { // no echoed Enter ends the line
		fmt.Fprintln(u.Out)
	}
	s := strings.ToLower(strings.TrimSpace(string(a)))
	return s == "y" || s == "yes"
}

// Typed records that an answer or password ended a line on the terminal, for
// blank lines.
func Typed() {
	term.mu.Lock()
	defer term.mu.Unlock()
	term.any, term.end = true, [2]byte{' ', '\n'}
}

func Bytes(n int64) string {
	switch {
	case n < 1024:
		return strconv.FormatInt(n, 10) + " B"
	case n < 1024*1024:
		return strconv.FormatInt((n+512)/1024, 10) + " KiB"
	case n < 1024*1024*1024:
		return strconv.FormatFloat(float64(n)/(1024*1024), 'f', 1, 64) + " MiB"
	}
	return strconv.FormatFloat(float64(n)/(1024*1024*1024), 'f', 1, 64) + " GiB"
}
