package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/repo"
	"github.com/getdovy/dovy/internal/sandbox"
	"github.com/getdovy/dovy/internal/state"
	"github.com/getdovy/dovy/internal/ui"
)

// resolve adds depends and bundle members, dependencies first.
func resolve(rs map[string]*catalog.Recipe, names []string) ([]*catalog.Recipe, string) {
	var order []*catalog.Recipe
	seen := map[string]bool{}
	var visit func(n string) string
	visit = func(n string) string {
		if seen[n] {
			return ""
		}
		seen[n] = true
		r := rs[n]
		if r == nil {
			return n
		}
		for _, d := range append(append([]string{}, r.Depends...), r.Members...) {
			if missing := visit(d); missing != "" {
				return missing
			}
		}
		order = append(order, r)
		return ""
	}
	for _, n := range names {
		if missing := visit(n); missing != "" {
			return nil, missing
		}
	}
	return order, ""
}

func (a *app) install(args []string) int {
	var names, opts []string
	for _, x := range args {
		if strings.HasPrefix(x, "-") {
			opts = append(opts, x)
		} else {
			names = append(names, x)
		}
	}
	reinstall, restore := contains(opts, "--reinstall"), contains(opts, "--restore-config")
	retry := "dovy install " + strings.Join(args, " ")
	if code := a.unfinished("install", args); code != exitOK {
		return code
	}
	rs, code := a.load()
	if code != exitOK {
		return code
	}
	a.verified("")
	go manualPkgs() // ready by the time the plan needs it
	defer a.planning()()
	order, missing := resolve(rs, names)
	if missing != "" {
		a.errs.Fail("no recipe "+missing, "unchanged", "dovy search "+missing, "")
		return exitFailed
	}
	release, err := deb.Release("/etc/os-release")
	if err == nil {
		_, err = capability.Codename("/etc/os-release")
	}
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "Debian stable is required", "")
		return exitFailed
	}
	codename, _ := capability.Codename("/etc/os-release")
	inst, err := dpkgInstalled()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check that dpkg works", "")
		return exitFailed
	}
	byRecipe := recipePackages(inst)
	// Hardware first, without the network; dependents inherit.
	var refused []string
	why := ""
	for _, r := range order {
		if w := unavailable(r, rs); w != "" {
			refused, why = append(refused, r.Name), w
		}
	}
	if len(refused) > 0 {
		a.errs.Refuse(strings.Join(refused, ", "), why, "")
		return exitRefused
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
	t := &txn{verb: "install", options: opts, restoring: restore, release: release, versions: map[string]string{}, caps: map[string]bool{},
		removing: map[string]string{}, down: map[string]bool{}, inst: inst, tmp: tmp, src: newSources(cache, tmp), recipes: rs}
	needs := map[string][]string{} // capability -> recipes
	// A bundle member whose other half is installed or asked for is skipped:
	// the user's choice stands.
	member := map[string]string{}
	for _, r := range order {
		for _, m := range r.Members {
			member[m] = r.Name
		}
	}
	var kept []*catalog.Recipe
	var fromBackports []string
	t.suite = codename + "-backports"
	for _, r := range order {
		skip := ""
		if b := member[r.Name]; b != "" && !contains(names, r.Name) {
			for _, c := range r.Conflicts {
				if _, ok := byRecipe[c]; ok || contains(names, c) {
					skip = c
				}
			}
		}
		if skip != "" {
			t.system = append(t.system, ui.Pair{Item: r.Name + " skipped", Reason: skip + " installed (" + member[r.Name] + ")"})
			continue
		}
		kept = append(kept, r)
	}
	order = kept
	current := t.current(order, byRecipe, func(name string) bool { return reinstall && contains(names, name) })
	for _, r := range order {
		if current[r.Name] {
			continue
		}
		if build.Sourced(r) {
			if err := sandbox.Check(); err != nil {
				a.errs.Refuse(r.Name, err.Error(), "")
				return exitRefused
			}
		}
		if !supports(r, release) {
			a.errs.Refuse(r.Name, fmt.Sprintf("supports Debian %v", r.Debian), fmt.Sprintf("Debian %d", release))
			return exitRefused
		}
		v := deb.Version(r, release)
		again := false // installed as the catalog has it: only --reinstall goes on
		wanted := reinstall && contains(names, r.Name)
		p, ok := byRecipe[r.Name]
		if ok && wanted && r.Repo != nil && r.Repo.Repack && apt.Compare(inst[p].Version, v) > 0 {
			v = inst[p].Version // the catalog names the oldest it takes (ADR 0014)
		}
		if ok && inst[p].Version == v {
			if !wanted {
				continue
			}
			again = true
		} else if restore && contains(names, r.Name) {
			// --force-confmiss would act on every package apt installs:
			// only a reinstall of what is there may restore config files.
			a.errs.Refuse(r.Name, "--restore-config needs it installed at the catalog's version", "dovy install "+r.Name+", then: dovy install --reinstall --restore-config "+r.Name)
			return exitRefused
		}
		t.names = append(t.names, r.Name)
		x := capability.Expand(r, rs, codename)
		t.replace(x, byRecipe, inst)
		if again {
			t.again(r, v, inst)
		}
		if build.Sourced(r) && !t.fromRepo[r.Name] {
			why := "network off"
			if r.Network != "" {
				why = "network: " + r.Network
			}
			item := "built from source in the sandbox"
			if r.Local != nil {
				item, why = "built from local files in the sandbox", r.Local.Path+", read only; "+why
			}
			t.system = append(t.system, ui.Pair{Item: item, Reason: r.Name + " (" + why + ")"})
		}
		t.build = append(t.build, x)
		t.versions[r.Package()] = v
		if r.UserNotes != "" {
			t.notes = append(t.notes, r)
		}
		for _, c := range r.Needs() {
			needs[c] = append(needs[c], r.Name)
		}
		if r.Backports && !again { // a reinstall installs dovy's package only
			fromBackports = append(fromBackports, r.Packages...)
		}
	}
	if len(t.build) == 0 {
		fmt.Fprintln(a.out.Out, "Nothing to do: "+strings.Join(names, ", ")+" already installed.")
		return exitOK
	}
	t.sbNotes = secureBoot(t.build)

	// Everything is asked of the network in parallel: apt's lists, sizes, control
	// files, vendors' repositories and keys. No package is downloaded yet.
	lists, err := a.refresh(tmp)
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
		return exitFailed
	}
	defer lists.stop()
	using := map[string]bool{} // recipes installed or coming
	for r := range byRecipe {
		using[r] = true
	}
	var vendor []*catalog.Recipe // repacked: planned as themselves (ADR 0014)
	for _, x := range t.build {
		using[x.Name] = true
		switch {
		case t.fromRepo[x.Name]:
		case x.Repo != nil && x.Repo.Repack:
			vendor = append(vendor, rs[x.Name])
		default:
			t.src.look(x)
		}
	}
	qs, users := repositories(rs, t.names)
	keys := liveKeys(qs)
	a.at("sources")
	sim := newSimConfig()
	if err := t.capabilities(needs, codename, lists.known(), sim); err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /etc/apt and the network, then: "+retry, "")
		return exitFailed
	}
	if len(vendor) > 0 {
		a.at("reading vendor repositories")
		offers, err := t.readOffers(vendor)
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check the network, then: "+retry, "")
			return exitFailed
		}
		for _, r := range vendor {
			o := offers[r.Name]
			if o.Refusal[0] != "" {
				a.errs.Refuse(r.Name, o.Refusal[0], o.Refusal[1])
				return exitRefused
			}
			t.accept(r, o)
			t.system = append(t.system, ui.Pair{Item: capability.Host(r.Repo.URI) + ", repacked", Reason: r.Name})
		}
	}
	for _, q := range qs {
		refusal, err := t.repository(q, repoPackages(q, rs, using), keys[q], strings.Join(users[q], ", "), sim)
		if err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check the network, then: "+retry, "")
			return exitFailed
		}
		if refusal[0] != "" {
			a.errs.Refuse(strings.Join(users[q], " "), refusal[0], refusal[1])
			return exitRefused
		}
	}
	if err := a.withConfig(t, lists, sim); err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /etc/apt and the network, then: "+retry, "")
		return exitFailed
	}

	if len(fromBackports) > 0 {
		t.toBackports(fromBackports)
	}

	// Pairs: the other half goes; its backports packages return to stable
	// unless this half keeps them on backports.
	var halves []string
	for _, x := range t.build {
		r := rs[x.Name]
		if r == nil {
			continue
		}
		for _, c := range r.Conflicts {
			p, ok := byRecipe[c]
			if !ok {
				continue
			}
			t.removing[p] = "replaced by " + r.Name
			t.request = append(t.request, p+"-")
			halves = append(halves, p)
			x.Replaced = inherit(x, inst[p].Replaced)
			if o := rs[c]; o != nil {
				t.expectWith(o, inst)
			}
			if o := rs[c]; o != nil && o.Backports && !r.Backports {
				t.leaveBackports(o.Packages, nil, inst, nil)
			}
		}
	}
	if len(halves) > 0 { // what came with them may go by a conflict
		if t.leaving, err = leftUnused(t.opts, append([]string{"remove"}, halves...)); err != nil {
			a.errs.Fail(err.Error(), "unchanged", "check that apt works: sudo apt-get check", "")
			return exitFailed
		}
		for _, x := range t.build {
			x.Replaced = notWith(x.Replaced, t.leaving)
		}
	}
	return a.run(t)
}

// The other half took away the packages x also replaces, so x's removal must
// bring them back (ADR 0016).
func inherit(x *catalog.Recipe, replaced string) []string {
	out := append([]string{}, x.Replaced...)
	have := map[string]bool{}
	for _, e := range out {
		have[strings.Fields(e)[0]] = true
	}
	for _, e := range splitList(replaced) {
		f := strings.Fields(e)
		if len(f) == 2 && contains(x.Replaces, strings.TrimSuffix(f[0], ":i386")) && !have[f[0]] {
			have[f[0]] = true
			out = append(out, e)
		}
	}
	return out
}

// notWith leaves out what came with the other half: automatic, and unused once
// it goes. Removing x must not bring that back.
func notWith(replaced []string, leaving map[string]bool) []string {
	var out []string
	for _, e := range replaced {
		if p, mark, _ := strings.Cut(e, " "); mark != "auto" || !leaving[p] {
			out = append(out, e)
		}
	}
	return out
}

// localRepo is where a reinstall looks for its copies; tests change it.
var localRepo = repo.Dir

// Copies in the local repository are reused when intact, else rebuilt. Debian's
// and vendors' packages the recipe brings are apt's to reinstall.
func (t *txn) again(r *catalog.Recipe, v string, inst map[string]pkgInfo) {
	if t.reinstall == nil {
		t.reinstall, t.fromRepo = map[string]bool{}, map[string]bool{}
	}
	copies := map[string]string{}
	whole := true
	var mine []string
	for p, i := range inst {
		if i.Recipe != r.Name || i.Version != v {
			continue
		}
		name := strings.SplitN(p, ":", 2)[0]
		t.reinstall[name] = true
		mine = append(mine, name)
		if d, ok := repo.Find(localRepo, name, v); ok {
			copies[name] = d
		} else {
			whole = false
		}
	}
	if t.restoring {
		t.restoreConfig(r, mine)
	}
	if !whole || copies[r.Package()] == "" {
		return
	}
	t.fromRepo[r.Name] = true
	t.prebuild(r.Name, copies[r.Package()])
	for name, d := range copies {
		if name != r.Package() {
			t.part(name, v, d)
		}
	}
}

// An edited config file is moved to <file>.dpkg-old before apt runs; dpkg
// recreates every missing one.
func (t *txn) restoreConfig(r *catalog.Recipe, pkgs []string) {
	_, edited, _ := verify(pkgs)
	if len(edited) == 0 {
		return
	}
	sort.Strings(edited)
	t.configs = append(t.configs, edited...)
	t.system = append(t.system, ui.Pair{Item: "config restored: " + strings.Join(edited, ", "), Reason: r.Name + "; edited copies kept as <file>.dpkg-old"})
}

// A recipe already installed keeps its record of replaced packages (ADR 0016).
func (t *txn) replace(r *catalog.Recipe, byRecipe map[string]string, inst map[string]pkgInfo) {
	if p, ok := byRecipe[r.Name]; ok {
		r.Replaced = splitList(inst[p].Replaced)
		return
	}
	manual := manualPkgs()
	var names []string
	for _, p := range r.Replaces {
		names = append(names, p)
		if p != r.Package() {
			names = append(names, p+":i386") // conflicts and replacements hold for every architecture
		}
	}
	for _, p := range names {
		i, ok := installedAs(inst, p) // a Multi-Arch: same package is name:amd64 to dpkg
		if !ok || i.Recipe != "" {
			continue
		}
		mark := "auto"
		if manual[p] {
			mark = "manual"
		}
		r.Replaced = append(r.Replaced, p+" "+mark)
		if p != r.Package() {
			t.removing[p] = "replaced by " + r.Name
			t.request = append(t.request, p+"-")
		}
	}
}

// apt may remove r's automatic packages by a conflict rather than as unused.
// Manual ones stay surprises.
func (t *txn) expectWith(r *catalog.Recipe, inst map[string]pkgInfo) {
	manual := manualPkgs()
	for _, name := range r.Packages {
		// Where a package of r replaced an i386 one, apt took its i386 copy.
		for _, p := range []string{name, name + ":i386"} {
			if _, ok := installedAs(inst, p); ok && !manual[p] && t.removing[p] == "" {
				t.removing[p] = "with " + r.Name
			}
		}
	}
}

// Asked of apt once per run: the plan is made before anything changes.
var manualPkgs = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{}
	if out, err := exec.Command("apt-mark", "showmanual").Output(); err == nil {
		for _, n := range strings.Fields(string(out)) {
			m[n] = true
		}
	}
	return m
})

// The packages on hold, as apt names them; also ones kept from being installed.
var heldPkgs = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{}
	if out, err := exec.Command("apt-mark", "showhold").Output(); err == nil {
		for _, n := range strings.Fields(string(out)) {
			m[n] = true
		}
	}
	return m
})

func splitList(v string) []string {
	var s []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			s = append(s, x)
		}
	}
	return s
}

// Packages with no stable version (a versioned kernel) or nothing left using
// them are removed; those other backports recipes use are skipped.
func (t *txn) leaveBackports(pinned, others []string, inst map[string]pkgInfo, leaving map[string]bool) {
	manual := manualPkgs()
	keep := map[string]bool{}
	for _, p := range installedDeps(others) {
		keep[p] = true
	}
	var pkgs, unused []string
	for _, p := range installedDeps(pinned) {
		i, ok := installedAs(inst, p)
		if !ok || keep[p] || !strings.Contains(i.Version, "~bpo") {
			continue
		}
		if leaving[p] {
			unused = append(unused, p)
		} else if manual[p] && !contains(pinned, p) {
			continue // the user's own backports package
		} else {
			pkgs = append(pkgs, p)
		}
		// Both architectures need one version, and an i386 copy may stay alone.
		if o, ok := inst[p+":i386"]; ok && strings.Contains(o.Version, "~bpo") && !leaving[p+":i386"] {
			pkgs = append(pkgs, p+":i386")
		}
	}
	for round := 0; len(pkgs) > 0 && round < 10; round++ {
		stable := apt.Stable(t.opts, pkgs)
		for _, p := range pkgs {
			if v := stable[p]; v != "" {
				t.down[p] = true
				t.request = append(t.request, p+"="+v)
			} else {
				t.removing[p] = "from backports"
				t.request = append(t.request, p+"-")
			}
		}
		pkgs = nil
		// Stable's versions may use what backports' do not: that returns too.
		out, err := apt.Simulate(append(append([]string{}, apt.Unused...), t.opts...), t.args(nil)...)
		if err != nil {
			pkgs, unused = unmetBy(unused, t.down, err.Error())
			continue // none: the plan itself reports it
		}
		pkgs, unused = usedAgain(unused, out)
	}
	for _, p := range unused { // removed, named
		t.removing[p] = "from backports"
		t.request = append(t.request, p+"-")
	}
}

// usedAgain splits what was unused by apt's answer: what it neither removes nor
// calls unused is needed.
func usedAgain(unused []string, out string) (needed, still []string) {
	gone := map[string]bool{}
	for _, p := range apt.NoLongerRequired(out) {
		gone[p] = true
	}
	for _, x := range apt.Parse(out) {
		if x.Op == "Remv" || x.Op == "Purg" {
			gone[x.Name] = true
		}
	}
	for _, p := range unused {
		if gone[p] {
			still = append(still, p)
		} else {
			needed = append(needed, p)
		}
	}
	return needed, still
}

// unmetBy splits what was unused by the dependencies apt could not satisfy. An
// i386 copy not there yet is named too, once: the recipe's pin still holds, and
// both architectures need one version.
func unmetBy(unused []string, down map[string]bool, reason string) (needed, still []string) {
	words := map[string]bool{}
	for _, w := range strings.Fields(reason) {
		words[w] = true
	}
	for _, p := range unused {
		if words[p] || words[p+":i386"] {
			needed = append(needed, p)
		} else {
			still = append(still, p)
		}
	}
	for _, p := range append(sortedKeys(down), needed...) {
		if words[p+":i386"] && !down[p+":i386"] {
			needed = append(needed, p+":i386")
		}
	}
	return needed, still
}

func installedDeps(pkgs []string) []string {
	if len(pkgs) == 0 {
		return nil
	}
	args := append([]string{"depends", "--recurse", "--installed", "--no-recommends", "--no-suggests",
		"--no-conflicts", "--no-breaks", "--no-replaces", "--no-enhances"}, pkgs...)
	out, _ := exec.Command("apt-cache", args...).Output()
	seen := map[string]bool{}
	var deps []string
	for _, l := range strings.Split(string(out), "\n") {
		if l == "" || l[0] == ' ' || l[0] == '<' || seen[l] {
			continue
		}
		seen[l] = true
		deps = append(deps, l)
	}
	return deps
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func plural(n int, s string) string {
	if n == 1 {
		return s
	}
	return s + "s"
}

func supports(r *catalog.Recipe, release int) bool {
	for _, d := range r.Debian {
		if d == release {
			return true
		}
	}
	return false
}

func pkgArgs(m map[string]string) []string {
	var s []string
	for n, v := range m {
		s = append(s, n+"="+v)
	}
	sort.Strings(s)
	return s
}

// current are the repacked recipes among rs installed at their vendor's version.
// The catalog's version is only the oldest accepted (ADR 0014).
func (t *txn) current(rs []*catalog.Recipe, byRecipe map[string]string, again func(name string) bool) map[string]bool {
	var ask []*catalog.Recipe
	for _, r := range rs {
		if p, ok := byRecipe[r.Name]; ok && r.Repo != nil && r.Repo.Repack && !again(r.Name) &&
			apt.Compare(t.inst[p].Version, deb.Version(r, t.release)) > 0 {
			ask = append(ask, r)
		}
	}
	if len(ask) == 0 {
		return nil
	}
	offers, _ := t.readOffers(ask) // an error is in the offers it concerns
	is := map[string]bool{}
	for _, r := range ask {
		o := offers[r.Name]
		if o.Refusal[0] != "" {
			t.notices = append(t.notices, ui.Pair{Item: r.Name, Reason: "vendor check failed, kept: " + o.Refusal[0]})
		}
		is[r.Name] = o.Refusal[0] != "" || apt.Compare(t.dovyVersion(r, o), t.inst[byRecipe[r.Name]].Version) <= 0
	}
	return is
}

// aptLine tidies status-channel lines and shows anything else a package prints.
func (a *app) aptLine(versions map[string]string, warnings *[]string) func(string) {
	last := ""
	say := func(color, verb, text string) {
		if verb+text != last { // apt repeats some lines
			a.out.Say(color, verb, text)
		}
		last = verb + text
	}
	return func(l string) {
		if who, ok := apt.Holder(l); ok {
			say(ui.Yellow, "Waiting:", "apt is in use by "+who)
			return
		}
		if s, ok := apt.ParseStatus(l); ok {
			if s.Percent >= 0 && s.Download == a.dl.Load() { // the live line's bar
				a.pct.Store(int64(s.Percent * 100))
			}
			if s.Package != "" && s.Package != "dpkg-exec" && !s.Download { // apt's name for running dpkg
				a.pkg.Store(&s.Package)
			}
			if s.Verb == "" {
				return
			}
			color := ui.Green
			switch s.Verb {
			case "Removing:", "Purging:", "Error:":
				color = ui.Red
			}
			text := s.Package
			if v := versions[s.Package]; v != "" {
				text += " (" + v + ")"
			}
			say(color, s.Verb, text)
			return
		}
		if f, ok := apt.ParseFetch(l); ok {
			// Only changes are printed: refreshed sources, downloads, errors. The rest
			// shows on the live line.
			if f.Package {
				name, _, _ := strings.Cut(f.Text, " ")
				a.pkg.Store(&name)
			}
			switch {
			case f.Kind == "Err":
				say(ui.Red, "Error:", f.Text)
			case f.Kind != "Get" || f.Local:
			case f.Package:
				size := f.Size
				if n := apt.Bytes(f.Size); n >= 0 {
					size = ui.Bytes(n)
				}
				say(ui.Green, "Fetched:", f.Text+" ["+size+"]")
			default:
				say(ui.Green, "Updated:", f.Text)
			}
			return
		}
		if s, ok := strings.CutPrefix(l, "Ctrl-C: "); ok {
			say(ui.Yellow, "Ctrl-C:", s)
			return
		}
		if w, ok := apt.Warning(l); ok {
			say(ui.Yellow, "Warning:", w)
			return
		}
		if strings.HasPrefix(l, "debconf: ") && warnings != nil {
			*warnings = append(*warnings, l) // a question answered with its default
		}
		if !apt.Chatter(l) {
			a.out.Tool(l)
		}
	}
}

func notInstalled(pkg string) bool {
	out, _ := exec.Command("dpkg-query", "-W", "-f", "${db:Status-Abbrev}", pkg).Output()
	return !isInstalled(string(out))
}

// rebootNotice: the packages of this run that need a reboot.
func rebootNotice(versions map[string]string) []ui.Pair {
	var out []ui.Pair
	if b, err := os.ReadFile("/run/reboot-required.pkgs"); err == nil {
		var reboot []string
		for _, n := range strings.Fields(string(b)) {
			if _, ok := versions[n]; ok && !notInstalled(n) {
				reboot = append(reboot, n)
			}
		}
		if len(reboot) > 0 {
			out = append(out, ui.Pair{Item: "reboot", Reason: "required by " + strings.Join(reboot, ", ")})
		}
	}
	return out
}

// setupSteps: each recipe's setup commands, one row per line, the recipe named on
// the first.
func setupSteps(rs []*catalog.Recipe) []ui.Pair {
	var out []ui.Pair
	for _, r := range rs {
		if r.UserNotes == "" {
			continue
		}
		for i, l := range strings.Split(strings.TrimSpace(r.UserNotes), "\n") {
			item := ""
			if i == 0 {
				item = r.Name
			}
			out = append(out, ui.Pair{Item: item, Reason: l})
		}
	}
	return out
}

// unfinished recovers dpkg once confirmed, then resumes the earlier plan, unless
// it is the current command. exitOK: the current command continues.
func (a *app) unfinished(command string, args []string) int {
	j, err := state.Unfinished(state.Dir)
	if err != nil {
		a.errs.Fail("journal: "+err.Error(), "unknown", "sudo dpkg --configure -a", "")
		return exitFailed
	}
	if j == nil {
		return exitOK
	}
	what := j.Command + " " + strings.Join(j.Recipes, " ")
	a.out.Rule(ui.Yellow, "Unfinished")
	a.out.KV("Operation", "dovy "+what+", started "+j.Started.Local().Format("2006-01-02 15:04"))
	a.out.KV("Recovery", "sudo dpkg --configure -a, then apt-get -f install, then the plan")
	a.out.Blank()
	if !a.out.Confirm(a.in) {
		a.out.Cancelled()
		return exitCancelled
	}
	stop, err := a.sudo()
	if err != nil {
		a.errs.Fail("sudo: "+err.Error(), "possibly half-installed", "dovy "+what, "")
		return exitFailed
	}
	defer stop()
	if err := a.root("dpkg", "--configure", "-a"); err != nil {
		a.errs.Fail("dpkg --configure -a: "+err.Error(), "possibly half-installed", "sudo dpkg --configure -a", "")
		return exitFailed
	}
	if err := apt.Run(io.Discard, a.aptLine(nil, nil), append([]string{"install", "-f", "-y"}, apt.Options...)...); err != nil {
		a.errs.Fail(err.Error(), "possibly half-installed", "sudo apt-get -f install", "")
		return exitFailed
	}
	inst, err := dpkgInstalled()
	if err != nil {
		a.errs.Fail(err.Error(), "dpkg recovered; journal left", "check that dpkg works", "")
		return exitFailed
	}
	// The plan is made again from what is installed: it no longer knows these.
	for _, m := range []struct {
		mark string
		pkgs []string
	}{{"auto", j.Auto}, {"manual", j.Manual}} {
		var here []string
		for _, p := range m.pkgs {
			if _, ok := installedAs(inst, p); ok {
				here = append(here, p)
			}
		}
		if len(here) == 0 {
			continue
		}
		if out, err := exec.Command("sudo", append([]string{"--", "apt-mark", m.mark}, here...)...).CombinedOutput(); err != nil {
			a.out.Say(ui.Yellow, "Warning:", "could not mark "+strings.Join(here, ", ")+" "+m.mark+": "+strings.TrimSpace(string(out)))
		}
	}
	if err := a.root("rm", "-f", state.JournalPath(state.Dir)); err != nil {
		a.errs.Fail(err.Error(), "dpkg recovered; journal left", "sudo rm "+state.JournalPath(state.Dir), "")
		return exitFailed
	}
	// Installed packages no longer need their downloads.
	if !apt.KeepsDownloads() {
		var done []apt.Action
		for _, p := range j.Packages {
			if i, ok := installedAs(inst, p.Name); ok && i.Version == p.Version {
				done = append(done, apt.Action{Name: p.Name, Version: p.Version})
			}
		}
		a.dropArchived(done)
	}
	a.out.Say(ui.Green, "Recovered:", "dpkg is consistent; planning again: dovy "+what)
	a.out.Blank()
	was := append(append([]string{}, j.Options...), j.Recipes...)
	if j.Command == command && (command == "upgrade" || strings.Join(was, " ") == strings.Join(args, " ")) {
		return exitOK
	}
	switch j.Command {
	case "install":
		return a.planned(func() int { return a.install(was) })
	case "remove":
		return a.planned(func() int { return a.remove(j.Recipes) })
	case "upgrade":
		return a.planned(a.upgrade)
	}
	return exitOK
}

func (a *app) lock() (*os.File, int) {
	f, err := state.Lock(state.Dir)
	if errors.Is(err, state.ErrBusy) {
		a.errs.Fail("another dovy is running", "unchanged", "wait for it to finish", "")
		return nil, exitFailed
	}
	if err != nil {
		a.errs.Fail("lock: "+err.Error(), "unchanged", "check "+state.Dir, "")
		return nil, exitFailed
	}
	return f, exitOK
}

// sudo keeps the timestamp fresh until stop. It asks through a command:
// "-v" wants a password when any of the user's rules does, NOPASSWD or not.
func (a *app) sudo() (stop func(), err error) {
	cmd := exec.Command("sudo", "--", "true")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	begun := time.Now()
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	if time.Since(begun) > 150*time.Millisecond { // it asked: the answer ended a line
		ui.Typed()
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				exec.Command("sudo", "-n", "-v").Run()
			}
		}
	}()
	return func() { close(done) }, nil
}
