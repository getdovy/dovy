package ui

import (
	"fmt"
	"strconv"
	"time"
)

// Every download and every step with a percentage is drawn the same way:
//
//	[######----------]  42%  12.3 of 29.4 MiB  8.1 MiB/s  3s left  name
//
// The name comes last, so a narrow terminal cuts it before the numbers.

// window is how far back speed and time left look: they follow the current
// rate, not the average since the start.
const window = 5 * time.Second

type sample struct {
	at time.Time
	n  float64
}

// Meter turns a growing count (bytes, percent) into a rate and a time left.
// A live line's render feeds it, so one goroutine at a time uses it.
type Meter struct {
	samples []sample
	key     string // what is measured; a new key starts over
}

// Add records n at now; a different key (the next file) starts over.
func (m *Meter) Add(key string, now time.Time, n float64) {
	if key != m.key || (len(m.samples) > 0 && n < m.samples[len(m.samples)-1].n) {
		m.samples, m.key = m.samples[:0], key
	}
	m.samples = append(m.samples, sample{now, n})
	i := 0
	for i < len(m.samples)-2 && now.Sub(m.samples[i+1].at) >= window {
		i++
	}
	m.samples = m.samples[i:]
}

// Rate is per second over the window; 0 until it spans a second.
func (m *Meter) Rate() float64 {
	if len(m.samples) < 2 {
		return 0
	}
	a, b := m.samples[0], m.samples[len(m.samples)-1]
	d := b.at.Sub(a.at).Seconds()
	if d < 1 {
		return 0
	}
	return (b.n - a.n) / d
}

// Left is the time to reach total at the current rate; false when unknown.
func (m *Meter) Left(total float64) (time.Duration, bool) {
	r := m.Rate()
	if r <= 0 || len(m.samples) == 0 || total <= 0 {
		return 0, false
	}
	d := time.Duration((total - m.samples[len(m.samples)-1].n) / r * float64(time.Second))
	if d < 0 {
		d = 0
	}
	return d, d < 24*time.Hour
}

// Duration: "8s", "1m 05s", "1h 02m".
func Duration(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	switch {
	case s < 60:
		return strconv.Itoa(s) + "s"
	case s < 3600:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh %02dm", s/3600, s%3600/60)
}

// Left: "3s left", rounded up: a countdown never shows 0s while running.
func Left(d time.Duration) string {
	return Duration(max(d+time.Second-1, time.Second).Truncate(time.Second)) + " left"
}

// Speed: "8.1 MiB/s"; "" while unknown.
func Speed(bytesPerSec float64) string {
	if bytesPerSec <= 0 {
		return ""
	}
	return Bytes(int64(bytesPerSec)) + "/s"
}

// Of: "12.3 of 29.4 MiB", the unit said once when both share it.
func Of(got, total int64) string {
	g, t := Bytes(got), Bytes(total)
	gn, gu := splitUnit(g)
	tn, tu := splitUnit(t)
	if gu == tu {
		return gn + " of " + tn + " " + tu
	}
	return g + " of " + t
}

func splitUnit(s string) (num, unit string) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ' ' {
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

const barWidth = 16

// Download is a file's progress; total <= 0 when the server does not say.
func Download(m *Meter, name string, got, total int64, now time.Time) string {
	return bytesLine(m, name, got, total, now, name)
}

func bytesLine(m *Meter, key string, got, total int64, now time.Time, name string) string {
	m.Add(key, now, float64(got))
	if got <= 0 && total <= 0 { // no answer from the server yet
		return join("connecting", name)
	}
	if total <= 0 {
		return join(Bytes(got), Speed(m.Rate()), name)
	}
	pct := min(max(got, 0), total) * 100 / total
	left := ""
	if d, ok := m.Left(float64(total)); ok {
		left = Left(d)
	}
	return join(fmt.Sprintf("%s %3d%%", Bar(got, total, barWidth), pct), Of(min(max(got, 0), total), total), Speed(m.Rate()), left, name)
}

// Step is a step's progress in percent, with time left; extra (the package
// apt is on) comes last.
func Step(m *Meter, key string, pct float64, now time.Time, extra string) string {
	m.Add(key, now, pct)
	left := ""
	if d, ok := m.Left(100); ok && pct >= 1 {
		left = Left(d)
	}
	p := int64(min(max(pct, 0), 100))
	return join(fmt.Sprintf("%s %3d%%", Bar(p, 100, barWidth), p), left, extra)
}

// StepBytes is a step whose percentage stands for a known number of bytes
// (apt's downloads): the bytes and speed are shown too.
func StepBytes(m *Meter, key string, pct float64, total int64, now time.Time, extra string) string {
	got := int64(min(max(pct, 0), 100) / 100 * float64(total))
	return bytesLine(m, key, got, total, now, extra)
}

// Countdown is the time left against an estimate from an earlier run; past
// it, how much longer this run is taking. No estimate: how long so far.
func Countdown(elapsed, estimate time.Duration) string {
	switch {
	case estimate <= 0:
		return Duration(elapsed) + " so far"
	case elapsed < estimate:
		return "about " + Left(estimate-elapsed)
	}
	return "longer than last time (+" + Duration(elapsed-estimate) + ")"
}

func join(parts ...string) string {
	s := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if s != "" {
			s += "  "
		}
		s += p
	}
	return s
}
