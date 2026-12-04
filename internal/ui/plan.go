package ui

import (
	"strconv"
	"strings"
)

type Row struct {
	Name, Version, Source, Size, Note string
}

type Section struct {
	Color, Title string
	Rows         []Row
}

type Pair struct{ Item, Reason string }

type Count struct {
	Verb string
	N    int
	Unit string
}

// Plan: all tables share column widths; on narrow terminals each package takes two lines.
func (u *UI) Plan(sections []Section) {
	wn, wv, ws, wz := 7, 7, 6, 4
	for _, s := range sections {
		for _, r := range s.Rows {
			wn, wv = max(wn, width(r.Name)), max(wv, width(r.Version))
			ws, wz = max(ws, width(r.Source)), max(wz, width(r.Size))
		}
	}
	narrow := 2+wn+2+wv+2+ws+2+wz > u.Width
	for _, s := range sections {
		u.Rule(s.Color, s.Title)
		if !narrow {
			u.line(indent + u.Paint(Dim, pad("Package", wn)+"  "+pad("Version", wv)+"  "+pad("Source", ws)+"  "+rpad("Size", wz)))
		}
		for _, r := range s.Rows {
			if narrow {
				u.line(indent + u.Paint(s.Color, r.Name))
				u.line(sub + r.Version + "  " + u.Paint(Dim, r.Source) + "  " + r.Size)
			} else {
				u.line(indent + u.Paint(s.Color, pad(r.Name, wn)) + "  " + pad(r.Version, wv) + "  " + u.Paint(Dim, pad(r.Source, ws)) + "  " + rpad(r.Size, wz))
			}
			if r.Note != "" {
				u.line(sub + u.Paint(Dim, r.Note))
			}
		}
		u.Blank()
	}
}

func (u *UI) Pairs(color, title string, rows []Pair) {
	u.Rule(color, title)
	w := 0
	for _, r := range rows {
		w = max(w, width(r.Item))
	}
	for _, r := range rows {
		n := len(indent) + w + 2
		for i, l := range u.fit(n, r.Reason) {
			head := indent + pad(r.Item, w) + "  "
			if i > 0 {
				head = strings.Repeat(" ", n)
			}
			u.line(head + u.Paint(Dim, l))
		}
	}
	u.Blank()
}

// Commands is Pairs for commands to copy: never wrapped, since a line break
// inside a command breaks it when pasted; the terminal folds a long one.
func (u *UI) Commands(color, title string, rows []Pair) {
	u.Rule(color, title)
	w := 0
	for _, r := range rows {
		w = max(w, width(r.Item))
	}
	for _, r := range rows {
		u.line(indent + pad(r.Item, w) + "  " + r.Reason)
	}
	u.Blank()
}

func (u *UI) Summary(counts []Count, totals []Pair) {
	u.Rule("", "Summary")
	for _, c := range counts {
		u.line(indent + pad(c.Verb, label) + " " + strconv.Itoa(c.N) + " " + c.Unit)
	}
	if len(totals) > 0 {
		u.Blank()
	}
	for _, t := range totals {
		u.line(indent + pad(t.Item, label) + " " + t.Reason)
	}
}

func (u *UI) Grid(title string, header [4]string, rows [][4]string) {
	u.Rule("", title)
	var w [3]int
	for _, r := range append([][4]string{header}, rows...) {
		for i := range w {
			w[i] = max(w[i], width(r[i]))
		}
	}
	room := u.Width - len(indent) - w[0] - w[1] - w[2] - 6 // the last column: cut to the terminal
	cut := func(s string) string {
		if u.Wrap && room >= 10 && width(s) > room {
			return string([]rune(s)[:room-3]) + "..."
		}
		return s
	}
	head := indent + u.Paint(Dim, pad(header[0], w[0])+"  "+pad(header[1], w[1])+"  "+pad(header[2], w[2])+"  "+cut(header[3]))
	u.line(head)
	defer func() { // taller than the terminal: the header again, under the last row
		if u.Height > 0 && len(rows)+2 > u.Height {
			u.line(head)
		}
	}()
	for _, r := range rows {
		last := cut(r[3])
		u.line(indent + pad(r[0], w[0]) + "  " + pad(r[1], w[1]) + "  " + u.Paint(statusColor(r[2]), pad(r[2], w[2])) + "  " + u.Paint(Dim, last))
	}
}

func statusColor(s string) string {
	switch {
	case s == "installed":
		return Green
	case len(s) > 6 && s[:6] == "update":
		return Cyan
	case s == "orphaned" || s == "not available":
		return Yellow
	}
	return ""
}
