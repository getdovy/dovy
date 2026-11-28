package ui

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 8400 * time.Millisecond: "8s", 65 * time.Second: "1m 05s",
		59*time.Minute + 59*time.Second: "59m 59s", 62 * time.Minute: "1h 02m",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestLeft(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "1s left", 300 * time.Millisecond: "1s left", time.Second: "1s left",
		1100 * time.Millisecond: "2s left", 59500 * time.Millisecond: "1m 00s left",
	} {
		if got := Left(d); got != want {
			t.Errorf("Left(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestOf(t *testing.T) {
	for _, c := range []struct {
		got, total int64
		want       string
	}{
		{12_900_000, 30_828_000, "12.3 of 29.4 MiB"},
		{500, 3 << 20, "500 B of 3.0 MiB"},
		{1 << 30, 2 << 30, "1.0 of 2.0 GiB"},
	} {
		if got := Of(c.got, c.total); got != c.want {
			t.Errorf("Of(%d, %d) = %q, want %q", c.got, c.total, got, c.want)
		}
	}
}

// Speed follows the last seconds, not the average since the start.
func TestMeterFollowsCurrentRate(t *testing.T) {
	var m Meter
	for i := 0; i <= 20; i++ { // 1 MiB/s for 10 s
		m.Add("f", t0.Add(time.Duration(i)*500*time.Millisecond), float64(i)*512*1024)
	}
	if r := m.Rate(); r < 1000*1024 || r > 1100*1024 {
		t.Fatalf("rate %f, want about 1 MiB/s", r)
	}
	base := 10.0 * 1024 * 1024
	for i := 1; i <= 12; i++ { // then 4 MiB/s for 6 s
		m.Add("f", t0.Add(10*time.Second+time.Duration(i)*500*time.Millisecond), base+float64(i)*2*1024*1024)
	}
	if r := m.Rate(); r < 3.9*1024*1024 {
		t.Errorf("rate %f after the speed-up, want about 4 MiB/s", r)
	}
	d, ok := m.Left(base + 24*1024*1024 + 8*1024*1024) // 8 MiB to go at 4 MiB/s
	if !ok || d < 1900*time.Millisecond || d > 2100*time.Millisecond {
		t.Errorf("left %s %v, want about 2s", d, ok)
	}
}

func TestMeterUnknownAtFirst(t *testing.T) {
	var m Meter
	m.Add("f", t0, 0)
	m.Add("f", t0.Add(400*time.Millisecond), 1000)
	if m.Rate() != 0 {
		t.Error("a rate from under a second of data")
	}
	if _, ok := m.Left(5000); ok {
		t.Error("a time left from under a second of data")
	}
}

// The next file, or a restart (a retried download), starts over.
func TestMeterStartsOver(t *testing.T) {
	var m Meter
	m.Add("a", t0, 0)
	m.Add("a", t0.Add(2*time.Second), 2e6)
	m.Add("b", t0.Add(3*time.Second), 10)
	if m.Rate() != 0 || len(m.samples) != 1 {
		t.Errorf("next file kept the old samples: %+v", m.samples)
	}
	m.Add("b", t0.Add(5*time.Second), 4e6)
	m.Add("b", t0.Add(6*time.Second), 100) // retried from the start
	if len(m.samples) != 1 {
		t.Errorf("a restart kept the old samples: %+v", m.samples)
	}
}

func TestDownloadLine(t *testing.T) {
	var m Meter
	for i := 0; i <= 4; i++ { // 2 MiB/s
		Download(&m, "gh_2.106.0_amd64.deb", int64(i)*1<<20, 16<<20, t0.Add(time.Duration(i)*500*time.Millisecond))
	}
	got := Download(&m, "gh_2.106.0_amd64.deb", 5<<20, 16<<20, t0.Add(2500*time.Millisecond))
	want := "[#####-----------]  31%  5.0 of 16.0 MiB  2.0 MiB/s  6s left  gh_2.106.0_amd64.deb"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	var u Meter
	if got := Download(&u, "x.tar.gz", 300<<10, -1, t0); got != "300 KiB  x.tar.gz" {
		t.Errorf("unknown size: %q", got)
	}
	if got := Download(&u, "y.tar.gz", 0, -1, t0); got != "connecting  y.tar.gz" {
		t.Errorf("before the first byte: %q", got)
	}
}

func TestStepLine(t *testing.T) {
	var m Meter
	Step(&m, "install", 10, t0, "")
	got := Step(&m, "install", 30, t0.Add(4*time.Second), "libgtk-4-1")
	if got != "[####------------]  30%  14s left  libgtk-4-1" {
		t.Errorf("got %q", got)
	}
	var b Meter
	StepBytes(&b, "fetch", 0, 100<<20, t0, "")
	got = StepBytes(&b, "fetch", 50, 100<<20, t0.Add(5*time.Second), "mesa")
	if got != "[########--------]  50%  50.0 of 100.0 MiB  10.0 MiB/s  5s left  mesa" {
		t.Errorf("bytes: %q", got)
	}
}

func TestCountdown(t *testing.T) {
	for _, c := range []struct {
		elapsed, estimate time.Duration
		want              string
	}{
		{10 * time.Second, 0, "10s so far"},
		{10 * time.Second, 70 * time.Second, "about 1m 00s left"},
		{85 * time.Second, 70 * time.Second, "longer than last time (+15s)"},
	} {
		if got := Countdown(c.elapsed, c.estimate); got != c.want {
			t.Errorf("Countdown(%s, %s) = %q, want %q", c.elapsed, c.estimate, got, c.want)
		}
	}
}
