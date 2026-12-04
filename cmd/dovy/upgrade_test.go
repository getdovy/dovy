package main

import (
	"reflect"
	"sort"
	"testing"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/catalog"
)

func TestUpgradeRequests(t *testing.T) {
	as := []apt.Action{
		{Op: "Inst", Name: "libc6", Old: "2.41-12", Version: "2.41-12+deb13u1"},
		{Op: "Inst", Name: "linux-image-6.12.99-amd64", Version: "6.12.99-1"},
		{Op: "Remv", Name: "oldlib", Old: "1"},
		{Op: "Inst", Name: "dovy-zram", Old: "1-1~dovy13", Version: "2-1~dovy13"},
	}
	ours := map[string]string{"dovy-zram": "2-1~dovy13"}
	reqs, rm, dovy := upgradeRequests(as, ours, map[string]pkgInfo{})
	sort.Strings(reqs)
	if want := []string{"libc6=2.41-12+deb13u1", "linux-image-6.12.99-amd64=6.12.99-1", "oldlib-"}; !reflect.DeepEqual(reqs, want) || rm["oldlib"] == "" || dovy != nil {
		t.Errorf("got %v %v %v", reqs, rm, dovy)
	}
	_, _, dovy = upgradeRequests([]apt.Action{{Op: "Remv", Name: "dovy-cli-tools"}}, nil, map[string]pkgInfo{"dovy-cli-tools": {Recipe: "cli-tools"}})
	if len(dovy) != 1 {
		t.Errorf("dovy removal not caught: %v", dovy)
	}
}

func TestRecipePackages(t *testing.T) {
	inst := map[string]pkgInfo{
		"linux-image-7.2.12-dovy":   {Recipe: "kernel-dovy"},
		"kernel-dovy":               {Recipe: "kernel-dovy"},
		"linux-headers-7.2.12-dovy": {Recipe: "kernel-dovy"},
		"dovy-zram":                 {Recipe: "zram"},
		"libc6":                     {},
	}
	for i := 0; i < 20; i++ { // map order varies
		m := recipePackages(inst)
		if m["kernel-dovy"] != "kernel-dovy" || m["zram"] != "dovy-zram" || len(m) != 2 {
			t.Fatalf("got %v", m)
		}
	}
}

// Setup steps come back on upgrade only when they changed, or when the
// installed package predates the fingerprint.
func TestSetupChanged(t *testing.T) {
	r := &catalog.Recipe{UserNotes: "echo hi"}
	if !setupChanged(r, pkgInfo{}) {
		t.Error("a package without X-Dovy-Setup: not shown")
	}
	if setupChanged(r, pkgInfo{Setup: r.SetupHash()}) {
		t.Error("unchanged steps: shown again")
	}
	if !setupChanged(r, pkgInfo{Setup: (&catalog.Recipe{UserNotes: "echo old"}).SetupHash()}) {
		t.Error("changed steps: not shown")
	}
	if setupChanged(&catalog.Recipe{}, pkgInfo{}) {
		t.Error("a recipe without steps: shown")
	}
	if h := r.SetupHash(); h != (&catalog.Recipe{UserNotes: "  echo hi\n"}).SetupHash() || len(h) != 16 {
		t.Errorf("hash %q depends on surrounding space or has the wrong length", h)
	}
}
