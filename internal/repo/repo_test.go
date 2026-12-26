package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func build(t *testing.T, name, version string) string {
	t.Helper()
	stage := t.TempDir()
	os.MkdirAll(filepath.Join(stage, "DEBIAN"), 0o755)
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: amd64\nMaintainer: test\nX-Dovy-Recipe: %s\nDescription: test\n", name, version, name)
	os.WriteFile(filepath.Join(stage, "DEBIAN", "control"), []byte(control), 0o644)
	deb := filepath.Join(t.TempDir(), fmt.Sprintf("%s_%s_amd64.deb", name, version))
	if b, err := exec.Command("dpkg-deb", "--root-owner-group", "--build", stage, deb).CombinedOutput(); err != nil {
		t.Fatalf("%s", b)
	}
	return deb
}

func index(t *testing.T, dir string) string {
	t.Helper()
	pkgs, err := os.ReadFile(filepath.Join(dir, "Packages"))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(pkgs)
	rel, _ := os.ReadFile(filepath.Join(dir, "Release"))
	want := fmt.Sprintf(" %s %d Packages\n", hex.EncodeToString(h[:]), len(pkgs))
	if !strings.Contains(string(rel), want) || !strings.Contains(string(rel), "Label: dovy\n") {
		t.Errorf("Release:\n%s", rel)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
		t.Errorf("leftovers: %v", left)
	}
	return string(pkgs)
}

func files(dir string) string {
	debs, _ := filepath.Glob(filepath.Join(dir, "*.deb"))
	for i := range debs {
		debs[i] = filepath.Base(debs[i])
	}
	return strings.Join(debs, " ")
}

// A copy cut off by a full disk goes, and the index stays as it was.
func TestPublishFull(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	if err := Publish(dir, []string{build(t, "pfetch", "3.1.1-1~dovy13")}, Direct); err != nil {
		t.Fatal(err)
	}
	first := index(t, dir)
	full := func(args ...string) error {
		if len(args) > 4 && args[3] == "-t" {
			os.WriteFile(filepath.Join(dir, filepath.Base(args[len(args)-1])), []byte("cut"), 0o644)
			return errors.New("No space left on device")
		}
		return Direct(args...)
	}
	if err := Publish(dir, []string{build(t, "fzf", "0.75.0-1~dovy13")}, full); err == nil {
		t.Error("no error")
	}
	if got := files(dir); got != "pfetch_3.1.1-1~dovy13_amd64.deb" || index(t, dir) != first {
		t.Errorf("files: %s", got)
	}
}

func TestPublish(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	if err := Publish(dir, []string{build(t, "pfetch", "3.1.1-1~dovy13"), build(t, "fzf", "0.75.0-1~dovy13")}, Direct); err != nil {
		t.Fatal(err)
	}
	first := index(t, dir)
	if err := Publish(dir, nil, Direct); err != nil {
		t.Fatal(err)
	}
	if again := index(t, dir); again != first {
		t.Errorf("index changed without a change:\n%s", again)
	}
	if err := Publish(dir, []string{build(t, "pfetch", "3.1.1-2~dovy13")}, Direct); err != nil {
		t.Fatal(err)
	}
	if got := files(dir); got != "fzf_0.75.0-1~dovy13_amd64.deb pfetch_3.1.1-2~dovy13_amd64.deb" {
		t.Errorf("files: %s", got)
	}
	pkgs := index(t, dir)
	for _, w := range []string{"Package: fzf\n", "Version: 3.1.1-2~dovy13\n", "X-Dovy-Recipe: pfetch\n", "Filename: ./pfetch_3.1.1-2~dovy13_amd64.deb\n", "SHA256: "} {
		if !strings.Contains(pkgs, w) {
			t.Errorf("Packages lacks %q:\n%s", w, pkgs)
		}
	}
	if strings.Contains(pkgs, "3.1.1-1~dovy13") {
		t.Error("superseded version listed")
	}
	// A file the index does not list is read; one that is no .deb does not stop dovy.
	copyOf(t, build(t, "btop", "1.4-1~dovy13"), dir)
	os.WriteFile(filepath.Join(dir, "broken_1_amd64.deb"), nil, 0o644)
	if err := Publish(dir, nil, Direct); err != nil {
		t.Fatal(err)
	}
	if pkgs := index(t, dir); !strings.Contains(pkgs, "Package: btop\n") || strings.Contains(pkgs, "broken") {
		t.Errorf("unlisted files:\n%s", pkgs)
	}
}

func copyOf(t *testing.T, deb, dir string) {
	t.Helper()
	b, err := os.ReadFile(deb)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, filepath.Base(deb)), b, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// After a run: the index has what is installed, and only what was built from
// source keeps its .deb.
func TestSettle(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	const v = "1-1~dovy13"
	if err := Publish(dir, []string{build(t, "discord", v), build(t, "btop", v), build(t, "steam", v), build(t, "yad", v)}, Direct); err != nil {
		t.Fatal(err)
	}
	copyOf(t, build(t, "btop", "0-1~dovy13"), dir) // left by a run that was cut off
	calls := 0
	root := func(args ...string) error { calls++; return Direct(args...) }
	again := func(recipe string) bool { return recipe != "btop" }
	installed := map[string]string{"discord": v, "btop": v, "fzf": v} // steam is gone, yad is Debian's again
	if changed, err := Settle(dir, installed, again, root); err != nil || !changed {
		t.Fatal(changed, err)
	}
	pkgs := index(t, dir)
	if strings.Count(pkgs, "Package: ") != 2 || !strings.Contains(pkgs, "Package: discord\n") || !strings.Contains(pkgs, "Package: btop\n") {
		t.Errorf("index:\n%s", pkgs)
	}
	if got := files(dir); got != "btop_"+v+"_amd64.deb" {
		t.Errorf("files: %s", got)
	}
	// Nothing to do: nothing is run as root.
	calls = 0
	if changed, err := Settle(dir, installed, again, root); err != nil || changed || calls != 0 {
		t.Errorf("settled twice: %v %v, %d commands as root", changed, err, calls)
	}
	// Later packages are published beside entries without a file.
	if err := Publish(dir, []string{build(t, "fzf", v)}, Direct); err != nil {
		t.Fatal(err)
	}
	if pkgs := index(t, dir); strings.Count(pkgs, "Package: ") != 3 || !strings.Contains(pkgs, "Filename: ./discord_"+v+"_amd64.deb\n") {
		t.Errorf("index:\n%s", pkgs)
	}
	if _, ok := Find(dir, "discord", v); ok {
		t.Error("found a file that is gone")
	}
	if _, ok := Find(dir, "btop", v); !ok {
		t.Error("lost a file that is kept")
	}
	// Its next version, a file of another name, leaves no trace of the first.
	if err := Publish(dir, []string{build(t, "discord", "2-1~dovy13")}, Direct); err != nil {
		t.Fatal(err)
	}
	if pkgs := index(t, dir); strings.Contains(pkgs, "discord_"+v) || !strings.Contains(pkgs, "discord_2-1~dovy13") {
		t.Errorf("index:\n%s", pkgs)
	}
	// Published, but the run was cut off before apt installed it: apt has the
	// file until it does.
	if changed, err := Settle(dir, installed, again, root); err != nil || changed {
		t.Error(changed, err)
	}
	if got := files(dir); !strings.Contains(got, "discord_2-1~dovy13_amd64.deb") {
		t.Errorf("files: %s", got)
	}
}

func TestFind(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	if err := Publish(dir, []string{build(t, "pfetch", "3.1.1-1~dovy13")}, Direct); err != nil {
		t.Fatal(err)
	}
	copy := filepath.Join(dir, "pfetch_3.1.1-1~dovy13_amd64.deb")
	if p, ok := Find(dir, "pfetch", "3.1.1-1~dovy13"); !ok || p != copy {
		t.Errorf("intact copy: %q %v", p, ok)
	}
	if _, ok := Find(dir, "pfetch", "3.1.1-2~dovy13"); ok {
		t.Error("other version found")
	}
	if _, ok := Find(dir, "fzf", "3.1.1-1~dovy13"); ok {
		t.Error("other package found")
	}
	// A reinstall publishes the copy already there: nothing is copied or lost.
	before, _ := os.ReadFile(filepath.Join(dir, "Packages"))
	if err := Publish(dir, []string{copy}, Direct); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "Packages")); string(after) != string(before) {
		t.Errorf("index changed:\n%s", after)
	}
	if _, ok := Find(dir, "pfetch", "3.1.1-1~dovy13"); !ok {
		t.Error("copy lost by republishing it")
	}
	// Same size, other bytes: damaged, not found.
	b, _ := os.ReadFile(copy)
	b[len(b)-1] ^= 0xff
	os.WriteFile(copy, b, 0o644)
	if _, ok := Find(dir, "pfetch", "3.1.1-1~dovy13"); ok {
		t.Error("damaged copy found")
	}
	os.Remove(copy)
	if _, ok := Find(dir, "pfetch", "3.1.1-1~dovy13"); ok {
		t.Error("missing copy found")
	}
}
