package build

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getdovy/dovy/internal/sandbox"
)

// The source build running now: its phase and since when, for the live line.
// Each phase's length is kept per recipe (the sandbox's for all), so the next
// build counts down from what that phase took, not from a total that
// included a step now cached.
var running struct {
	mu    sync.Mutex
	phase string
	start time.Time
	took  map[string]time.Duration
}

func beginPhases() {
	running.mu.Lock()
	defer running.mu.Unlock()
	running.phase, running.took = "", map[string]time.Duration{}
}

func setPhase(name string) {
	running.mu.Lock()
	defer running.mu.Unlock()
	now := time.Now()
	if running.phase != "" {
		running.took[running.phase] += now.Sub(running.start)
	}
	running.phase, running.start = name, now
}

// Phase is the step of the source build running now and when it began; ""
// before the first.
func Phase() (string, time.Time) {
	running.mu.Lock()
	defer running.mu.Unlock()
	return running.phase, running.start
}

// endPhases saves the finished build's phases.
func endPhases(cache, name string) {
	setPhase("")
	running.mu.Lock()
	took := running.took
	running.mu.Unlock()
	for phase, d := range took {
		file := name
		if phase == sandbox.PhaseBase { // one sandbox for every recipe
			file = "sandbox"
		}
		saveTook(cache, file, phase, d)
	}
}

func tookPath(cache, name string) string { return filepath.Join(cache, "logs", name+".took") }

func readTook(cache, name string) map[string]time.Duration {
	m := map[string]time.Duration{}
	f, err := os.Open(tookPath(cache, name))
	if err != nil {
		return m
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		phase, v, ok := strings.Cut(s.Text(), "\t")
		if d, err := time.ParseDuration(v); ok && err == nil {
			m[phase] = d
		}
	}
	return m
}

func saveTook(cache, name, phase string, d time.Duration) {
	m := readTook(cache, name)
	m[phase] = d.Round(time.Second)
	var b strings.Builder
	for _, p := range []string{sandbox.PhaseBase, sandbox.PhaseLayer, sandbox.PhaseBuild} {
		if v, ok := m[p]; ok {
			fmt.Fprintf(&b, "%s\t%s\n", p, v)
		}
	}
	if os.MkdirAll(filepath.Dir(tookPath(cache, name)), 0o755) == nil {
		os.WriteFile(tookPath(cache, name), []byte(b.String()), 0o644)
	}
}

// Estimate is how long phase took the last time it ran for this recipe;
// 0 when it never has.
func Estimate(cache, name, phase string) time.Duration {
	if phase == sandbox.PhaseBase {
		name = "sandbox"
	}
	return readTook(cache, name)[phase]
}
