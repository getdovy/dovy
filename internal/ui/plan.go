package ui

import (
	"maps"
	"math"
	"slices"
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

// cell is one of a table's, its text cut nowhere.
type cell struct {
	color, text string
	right       bool
}

// row prints cells in columns w wide, two spaces apart. After a cell wider than
// its column, the row goes on under it, aligned with the header.
func (u *UI) row(w []int, cells ...cell) {
	line, at := "", 0
	flush := func() {
		if line != "" {
			u.line(line)
		}
		line, at = "", 0
	}
	start := len(indent)
	for i, c := range cells {
		text, from, n := c.text, start, width(c.text)
		start += w[i] + 2
		if n > w[i] && from+n > u.Width && u.Wrap { // too wide even for a line shared with nothing after it
			flush()
			from = len(sub)
		}
		if at > from-2 && at > 0 {
			flush()
		}
		if c.right {
			text = rpad(text, w[i])
		} else {
			text = pad(text, w[i])
		}
		line += strings.Repeat(" ", from-at) + u.Paint(c.color, text)
		at = from + max(n, w[i])
	}
	flush()
}

// share divides room between the first three columns so that the fewest rows
// overflow. The first of rows is the header.
func share(rows [][3]int, room int) (w [3]int) {
	var seen [3]map[int]bool // the widths each column has, none below its header's
	head := rows[0]
	for i := range seen {
		seen[i] = map[int]bool{}
		for _, r := range rows {
			w[i] = max(w[i], r[i])
			seen[i][max(r[i], head[i])] = true
		}
	}
	if w[0]+w[1]+w[2] <= room {
		return w
	}
	least := len(rows) + 1
	w = head
	for _, c := range slices.Sorted(maps.Keys(seen[2])) {
		for _, a := range slices.Sorted(maps.Keys(seen[0])) {
			left := room - a - c
			if left < head[1] {
				break
			}
			over, b := 0, head[1]
			for _, r := range rows {
				if r[0] > a || r[1] > left || r[2] > c {
					over++
				}
				if r[1] <= left {
					b = max(b, r[1])
				}
			}
			if over < least {
				least, w = over, [3]int{a, b, c}
			}
		}
	}
	return w
}

// Plan: all tables share column widths, so versions, sources and sizes line up
// from one to the next at any width.
func (u *UI) Plan(sections []Section) {
	head := Row{Name: "Package", Version: "Version", Source: "Source", Size: "Size"}
	sizes := [][3]int{{width(head.Name), width(head.Version), width(head.Source)}}
	wz := width(head.Size)
	for _, s := range sections {
		for _, r := range s.Rows {
			sizes = append(sizes, [3]int{width(r.Name), width(r.Version), width(r.Source)})
			wz = max(wz, width(r.Size))
		}
	}
	room := math.MaxInt
	if u.Wrap {
		room = u.Width - len(indent) - wz - 6
	}
	first := share(sizes, room)
	w := append(first[:], wz)
	for _, s := range sections {
		u.Rule(s.Color, s.Title)
		u.row(w, cell{Dim, head.Name, false}, cell{Dim, head.Version, false}, cell{Dim, head.Source, false}, cell{Dim, head.Size, true})
		for _, r := range s.Rows {
			u.row(w, cell{s.Color, r.Name, false}, cell{"", r.Version, false}, cell{Dim, r.Source, false}, cell{"", r.Size, true})
			if r.Note != "" {
				u.dim(r.Note)
			}
		}
		u.Blank()
	}
}

// Pairs: an item too long to leave its reason room has a line of its own.
func (u *UI) Pairs(color, title string, rows []Pair) {
	u.Rule(color, title)
	most := math.MaxInt
	if u.Wrap {
		most = u.Width*6/10 - 4
	}
	w := 0
	for _, r := range rows {
		if n := width(r.Item); n <= most {
			w = max(w, n)
		}
	}
	if u.Wrap && u.Width-len(indent)-w-2 < narrowest {
		w = 0 // each reason under its item
	}
	n := len(indent) + w + 2
	for _, r := range rows {
		head := indent + pad(r.Item, w) + "  "
		if width(r.Item) > w {
			u.column(indent, len(indent), "", r.Item)
			head = strings.Repeat(" ", n)
		}
		u.column(head, n, Dim, r.Reason)
	}
	u.Blank()
}

// Commands is Pairs for commands to copy: never wrapped.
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

// Grid is a list: name, version and status in columns, then free text, cut to the
// terminal or, on a narrow one, under the row.
func (u *UI) Grid(title string, header [4]string, rows [][4]string) {
	u.Rule("", title)
	sizes := [][3]int{} // without the status, always short: it keeps its width
	ws, last := 0, 0
	for _, r := range append([][4]string{header}, rows...) {
		sizes = append(sizes, [3]int{width(r[0]), width(r[1])})
		ws, last = max(ws, width(r[2])), max(last, width(r[3]))
	}
	first := share(sizes, math.MaxInt)
	room := u.Width - len(indent) - first[0] - first[1] - ws - 6
	under := u.Wrap && room < min(last, 10)
	if under {
		first = share(sizes, u.Width-len(indent)-ws-4)
		room = u.Width - len(sub)
	}
	w := []int{first[0], first[1], ws}
	line := func(color, status string, r [4]string) {
		text := r[3]
		if u.Wrap && width(text) > room {
			text = string([]rune(text)[:max(room-3, 0)]) + "..."
		}
		cells := []cell{{color, r[0], false}, {color, r[1], false}, {status, r[2], false}}
		if !under {
			cells = append(cells, cell{Dim, text, false})
		}
		u.row(append(w, 0), cells...)
		if under && text != "" {
			u.dim(text)
		}
	}
	head := func() {
		h := header
		if under {
			h[3] = ""
		}
		line(Dim, Dim, h)
	}
	head()
	defer func() { // taller than the terminal: the header again, under the last row
		if u.Height > 0 && len(rows)+2 > u.Height {
			head()
		}
	}()
	for _, r := range rows {
		line("", statusColor(r[2]), r)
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
