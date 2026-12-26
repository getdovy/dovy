package main

import (
	"crypto/md5"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/ui"
)

type pkgInfo struct {
	Version, Recipe, Capability, Content, Replaced string
	Setup                                          string // X-Dovy-Setup: its recipe's setup steps when built
	Size                                           int64  // bytes
}

// isInstalled reads dpkg's status: what is asked for ("i", or "h" on hold), then
// the state, "i" once installed.
func isInstalled(status string) bool {
	return len(status) > 1 && status[1] == 'i'
}

// dpkgInstalled lists installed packages with dovy's field.
func dpkgInstalled() (map[string]pkgInfo, error) {
	out, err := exec.Command("dpkg-query", "-W", "-f", "${binary:Package}\t${Version}\t${Installed-Size}\t${X-Dovy-Recipe}\t${X-Dovy-Capability}\t${X-Dovy-Content}\t${X-Dovy-Replaced}\t${X-Dovy-Setup}\t${db:Status-Abbrev}\n").Output()
	if err != nil {
		return nil, fmt.Errorf("dpkg-query: %w", err)
	}
	m := map[string]pkgInfo{}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 9 || !isInstalled(f[8]) {
			continue
		}
		kib, _ := strconv.ParseInt(f[2], 10, 64)
		m[f[0]] = pkgInfo{Version: f[1], Recipe: f[3], Capability: f[4], Content: f[5], Replaced: f[6], Setup: f[7], Size: kib * 1024}
	}
	return m, nil
}

// A recipe shipping several packages maps to the one named after it (ADR 0018).
func recipePackages(inst map[string]pkgInfo) map[string]string {
	m := map[string]string{}
	for p, i := range inst {
		if i.Recipe == "" {
			continue
		}
		if _, ok := m[i.Recipe]; !ok || p == i.Recipe || p == "dovy-"+i.Recipe {
			m[i.Recipe] = p
		}
	}
	return m
}

// dpkg adds the native architecture to Multi-Arch: same packages (mesa-va-drivers:amd64).
func installedAs(inst map[string]pkgInfo, p string) (pkgInfo, bool) {
	if i, ok := inst[p]; ok {
		return i, true
	}
	i, ok := inst[p+":amd64"]
	return i, ok
}

// dpkg records each conffile's md5; a deleted file is no loss.
func changedConfig(pkg string) bool {
	out, _ := exec.Command("dpkg-query", "-W", "-f", "${Conffiles}", pkg).Output()
	for _, c := range parseConffiles(string(out)) {
		b, err := os.ReadFile(c.path)
		if err == nil && fmt.Sprintf("%x", md5.Sum(b)) != c.md5 {
			return true
		}
	}
	return false
}

type conffile struct{ path, md5 string }

// parseConffiles reads dpkg's Conffiles field: " /etc/x <md5> [obsolete]".
func parseConffiles(s string) []conffile {
	var cs []conffile
	for _, l := range strings.Split(s, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && strings.HasPrefix(f[0], "/") && len(f[1]) == 32 {
			cs = append(cs, conffile{f[0], f[1]})
		}
	}
	return cs
}

// dpkg keeps conffiles, and keeps the package for its postrm purge step.
func leavesConfig(pkg string) bool {
	for _, n := range []string{pkg, pkg + ":amd64", pkg + ":i386"} {
		if fi, err := os.Stat("/var/lib/dpkg/info/" + n + ".conffiles"); err == nil && fi.Size() > 0 {
			return true
		}
		if _, err := os.Stat("/var/lib/dpkg/info/" + n + ".postrm"); err == nil {
			return true
		}
	}
	return false
}

// configOnly are the packages with only their config left ("rc"), named with and
// without the native architecture.
func configOnly() map[string]bool {
	out, _ := exec.Command("dpkg-query", "-W", "-f", "${db:Status-Abbrev}\t${binary:Package}\t${Package}\t${Architecture}\n").Output()
	m := map[string]bool{}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Split(l, "\t"); len(f) == 4 && strings.HasPrefix(f[0], "rc") {
			m[f[1]] = true
			if f[3] == deb.Arch || f[3] == "all" {
				m[f[2]] = true
			}
		}
	}
	return m
}

// unused skips what was already unused before: never a system-wide autoremove.
func unused(before, after []string, pkgs map[string]bool) []string {
	was := map[string]bool{}
	for _, n := range before {
		was[n] = true
	}
	var out []string
	for _, n := range after {
		if !was[n] && !pkgs[n] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// leftUnused are the packages nothing needs once apt has done args.
func leftUnused(opts, args []string) (map[string]bool, error) {
	out, err := apt.Simulate(append(append([]string{}, apt.Unused...), opts...), args...)
	if err != nil {
		return nil, err
	}
	m := map[string]bool{}
	for _, n := range apt.NoLongerRequired(out) {
		m[n] = true
	}
	return m, nil
}

func (a *app) remove(names []string) int {
	if contains(names, "dovy") {
		a.errs.Refuse("dovy", "dovy does not remove itself", "use apt: sudo apt remove dovy")
		return exitRefused
	}
	if code := a.unfinished("remove", names); code != exitOK {
		return code
	}
	rs, code := a.load()
	if code != exitOK {
		return code
	}
	a.verified("")
	go manualPkgs() // ready by the time the plan needs it
	defer a.planning()()
	inst, err := dpkgInstalled()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check that dpkg works", "")
		return exitFailed
	}
	byRecipe := recipePackages(inst)
	release, err := deb.Release("/etc/os-release")
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "Debian stable is required", "")
		return exitFailed
	}
	tmp, err := workdir()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
		return exitFailed
	}
	defer os.RemoveAll(tmp)
	t := &txn{verb: "remove", names: names, release: release, versions: map[string]string{}, caps: map[string]bool{},
		removing: map[string]string{}, down: map[string]bool{}, inst: inst, tmp: tmp, recipes: rs}
	comesBack := false // Debian's packages the recipes replaced or moved to backports
	for _, n := range names {
		p, ok := byRecipe[n]
		if !ok {
			a.errs.Fail(n+" is not installed", "unchanged", "dovy list", "")
			return exitFailed
		}
		comesBack = comesBack || inst[p].Replaced != "" || rs[n] != nil && rs[n].Backports
	}
	if comesBack { // else a removal needs no network
		lists, err := a.refresh(tmp)
		if err == nil {
			defer lists.stop()
			err = a.withConfig(t, lists, newSimConfig())
		}
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
			return exitFailed
		}
		a.at("reading packages")
	}
	for _, n := range names {
		p := byRecipe[n]
		if r := rs[n]; r != nil && r.Repo != nil && !r.Repo.Pinned() {
			// NVIDIA: nothing comes back; nouveau takes over (ADR 0017).
			t.removing[p] = "purged"
			t.request = append(t.request, p+"-")
			t.notices = append(t.notices, ui.Pair{Item: "graphics", Reason: "nouveau after a reboot; for Debian's driver: sudo apt install nvidia-driver"})
			t.system = append(t.system, ui.Pair{Item: "graphics driver", Reason: "nouveau after a reboot; Debian's driver is not restored"})
			continue
		}
		t.restore(p, inst[p])
		if r := rs[n]; r != nil {
			t.expectWith(r, inst)
		}
		// The recipe's other packages go by name: apt never counts the newest
		// kernel as unused (ADR 0018).
		for q, i := range inst {
			if i.Recipe == n && q != p {
				t.removing[q] = "with " + n
				t.request = append(t.request, q+"-")
			}
		}
	}
	// A recipe still needed by another installed recipe stays.
	for _, r := range sortedKeys(byRecipe) {
		if _, gone := t.removing[byRecipe[r]]; gone || rs[r] == nil {
			continue
		}
		for _, d := range rs[r].Depends {
			if _, ok := byRecipe[d]; ok && contains(names, d) {
				a.errs.Refuse(d, "needed by "+r, "")
				return exitRefused
			}
		}
	}
	// A repository other installed recipes still use is rebuilt without the
	// removed recipes' packages, from its installed key (ADR 0013).
	staying := map[string]bool{}
	for r := range byRecipe {
		if !contains(names, r) {
			staying[r] = true
		}
	}
	rebuilt := map[*catalog.Repository]bool{}
	for _, n := range names {
		if rs[n] == nil || rs[n].Repo == nil || rs[n].Repo.Repack || rebuilt[rs[n].Repo] {
			continue
		}
		q := rs[n].Repo
		rebuilt[q] = true
		pkgs := repoPackages(q, rs, staying)
		if len(pkgs) == 0 {
			continue // the last recipe using it: dovy-repo-<name> goes, unused
		}
		key, err := os.ReadFile(capability.Keyring(q.Name))
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "to rebuild its repository: dovy install "+n, "")
			return exitFailed
		}
		refusal, err := t.repository(q, pkgs, func() ([]byte, error) { return key, nil }, "", nil)
		if err == nil && refusal[0] != "" {
			err = fmt.Errorf("%s: %s", refusal[0], refusal[1])
		}
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "dovy check", "")
			return exitFailed
		}
	}

	// Backports packages that stay return to stable; those left unused go with
	// the recipe.
	leaving, err := leftUnused(t.opts, t.args(nil))
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check that apt works: sudo apt-get check", "")
		return exitFailed
	}
	var others []string // packages of backports recipes that stay
	for r, p := range byRecipe {
		if _, gone := t.removing[p]; !gone && rs[r] != nil && rs[r].Backports {
			others = append(others, rs[r].Packages...)
		}
	}
	var pinned []string // together: one recipe's may need another's
	for _, n := range names {
		if r := rs[n]; r != nil && r.Backports {
			pinned = append(pinned, r.Packages...)
		}
	}
	t.leaveBackports(pinned, others, inst, leaving)

	if len(t.later) > 0 {
		t.restoreI386(leaving)
	}

	t.leaving = leaving
	if len(t.restored) > 0 { // what comes back may take them by a conflict instead
		var gone []string
		for _, n := range names {
			gone = append(gone, byRecipe[n])
		}
		with, err := leftUnused(t.opts, append([]string{"remove"}, gone...))
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check that apt works: sudo apt-get check", "")
			return exitFailed
		}
		for p := range with {
			t.leaving[p] = true
		}
	}
	t.keepFor = func(gone map[string]bool) []ui.Pair { return a.kept(names, rs, inst, gone) }
	var notes []string
	for _, n := range names {
		if r := rs[n]; r != nil && r.UserNotes != "" {
			notes = append(notes, n)
		}
	}
	if len(notes) > 0 {
		t.notices = append(t.notices, ui.Pair{Item: "setup", Reason: "steps for " + strings.Join(notes, ", ") + " are not undone; no effect now"})
	}
	code = a.run(t)
	if cache, err := build.CacheDir(); err == nil && code == exitOK { // also when downloads are kept
		for _, n := range names {
			if r := rs[n]; r != nil {
				for _, s := range r.Sources {
					os.Remove(filepath.Join(cache, "sources", s.SHA256))
				}
			}
		}
	}
	return code
}

// A replaced package with another name is reinstalled; the same name returns
// to Debian's version, with its mark (ADR 0016).
func (t *txn) restore(p string, i pkgInfo) {
	back := map[string]string{}
	for _, x := range splitList(i.Replaced) {
		if f := strings.Fields(x); len(f) == 2 {
			back[f[0]] = f[1]
		}
	}
	if t.restored == nil {
		t.restored = map[string]string{}
	}
	if mark, ok := back[p]; ok {
		if v := apt.Stable(t.opts, []string{p})[p]; v != "" {
			t.down[p] = true
			t.restored[p] = mark
			t.request = append(t.request, p+"="+v)
		}
		delete(back, p)
	}
	if !t.down[p] {
		t.removing[p] = "purged"
		t.request = append(t.request, p+"-")
	}
	for _, n := range sortedKeys(back) {
		if strings.HasSuffix(n, ":i386") { // once it is known which i386 packages stay
			t.later = append(t.later, n+" "+back[n])
			continue
		}
		t.restored[n] = back[n]
		t.request = append(t.request, n)
	}
}

// restoreI386 brings back the i386 packages that i386 packages staying use, or
// that the user installed.
func (t *txn) restoreI386(leaving map[string]bool) {
	out, _ := exec.Command("dpkg-query", "-W", "-f", "${binary:Package}\t${Depends}, ${Recommends}\n").Output()
	stays, used := false, map[string]bool{}
	for _, l := range strings.Split(string(out), "\n") {
		p, deps, _ := strings.Cut(l, "\t")
		if _, here := t.inst[p]; !here || !strings.HasSuffix(p, ":i386") || leaving[p] || t.removing[p] != "" {
			continue
		}
		stays = true
		for _, d := range relNames(deps) {
			used[d+":i386"] = true
		}
	}
	for _, e := range t.later {
		if n, mark, _ := strings.Cut(e, " "); stays && (used[n] || mark == "manual") {
			t.restored[n] = mark
			t.request = append(t.request, n)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func (a *app) kept(names []string, rs map[string]*catalog.Recipe, inst map[string]pkgInfo, removing map[string]bool) []ui.Pair {
	manual := manualPkgs()
	var kept []ui.Pair
	seen := map[string]bool{}
	for _, n := range names {
		r := rs[n]
		if r == nil {
			continue
		}
		for _, m := range r.Members { // a bundle's members are recipes of their own
			if o := rs[m]; o != nil && !contains(names, m) {
				if _, ok := inst[o.Package()]; ok {
					kept = append(kept, ui.Pair{Item: m, Reason: "member of " + n + "; to remove: dovy remove " + m})
				}
			}
		}
		for _, d := range r.Depends { // came with it, a recipe of its own
			if o := rs[d]; o != nil && !contains(names, d) {
				if _, ok := inst[o.Package()]; ok {
					kept = append(kept, ui.Pair{Item: d, Reason: "separate recipe; to remove: dovy remove " + d})
				}
			}
		}
		for _, p := range r.Packages {
			if removing[p] || seen[p] {
				continue
			}
			seen[p] = true
			if _, ok := installedAs(inst, p); !ok {
				continue
			}
			reason := "needed by another package"
			if manual[p] {
				reason = "installed by the user"
			}
			kept = append(kept, ui.Pair{Item: p, Reason: reason})
		}
	}
	var going []string
	for p := range removing {
		going = append(going, p)
	}
	sort.Strings(going)
	for _, p := range going {
		if i, _ := installedAs(inst, p); i.Recipe == "" && i.Capability == "" && changedConfig(p) {
			kept = append(kept, ui.Pair{Item: p, Reason: "removed; changed config kept"})
		}
	}
	return kept
}
