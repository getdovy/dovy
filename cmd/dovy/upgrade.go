package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/ui"
)

// upgrade is one plan for the catalog, dovy's packages and Debian's
// dist-upgrade, removals shown.
func (a *app) upgrade() int {
	if code := a.unfinished("upgrade", nil); code != exitOK {
		return code
	}
	cache, err := build.CacheDir()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "set HOME or XDG_CACHE_HOME", "")
		return exitFailed
	}
	tmp, err := workdir()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
		return exitFailed
	}
	defer os.RemoveAll(tmp)
	lists, err := a.refresh(tmp) // while the catalog is updated and read
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
		return exitFailed
	}
	defer lists.stop()
	if a.round == 1 { // a plan made again is made from the same catalog
		if code := a.update(); code != exitOK {
			return code
		}
	}
	rs, code := a.load()
	if code != exitOK {
		return code
	}
	defer a.planning()()
	release, err := deb.Release("/etc/os-release")
	codename, cerr := capability.Codename("/etc/os-release")
	if err == nil {
		err = cerr
	}
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "Debian stable is required", "")
		return exitFailed
	}
	inst, err := dpkgInstalled()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check that dpkg works", "")
		return exitFailed
	}
	byRecipe := recipePackages(inst)
	t := &txn{verb: "upgrade", release: release, versions: map[string]string{}, caps: map[string]bool{},
		removing: map[string]string{}, down: map[string]bool{}, inst: inst, tmp: tmp, src: newSources(cache, tmp), recipes: rs}

	// What cannot be upgraded is reported with what to do.
	notice := func(name, why string) { t.notices = append(t.notices, ui.Pair{Item: name, Reason: why}) }
	needs := map[string][]string{}
	using := map[string]bool{}
	held := heldPkgs()
	onHold := func(name string) bool {
		p := byRecipe[name]
		if p != "" && held[p] {
			notice(name, "on hold, kept; to upgrade: sudo apt-mark unhold "+p)
			return true
		}
		return false
	}
	add := func(r *catalog.Recipe) {
		x := capability.Expand(r, rs, codename)
		t.replace(x, byRecipe, inst)
		t.names = append(t.names, r.Name)
		t.build = append(t.build, x)
		t.versions[r.Package()] = deb.Version(r, release)
		if setupChanged(r, inst[byRecipe[r.Name]]) {
			t.notes = append(t.notes, r)
		}
	}
	// dovy first, alone: the new dovy plans the rest after a restart.
	if r := rs["dovy"]; r != nil && byRecipe["dovy"] != "" && !held[byRecipe["dovy"]] && supports(r, release) &&
		apt.Compare(deb.Version(r, release), inst[byRecipe["dovy"]].Version) > 0 {
		if os.Getenv(Restarted) != "" { // upgraded and restarted, yet still old: never loop
			a.errs.Fail("dovy is still "+inst[byRecipe["dovy"]].Version+" after upgrading itself to "+deb.Version(r, release),
				"unchanged", "install the newest dovy from https://github.com/getdovy/dovy/releases", "")
			return exitFailed
		}
		t.src.look(r)
		add(r)
		notice("dovy", "upgraded first; the rest follows")
		if err := a.withConfig(t, lists, newSimConfig()); err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
			return exitFailed
		}
		if code := a.run(t); code != exitOK {
			return code
		}
		return exitRestart
	}
	// Newer versions and new members are added once their servers have answered;
	// repacked ones once their repositories offer something newer (ADR 0014).
	var coming, repacked []*catalog.Recipe
	by := map[string][]string{} // a new recipe -> those it comes with
	begin := func(r *catalog.Recipe) {
		if r.Repo != nil && r.Repo.Repack {
			repacked = append(repacked, r)
			return
		}
		coming = append(coming, r)
		t.src.look(r)
	}
	uses := func(r *catalog.Recipe) {
		using[r.Name] = true
		for _, c := range r.Needs() {
			needs[c] = append(needs[c], r.Name)
		}
	}
	for _, name := range sortedKeys(byRecipe) {
		r := rs[name]
		switch {
		case r == nil:
			notice(name, "dropped from the catalog: dovy remove "+name)
			continue
		case !supports(r, release):
			notice(name, fmt.Sprintf("not built for Debian %d, kept; to remove: dovy remove %s", release, name))
			continue
		}
		if gone(r) { // its folder is gone or empty: what is installed stays
			continue
		}
		if why := unavailable(r, rs); why != "" {
			notice(name, why+": dovy remove "+name+" (and recipes that depend on it)")
			continue
		}
		if r.Successor != "" {
			notice(name, "succeeded by "+r.Successor+": dovy install "+r.Successor+", then: dovy remove "+name)
		}
		uses(r)
		if r.Repo != nil && r.Repo.Repack {
			begin(r)
			continue
		}
		if name == "dovy" && apt.Compare(inst[byRecipe[name]].Version, deb.Version(r, release)) > 0 {
			continue // a dovy newer than its recipe (installed from the release page) stays
		}
		if inst[byRecipe[name]].Version != deb.Version(r, release) {
			if onHold(name) {
				continue
			}
			begin(r)
		}
		// New members and dependencies come with it, recursively; pairs stand.
		var visit func(parent string, names []string)
		visit = func(parent string, names []string) {
			for _, m := range names {
				o := rs[m]
				if o == nil || byRecipe[m] != "" {
					continue
				}
				known := by[m] != nil
				paired := false
				for _, c := range o.Conflicts {
					paired = paired || byRecipe[c] != ""
				}
				if !paired && supports(o, release) && unavailable(o, rs) == "" {
					by[m] = append(by[m], parent)
					if !known {
						begin(o)
						visit(m, o.Depends)
					}
				} else if contains(r.Depends, m) {
					notice(name, "needs "+m+", not available here: dovy show "+m)
				}
			}
		}
		visit(name, append(append([]string{}, r.Members...), r.Depends...))
	}
	keys := map[*catalog.Repository]keyOf{}
	if qs, _ := repositories(rs, append(sortedKeys(using), sortedKeys(by)...)); len(qs) > 0 {
		keys = liveKeys(qs)
	}
	var offers map[string]offer
	if len(repacked) > 0 {
		a.at("reading vendor repositories")
		offers, _ = t.readOffers(repacked) // an error is in the offers it concerns
	}
	a.at("reading vendor packages")
	left := map[string]string{} // recipe -> what its vendor answered
	for _, r := range coming {
		err := t.src.err(r)
		if key := keys[r.Repo]; err == nil && key != nil && byRecipe[r.Name] == "" {
			_, err = key()
		}
		if err != nil {
			left[r.Name] = err.Error()
		}
	}
	for _, r := range repacked {
		if o := offers[r.Name]; o.Refusal[0] != "" {
			left[r.Name] = o.Refusal[0]
		}
	}
	all := append(append([]*catalog.Recipe{}, coming...), repacked...)
	leaveOut(left, all, by)
	for _, r := range all {
		why, out := left[r.Name]
		switch {
		case !out:
		case byRecipe[r.Name] != "":
			notice(r.Name, "vendor check failed, kept: "+why)
		case why != "":
			notice(r.Name, "vendor check failed, not installed: "+why)
		}
		if _, isNew := by[r.Name]; isNew && !out {
			uses(r)
		}
	}
	for _, r := range coming {
		if _, out := left[r.Name]; !out {
			add(r)
		}
	}
	for _, r := range repacked {
		if _, out := left[r.Name]; out {
			continue
		}
		o := offers[r.Name]
		if p := byRecipe[r.Name]; p != "" && apt.Compare(t.dovyVersion(r, o), inst[p].Version) <= 0 || onHold(r.Name) {
			continue
		}
		add(r)
		t.accept(r, o)
	}
	for _, x := range t.build {
		if build.Sourced(x) {
			build.Refresh = true // the sandbox's base is remade (ADR 0015)
		}
	}

	// Capability content and repository keys are checked again; a change
	// rebuilds them.
	sim := newSimConfig()
	if err := t.capabilities(needs, codename, lists.known(), sim); err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /etc/apt and the network, then: dovy upgrade", "")
		return exitFailed
	}
	qs, users := repositories(rs, sortedKeys(using))
	for _, q := range qs {
		refusal, err := t.repository(q, repoPackages(q, rs, using), keys[q], strings.Join(users[q], ", "), sim)
		if _, have := inst[capability.Package("repo-"+q.Name)]; have && err != nil {
			notice(capability.Host(q.URI), "key not checked, installed one kept: "+err.Error())
			continue
		}
		if err == nil && refusal[0] != "" {
			err = fmt.Errorf("%s: %s", refusal[0], refusal[1])
		}
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check the network, then: dovy upgrade", "")
			return exitFailed
		}
	}
	if err := a.withConfig(t, lists, sim); err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /etc/apt and the network, then: dovy upgrade", "")
		return exitFailed
	}

	// A backports recipe that comes now has no pin yet: asked for, as install does.
	t.suite = codename + "-backports"
	if names := backportsPackages(t.build, rs); len(names) > 0 {
		t.toBackports(names)
	}

	// Debian's dist-upgrade goes into the same transaction.
	if code := t.distUpgrade(a); code != exitOK {
		return code
	}
	if len(t.build) == 0 && len(t.request) == 0 {
		said := "Everything is up to date."
		switch {
		case len(left) > 0:
			said = "Nothing else to upgrade."
		case lists.err != nil:
			said = "Nothing to upgrade; package lists not refreshed."
		}
		fmt.Fprintln(a.out.Out, said)
		a.showNotices(t.notices)
		return exitOK
	}
	return a.run(t)
}

// backportsPackages are Debian's packages of the backports recipes in build,
// as the catalog lists them: build's also name dovy's capability packages.
func backportsPackages(build []*catalog.Recipe, rs map[string]*catalog.Recipe) []string {
	var names []string
	for _, x := range build {
		if r := rs[x.Name]; r != nil && r.Backports {
			names = append(names, r.Packages...)
		}
	}
	return names
}

// leaveOut adds to left the recipes that need one left out, and new recipes whose
// parents are all left out (those without a reason).
func leaveOut(left map[string]string, rs []*catalog.Recipe, by map[string][]string) {
	for changed := true; changed; {
		changed = false
		for _, r := range rs {
			if _, out := left[r.Name]; out {
				continue
			}
			for _, d := range append(append([]string{}, r.Members...), r.Depends...) {
				if why, out := left[d]; out && by[d] != nil && !changed {
					left[r.Name], changed = "needs "+d+": "+why, true
				}
			}
			alone := len(by[r.Name]) > 0
			for _, parent := range by[r.Name] {
				_, out := left[parent]
				alone = alone && out
			}
			if _, out := left[r.Name]; alone && !out {
				left[r.Name], changed = "", true
			}
		}
	}
}

// setupChanged: setup steps are shown on upgrade when they differ from those the
// installed package was built with, or it predates X-Dovy-Setup.
func setupChanged(r *catalog.Recipe, installed pkgInfo) bool {
	return r.SetupHash() != "" && installed.Setup != r.SetupHash()
}

// distUpgrade never removes dovy's own packages.
func (t *txn) distUpgrade(a *app) int {
	out, err := apt.Simulate(t.opts, "dist-upgrade")
	if err != nil {
		a.errs.Refuse("upgrade", "apt cannot upgrade", err.Error())
		return exitRefused
	}
	reqs, removing, dovy := upgradeRequests(apt.Parse(out), t.versions, t.inst)
	if len(dovy) > 0 {
		a.errs.Refuse("upgrade", "Debian's upgrade would remove dovy's packages", strings.Join(dovy, ", "))
		return exitRefused
	}
	t.request = append(t.request, reqs...)
	for p, why := range removing {
		t.removing[p] = why
	}
	return exitOK
}

func upgradeRequests(as []apt.Action, ours map[string]string, inst map[string]pkgInfo) (reqs []string, removing map[string]string, dovy []string) {
	removing = map[string]string{}
	for _, x := range as {
		if ours[x.Name] != "" {
			continue
		}
		switch x.Op {
		case "Inst":
			reqs = append(reqs, x.Name+"="+x.Version)
		case "Remv", "Purg":
			if i := inst[x.Name]; i.Recipe != "" || i.Capability != "" {
				dovy = append(dovy, x.Name)
				continue
			}
			reqs = append(reqs, x.Name+"-")
			removing[x.Name] = "removed by Debian's upgrade"
		}
	}
	return reqs, removing, dovy
}

func (a *app) showNotices(n []ui.Pair) {
	if len(n) == 0 {
		return
	}
	a.out.Blank()
	a.out.Pairs(ui.Yellow, "Notices", n)
}
