package build

import (
	"testing"
	"time"

	"github.com/getdovy/dovy/internal/sandbox"
)

// Each phase keeps its own time; the sandbox's is shared by every recipe.
func TestPhaseEstimates(t *testing.T) {
	cache := t.TempDir()
	saveTook(cache, "btop", sandbox.PhaseLayer, 95*time.Second)
	saveTook(cache, "btop", sandbox.PhaseBuild, 42*time.Second)
	saveTook(cache, "sandbox", sandbox.PhaseBase, 110*time.Second)
	saveTook(cache, "btop", sandbox.PhaseBuild, 40*time.Second) // the newest replaces it
	for _, c := range []struct {
		name, phase string
		want        time.Duration
	}{
		{"btop", sandbox.PhaseBuild, 40 * time.Second},
		{"btop", sandbox.PhaseLayer, 95 * time.Second},
		{"btop", sandbox.PhaseBase, 110 * time.Second},
		{"zig", sandbox.PhaseBase, 110 * time.Second},
		{"zig", sandbox.PhaseBuild, 0},
	} {
		if got := Estimate(cache, c.name, c.phase); got != c.want {
			t.Errorf("Estimate(%s, %s) = %s, want %s", c.name, c.phase, got, c.want)
		}
	}
}

// A build's phases are summed by name and saved when it ends; a cached
// phase never ran, so its last time stays.
func TestPhasesSaved(t *testing.T) {
	cache := t.TempDir()
	saveTook(cache, "btop", sandbox.PhaseLayer, 95*time.Second)
	beginPhases()
	setPhase(sandbox.PhaseBuild)
	running.mu.Lock()
	running.start = running.start.Add(-30 * time.Second) // as if it ran for 30 s
	running.mu.Unlock()
	if p, _ := Phase(); p != sandbox.PhaseBuild {
		t.Errorf("phase %q", p)
	}
	endPhases(cache, "btop")
	if p, _ := Phase(); p != "" {
		t.Errorf("phase after the end: %q", p)
	}
	if got := Estimate(cache, "btop", sandbox.PhaseBuild); got != 30*time.Second {
		t.Errorf("build %s, want 30s", got)
	}
	if got := Estimate(cache, "btop", sandbox.PhaseLayer); got != 95*time.Second {
		t.Errorf("cached layer's time lost: %s", got)
	}
}
