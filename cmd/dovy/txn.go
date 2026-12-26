package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/fetch"
	"github.com/getdovy/dovy/internal/log"
	"github.com/getdovy/dovy/internal/overlap"
	"github.com/getdovy/dovy/internal/repo"
	"github.com/getdovy/dovy/internal/state"
	"github.com/getdovy/dovy/internal/ui"
)

// Set in test builds: -ldflags "-X main.kernelRelease=7.2.12+bpo-amd64".
var kernelRelease = ""

func runningKernel() string {
	if kernelRelease != "" {
		return kernelRelease
	}
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.TrimSpace(string(b))
}

// txn is one operation: what to build, what apt is asked, and what the plan
// allows apt to do.
type txn struct {
	verb      string            // install, remove
	options   []string          // the command's options, e.g. --reinstall: on retries and in the journal
	names     []string          // the recipes asked for
	release   int               // Debian release, for versions
	build     []*catalog.Recipe // recipes and capabilities to build, in order
	versions  map[string]string // dovy packages to install -> version
	caps      map[string]bool   // capability packages, installed first
	request   []string          // more apt-get install arguments: pkg/suite, pkg=ver, pkg-
	removing  map[string]string // packages the plan removes -> note
	down      map[string]bool   // packages the plan downgrades
	bpo       map[string]string // packages the plan takes from backports -> version
	suite     string            // backports' suite, e.g. trixie-backports
	opts      []string          // apt options to plan with; none: the system's lists are current
	added     bool              // opts has sources, pins or an architecture the system lacks
	i386      bool              // among them the architecture
	releases  map[string]string // the Release files planned with -> their hashes
	inst      map[string]pkgInfo
	system    []ui.Pair                            // System changes
	kept      []ui.Pair                            // Kept
	keepFor   func(gone map[string]bool) []ui.Pair // Kept, once apt's plan is known
	notes     []*catalog.Recipe                    // recipes whose setup steps are shown after install
	src       *sources                             // what the recipes are built from
	recipes   map[string]*catalog.Recipe           // the catalog's
	vendor    map[string]offer                     // recipe -> its repacked repository's package (ADR 0014)
	prebuilt  map[string]string                    // recipe -> .deb there before the plan: a reinstall's copy, or built for an earlier plan
	parts     map[string]string                    // package -> .deb ("" until built) of a recipe with several, installed as dependencies (ADR 0018)
	later     []string                             // replaced i386 packages, "name mark", restored if still used
	restored  map[string]string                    // replaced packages coming back -> mark (ADR 0016)
	unpinned  []string                             // hosts of unpinned repositories (ADR 0017)
	sbNotes   []ui.Pair                            // Secure Boot notes
	notices   []ui.Pair                            // what needs the user, after the run
	reinstall map[string]bool                      // installed packages installed again (--reinstall)
	fromRepo  map[string]bool                      // recipes reinstalled from the local repository's copy, not built
	restoring bool                                 // --restore-config
	configs   []string                             // config files moved aside, then recreated (--restore-config)

	tmp     string
	actions []apt.Action
	unused  map[string]bool
	// leaving: what a removed recipe or a pair's other half leaves unused; apt
	// may remove some because a package of the recipe goes, not as unused.
	leaving  map[string]bool
	final    map[string]bool     // purged after the transaction: i386 packages, then dovy-i386
	warnings []string            // repeated in Notices
	ready    map[string]apt.Size // dovy's packages whose sizes are known: vendors', and those built before
	inexact  bool                // a server did not say how large a source is
	disk     int64               // what the plan adds to the disk
}

// rounds is how often one run makes its plan when apt's packages keep changing.
const rounds = 3

func (t *txn) args(stubs []string) []string {
	a := append([]string{"install"}, t.flags()...)
	return append(append(a, stubs...), t.request...)
}

// marks are the apt marks to set once apt is done, by "auto" and "manual".
func (t *txn) marks(manual map[string]bool) map[string][]string {
	// Packages named only to pick a version stay automatic.
	var auto []string
	for _, r := range t.request {
		n := strings.FieldsFunc(r, func(c rune) bool { return c == '/' || c == '=' })[0]
		if !strings.HasSuffix(r, "-") && !manual[n] {
			auto = append(auto, n)
		}
	}
	for _, p := range sortedKeys(t.reinstall) {
		if !manual[p] { // named to reinstall, which apt marks manual
			auto = append(auto, p)
		}
	}
	marks := map[string][]string{}
	for _, n := range auto {
		if t.restored[n] == "" {
			marks["auto"] = append(marks["auto"], n)
		}
	}
	for _, n := range sortedKeys(t.restored) { // as before the recipe (ADR 0016)
		marks[t.restored[n]] = append(marks[t.restored[n]], n)
	}
	return marks
}

// named is args once dovy's packages are in its repository and the capabilities
// installed. In the plan's order: apt settles a choice (a | b) by what it meets
// first.
func (t *txn) named() []string {
	args, dovy := t.before(), []string{}
	for p, v := range t.versions {
		// Parts come as dependencies, automatic; a reinstall names them,
		// and their mark is put back after.
		if _, part := t.parts[p]; !t.caps[p] && (!part || t.reinstall[p]) {
			dovy = append(dovy, p+"="+v)
		}
	}
	rank := map[string]int{}
	for i, r := range t.build {
		rank[r.Package()] = i + 1
	}
	sort.Slice(dovy, func(i, j int) bool {
		a, b := pkgName(dovy[i]), pkgName(dovy[j])
		if rank[a] != rank[b] {
			return rank[a] < rank[b]
		}
		return dovy[i] < dovy[j]
	})
	return append(args, dovy...) // last: the plan's are files, which apt takes after names
}

// before is the request without what is purged after the transaction.
func (t *txn) before() []string {
	var args []string
	for _, r := range t.request {
		if !t.final[pkgName(r)] {
			args = append(args, r)
		}
	}
	return args
}

func (t *txn) flags() []string {
	if len(t.reinstall) > 0 {
		return []string{"--allow-downgrades", "--reinstall"}
	}
	return []string{"--allow-downgrades"}
}

func (t *txn) retry() string {
	return strings.Join(append(append([]string{"dovy", t.verb}, t.options...), t.names...), " ")
}

// A package only expected to go (expectWith) is not included: apt must still be asked.
func (t *txn) asked() map[string]bool {
	m := map[string]bool{}
	for _, r := range t.request {
		m[pkgName(r)] = true
	}
	return m
}

// simulate also adds what the plan leaves unused.
func (t *txn) simulate(stubs []string) error {
	var base string
	var berr error
	done := make(chan struct{})
	opts := append(append([]string{}, apt.Unused...), t.opts...)
	go func() { base, berr = apt.Simulate(opts, "autoremove"); close(done) }() // independent: at once
	out, err := apt.Simulate(opts, t.args(stubs)...)
	if err != nil && t.followI386(opts, stubs) {
		out, err = apt.Simulate(opts, t.args(stubs)...)
	}
	if <-done; err == nil {
		err = berr
	}
	if err != nil {
		return err
	}
	var before []string
	for _, x := range apt.Parse(base) {
		before = append(before, x.Name)
	}
	t.unused = map[string]bool{}
	// Packages moving to or from backports first: what apt would remove
	// only for them stays, and so do the libraries it uses.
	t.actions = apt.Parse(out)
	followed := len(t.request)
	if err := t.follow(stubs); err != nil {
		return err
	}
	if len(t.request) != followed {
		if out, err = apt.Simulate(opts, t.args(stubs)...); err != nil {
			return err
		}
	}
	if extra := unused(before, apt.NoLongerRequired(out), t.asked()); len(extra) > 0 {
		for _, p := range extra {
			if t.removing[p] == "" { // else the recipe's own package, already noted
				t.unused[p] = true
			}
			t.request = append(t.request, p+"-")
		}
		if out, err = apt.Simulate(t.opts, t.args(stubs)...); err != nil {
			return err
		}
	}
	t.actions = apt.Parse(out)
	asked := len(t.request)
	if err := t.leaveI386(stubs); err != nil {
		return err
	}
	if len(t.request) != asked {
		if out, err = apt.Simulate(t.opts, t.args(stubs)...); err != nil {
			return err
		}
		t.actions = apt.Parse(out)
	}
	for _, x := range t.actions {
		if (x.Op == "Remv" || x.Op == "Purg") && t.leaving[x.Name] && t.removing[x.Name] == "" {
			t.unused[x.Name] = true
		}
	}
	return nil
}

// check lists what apt would do beyond the plan; kernel is set when the plan
// removes the running kernel's package.
func (t *txn) check() (surprises []string, kernel string) {
	running := runningKernel()
	for _, x := range t.actions {
		switch x.Op {
		case "Remv", "Purg":
			if x.Name == "linux-image-"+running || x.Name == "linux-image-"+running+"-unsigned" {
				kernel = x.Name
			}
			if _, ok := t.removing[x.Name]; !ok && !t.unused[x.Name] {
				surprises = append(surprises, "removes "+x.Name+" "+x.Old)
			}
		case "Inst":
			if x.Old != "" && apt.Compare(x.Version, x.Old) < 0 && !t.down[x.Name] {
				surprises = append(surprises, "downgrades "+x.Name+" "+x.Old+" -> "+x.Version)
			}
		}
	}
	return surprises, kernel
}

// onHold are the packages on hold that the plan changes; apt refuses them only
// once it installs. The same version again is no change.
func (t *txn) onHold(held map[string]bool) []string {
	var names []string
	for _, x := range t.actions {
		if held[x.Name] && !(x.Op == "Inst" && x.Version == x.Old) && !contains(names, x.Name) {
			names = append(names, x.Name)
		}
	}
	sort.Strings(names)
	return names
}

func (t *txn) sections(sizes map[string]apt.Size, sources map[string]int64, srcDownload int64) ([]ui.Section, []ui.Count, []ui.Pair) {
	var ins, deps, down, rm, rmDeps []ui.Row
	download, disk := srcDownload+t.toFetch(sizes), int64(0)
	built := false // a package dovy builds: its unpacked size is known only after download
	origins, vendors := t.vendors()
	for _, x := range t.actions {
		switch {
		case x.Op == "Inst" && t.versions[x.Name] != "":
			n := sources[x.Name]
			if s, ok := t.ready[x.Name]; ok { // its control file says
				n = s.Download
				if s.Installed == 0 && n > 0 { // some vendors leave it out
					s.Installed, built = n, true
				}
				disk += s.Installed
				if x.Old != "" {
					disk -= t.inst[x.Name].Size
				}
			} else if n > 0 {
				disk, built = disk+n, true
			}
			note := ""
			switch {
			case t.caps[x.Name]:
				note = "capability"
			case t.reinstall[x.Name] && x.Version == x.Old:
				note = "reinstall"
			case x.Old != "" && t.inst[x.Name].Recipe == "":
				note = "replaces " + x.Old
			}
			ins = append(ins, ui.Row{Name: x.Name, Version: x.Version, Source: "dovy", Size: size(n), Note: note})
		case x.Op == "Inst":
			s := sizes[x.Name]
			disk += s.Installed
			if x.Old != "" { // replaces the installed version's files
				disk -= t.inst[x.Name].Size
			}
			row := ui.Row{Name: x.Name, Version: x.Version, Source: x.Origin, Size: size(s.Download)}
			if n := origins[x.Origin]; n != "" {
				row.Source = n
			}
			switch {
			case x.Old != "" && apt.Compare(x.Version, x.Old) < 0:
				row.Note = "from " + x.Old
				down = append(down, row)
				continue
			case x.Old != "":
				row.Note = "upgrades " + x.Old
			case t.restored[x.Name] != "":
				row.Note = "restored"
			}
			deps = append(deps, row)
		case x.Op == "Remv" || x.Op == "Purg":
			i, ok := t.inst[x.Name]
			if !ok { // multiarch libraries: dpkg names them with their arch
				i = t.inst[x.Name+":amd64"]
			}
			disk -= i.Size
			src := "Debian"
			switch {
			case i.Recipe != "" || i.Capability != "":
				src = "dovy"
			case vendors[x.Name] != "":
				src = vendors[x.Name]
			case strings.Contains(x.Old, "~bpo"):
				src = "Backports"
			}
			row := ui.Row{Name: x.Name, Version: x.Old, Source: src, Size: size(i.Size), Note: t.removing[x.Name]}
			if t.unused[x.Name] {
				rmDeps = append(rmDeps, row)
			} else {
				rm = append(rm, row)
			}
		}
	}
	t.disk = disk
	var secs []ui.Section
	var counts []ui.Count
	add := func(color, title, verb string, rows []ui.Row) {
		if len(rows) > 0 {
			secs = append(secs, ui.Section{Color: color, Title: title, Rows: rows})
			counts = append(counts, ui.Count{Verb: verb, N: len(rows), Unit: plural(len(rows), "package")})
		}
	}
	add(ui.Green, "Installing", "Install", ins)
	add(ui.Green, "Installing dependencies", "Dependencies", deps)
	add(ui.Yellow, "Downgrading", "Downgrade", down)
	add(ui.Red, "Removing", "Remove", rm)
	add(ui.Red, "Removing unused dependencies", "Unused", rmDeps)
	amount := func(n int64, least bool) string {
		switch {
		case least && n == 0:
			return "unknown until downloaded"
		case least:
			return "at least " + ui.Bytes(n)
		}
		return ui.Bytes(n)
	}
	var totals []ui.Pair
	if download > 0 || t.inexact {
		totals = append(totals, ui.Pair{Item: "Download", Reason: amount(download, t.inexact)})
	}
	// Built packages count at their download size, so disk is a lower bound.
	built = built || t.inexact
	switch {
	case disk >= 0:
		totals = append(totals, ui.Pair{Item: "Disk needed", Reason: amount(disk, built)})
	case built:
		totals = append(totals, ui.Pair{Item: "Disk freed", Reason: "at most " + ui.Bytes(-disk)})
	default:
		totals = append(totals, ui.Pair{Item: "Disk freed", Reason: ui.Bytes(-disk)})
	}
	return secs, counts, totals
}

// tight is a summary line for each disk that may be too small for the downloads,
// builds and installed files. A hint only: a compressed disk takes less.
func tight(needs map[string]int64) []ui.Pair {
	type disk struct{ need, free int64 }
	disks := map[uint64]*disk{}
	var order []*disk
	for _, dir := range sortedKeys(needs) {
		p := dir
		fi, err := os.Stat(p)
		for err != nil && p != "/" { // not made yet: on its parent's disk
			p = filepath.Dir(p)
			fi, err = os.Stat(p)
		}
		var fs syscall.Statfs_t
		if err != nil || syscall.Statfs(p, &fs) != nil {
			continue
		}
		dev := fi.Sys().(*syscall.Stat_t).Dev
		if disks[dev] == nil {
			disks[dev] = &disk{free: int64(fs.Bavail) * fs.Bsize}
			order = append(order, disks[dev])
		}
		disks[dev].need += needs[dir]
	}
	var out []ui.Pair
	for _, d := range order {
		if d.need > d.free {
			out = append(out, ui.Pair{Item: "Free space", Reason: fmt.Sprintf("%s available, up to %s needed", ui.Bytes(d.free), ui.Bytes(d.need))})
		}
	}
	return out
}

// size is "-" when it is not known, or nothing.
func size(n int64) string {
	if n <= 0 {
		return "-"
	}
	return ui.Bytes(n)
}

// stubs are control-only .debs of what dovy will build: apt plans with them.
func (t *txn) stubs() ([]string, error) {
	out := filepath.Join(t.tmp, "stubs")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	t.ready = map[string]apt.Size{}
	var debs []string
	for _, r := range t.build {
		version := t.versions[r.Package()]
		controls, files := t.src.packages(r.Name)
		switch d := t.prebuilt[r.Name]; {
		case d != "":
			debs = append(debs, d)
			t.sizeOf(r.Package(), d)
		case len(controls) > 0:
			parts, d, err := build.Stubs(r, controls, version, out)
			if err != nil {
				return nil, err
			}
			debs = append(debs, d)
			for i, p := range parts {
				debs = append(debs, p.Path)
				t.part(p.Package, p.Version, "")
				t.ready[p.Package] = apt.Size{Download: files[i].size, Installed: build.SizeOf(controls[i])}
			}
			t.ready[r.Package()] = apt.Size{} // with parts, it only depends on them
			if len(parts) == 0 {
				t.ready[r.Package()] = apt.Size{Download: files[0].size, Installed: build.SizeOf(controls[0])}
			}
		default:
			stage := filepath.Join(t.tmp, "stage", r.Name)
			if err := os.MkdirAll(stage, 0o755); err != nil {
				return nil, err
			}
			d, err := deb.Build(r, version, stage, out)
			if err != nil {
				return nil, err
			}
			debs = append(debs, d)
		}
	}
	for _, p := range sortedKeys(t.parts) { // of packages there before the plan
		if d := t.parts[p]; d != "" {
			debs = append(debs, d)
			t.sizeOf(p, d)
		}
	}
	return debs, nil
}

func (t *txn) part(pkg, version, path string) {
	if t.parts == nil {
		t.parts = map[string]string{}
	}
	t.parts[pkg], t.versions[pkg] = path, version
}

func (t *txn) prebuild(recipe, path string) {
	if t.prebuilt == nil {
		t.prebuilt = map[string]string{}
	}
	t.prebuilt[recipe] = path
}

// sizeOf reads a built package's sizes: the file's, and once installed.
func (t *txn) sizeOf(pkg, path string) {
	fi, err := os.Stat(path)
	control, cerr := build.Control(path)
	if err == nil && cerr == nil {
		t.ready[pkg] = apt.Size{Download: fi.Size(), Installed: build.SizeOf(control)}
	}
}

// absent are the packages of Debian and vendors that apt has yet to download.
func (t *txn) absent() []string {
	var names []string
	for _, x := range t.actions {
		if x.Op == "Inst" && t.versions[x.Name] == "" && len(archived(x)) == 0 {
			names = append(names, x.Name)
		}
	}
	return names
}

func (t *txn) toFetch(sizes map[string]apt.Size) int64 {
	var n int64
	for _, p := range t.absent() {
		n += sizes[p].Download
	}
	return n
}

func lastLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 512 {
		f.Seek(-512, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	return lines[len(lines)-1]
}

// retryAfter is the next step after a failed download.
func retryAfter(err error, again string) string {
	if full(err.Error()) {
		return "free disk space, then: " + again
	}
	if fetch.Outdated(err) {
		return "dovy update, then: " + again
	}
	return "check the network, then: " + again
}

// full reports whether a program, or apt, failed for want of disk space.
func full(failed string) bool {
	failed = strings.ToLower(failed)
	return strings.Contains(failed, "no space left on device") || strings.Contains(failed, "enough free space")
}

// differences is how apt's plan now differs from the confirmed one; "" for none.
// skip names packages of other steps.
func differences(plan, now []apt.Action, skip map[string]bool) string {
	list := func(as []apt.Action) map[string]string {
		m := map[string]string{}
		for _, x := range as {
			if !skip[x.Name] {
				m[x.Name] += x.Op + " " + x.Version
			}
		}
		return m
	}
	was, is := list(plan), list(now)
	var d []string
	for _, x := range append(append([]apt.Action{}, now...), plan...) {
		if w, i := was[x.Name], is[x.Name]; w != i {
			word := "is now " + x.Version
			switch {
			case i == "":
				word = "no longer changed"
			case x.Op != "Inst":
				word = "removed"
			case w == "":
				word = x.Version + " added"
			}
			d = append(d, x.Name+" "+word)
			was[x.Name], is[x.Name] = "", "" // said
		}
	}
	if n := len(d); n > 3 {
		d = append(d[:3], fmt.Sprintf("%d more", n-3))
	}
	return strings.Join(d, ", ")
}

// run shows the plan and, once confirmed, downloads, builds and installs.
// exitReplan asks for the same command again.
func (a *app) run(t *txn) int {
	what := strings.Join(t.names, " ")
	again := t.retry()
	cache, err := build.CacheDir()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "set HOME or XDG_CACHE_HOME", "")
		return exitFailed
	}
	if t.src == nil {
		t.src = newSources(cache, t.tmp)
	}
	var fresh []*catalog.Recipe // to build: neither a reinstall's copy nor built for an earlier plan
	for _, r := range t.build {
		if m, ok := a.made[r.Name]; ok && m.from == t.from(r) && t.prebuilt[r.Name] == "" {
			t.prebuild(r.Name, m.deb)
			for _, p := range m.parts {
				t.part(p.Package, p.Version, p.Path)
			}
		}
		if t.prebuilt[r.Name] == "" {
			fresh = append(fresh, r)
		}
	}
	a.at("reading vendor packages")
	if err := t.src.err(fresh...); err != nil {
		a.errs.Fail(err.Error(), "unchanged", retryAfter(err, again), "")
		return exitFailed
	}
	stubs, err := t.stubs()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /tmp and dpkg-deb, or report to the recipe's maintainer", "")
		return exitFailed
	}
	a.at("asking apt")
	if err := t.simulate(stubs); err != nil {
		a.errs.Refuse(what, "apt cannot do it", err.Error())
		return exitRefused
	}
	if why, err := t.turing(); err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check the network, then: "+again, "")
		return exitFailed
	} else if why != "" {
		reason, found, _ := strings.Cut(why, "|")
		a.errs.Refuse(what, reason, found)
		return exitRefused
	}
	t.platform()
	surprises, kernel := t.check()
	if kernel != "" {
		a.errs.Refuse(what, "removes the running kernel ("+kernel+")", "reboot into another kernel, then: "+again)
		return exitRefused
	}
	if held := t.onHold(heldPkgs()); len(held) > 0 {
		a.errs.Refuse(what, "changes packages on hold: "+strings.Join(held, ", "),
			"to allow: sudo apt-mark unhold "+strings.Join(held, " ")+", then: "+again)
		return exitRefused
	}
	if len(surprises) > 0 {
		a.errs.Refuse(what, "apt would change packages beyond the plan", strings.Join(surprises, ", "))
		return exitRefused
	}
	if t.keepFor != nil {
		gone := map[string]bool{}
		for _, x := range t.actions {
			if x.Op == "Remv" || x.Op == "Purg" {
				gone[x.Name] = true
			}
		}
		for p := range t.final {
			gone[p] = true
		}
		t.kept = append(t.keepFor(gone), t.kept...)
	}

	// Plan, confirm.
	debian := map[string]string{}
	for _, x := range t.actions {
		if x.Op == "Inst" && t.versions[x.Name] == "" {
			debian[x.Name] = x.Version
		}
	}
	a.at("sizes")
	debSizes := apt.Sizes(t.opts, debian)
	sizes, download, exact := t.src.sizes(fresh)
	t.inexact = !exact
	secs, counts, totals := t.sections(debSizes, sizes, download)
	var ours int64 // dovy's packages, about as large as what they are made of
	for _, r := range fresh {
		ours += sizes[r.Package()]
	}
	totals = append(totals, tight(map[string]int64{aptArchives: t.toFetch(debSizes), cache: download + ours, repo.Dir: ours, "/usr": max(t.disk, 0)})...)
	a.wait.Stop()
	if len(secs) == 0 {
		t.dropBuilt()
		fmt.Fprintln(a.out.Out, "Nothing to do.")
		return exitOK
	}
	// A plan made again is confirmed again, unless identical.
	if plan := fmt.Sprint(t.actions, t.system, t.kept); plan != a.agreed {
		a.out.Blank()
		a.out.Plan(secs)
		if len(t.system) > 0 {
			a.out.Pairs(ui.Cyan, "System changes", t.system)
		}
		if len(t.kept) > 0 {
			a.out.Pairs(ui.Cyan, "Kept", t.kept)
		}
		if len(t.sbNotes) > 0 {
			a.out.Pairs(ui.Yellow, "Notes", t.sbNotes)
		}
		a.out.Summary(counts, totals)
		a.out.Blank()
		if !a.out.Confirm(a.in) {
			t.dropBuilt()
			a.out.Cancelled()
			return exitCancelled
		}
		a.agreed = plan
		a.out.Blank()
	}

	// sudo once, kept fresh for the run; one dovy at a time.
	stop, err := a.sudo()
	if err != nil {
		a.errs.Fail("sudo: "+err.Error(), "unchanged", again, "")
		return exitFailed
	}
	defer stop()
	if _, err := os.Stat(state.Dir); err != nil {
		if err := a.root("install", "-d", "-m", "755", state.Dir); err != nil {
			a.errs.Fail(err.Error(), "unchanged", again, "")
			return exitFailed
		}
	}
	lock, code := a.lock()
	if code != exitOK {
		return code
	}
	defer lock.Close()
	// The release this run used; an older one later is a rollback.
	if tag, err := catalog.Tag(a.dir); err == nil {
		if rec := catalog.Recorded(); rec == "" || catalog.Older(rec, tag) {
			p := filepath.Join(t.tmp, "catalog-release")
			if os.WriteFile(p, []byte(tag+"\n"), 0o644) == nil {
				a.root("install", "-m", "644", p, catalog.RecordPath)
			}
		}
	}
	logf, err := log.Open(t.tmp, time.Now())
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "check /tmp", "")
		return exitFailed
	}
	defer logf.Close()
	logPath := filepath.Join(log.Dir, filepath.Base(logf.Name()))
	defer func() {
		logf.Sync()
		if a.root("install", "-D", "-m", "644", logf.Name(), logPath) == nil {
			a.pruneLogs()
		}
	}()
	fail := func(failed, system, next string) int {
		fmt.Fprintln(logf, "Failed: "+failed)
		if full(failed) {
			if strings.HasPrefix(system, "unchanged") {
				next = again
			}
			next = "free disk space, then: " + next
		}
		a.errs.Fail(failed, system, next, logPath)
		return exitFailed
	}
	manual := manualPkgs()
	// apt-mark's own lines go to the log.
	mark := func(args ...string) error {
		cmd := exec.Command("sudo", append([]string{"--", "apt-mark"}, args...)...)
		cmd.Stdout, cmd.Stderr = logf, logf
		return cmd.Run()
	}

	stopped := func() int {
		a.out.Blank()
		a.out.Cancelled()
		return exitCancelled
	}
	// The packages changed since the plan was made.
	replan := func(why string) int {
		if a.round >= rounds {
			return fail("apt's plan changed "+fmt.Sprint(rounds)+" times: "+why, "unchanged", "wait for other package managers, then: "+again)
		}
		fmt.Fprintln(logf, "Changed: "+why)
		a.out.Say(ui.Yellow, "Changed:", why+"; planning again")
		return exitReplan
	}

	// Download: the system's lists first, when older than the plan's.
	files, absent := t.src.of(fresh), t.absent()
	other, missing := t.moved()
	stale := len(debian) > 0 && (other || missing)
	if len(files)+len(absent) > 0 || stale {
		a.out.Rule("", "Download")
		if stale {
			// An unreachable source keeps its last lists: compare with the plan's.
			a.refreshSystem(logf)
			if apt.Interrupted() {
				return stopped()
			}
			if other, _ = t.moved(); other {
				return replan("package lists")
			}
		}
		if err := a.download(files, t.src.dir()); err != nil {
			return fail(err.Error(), "unchanged", retryAfter(err, again))
		}
		if n := len(debian) - len(absent); n > 0 {
			a.out.Say(ui.Dim, "Cached:", fmt.Sprintf("%d %s in %s", n, plural(n, "package"), aptArchives))
		}
		if len(absent) > 0 {
			args := append(append(append([]string{"install", "--download-only", "--allow-downgrades", "-y"}, apt.Options...), t.sourceOpts()...), pkgArgs(debian)...)
			l := a.stepping(ui.Green, "Fetching", true, t.toFetch(debSizes))
			err := apt.Run(logf, a.aptLine(nil, nil), args...)
			l.Stop()
			if apt.Interrupted() {
				return stopped()
			}
			if f := (apt.Failure{}); errors.As(err, &f) && f.Gone { // published since the plan
				a.refreshSystem(logf)
				if other, _ = t.moved(); other {
					return replan("package lists")
				}
			}
			if err != nil {
				return fail(err.Error(), "unchanged", "check the network, then: "+again)
			}
		}
		a.out.Blank()
	}

	// Build, into the local repository.
	var debs []string
	ready, wait := t.quick(fresh, cache)
	defer wait()
	for _, r := range t.build {
		if m, ok := a.made[r.Name]; ok && m.deb == t.prebuilt[r.Name] { // for an earlier plan, and shown then
			fmt.Fprintln(logf, "Built before: "+m.deb)
			debs = append(debs, m.deb)
			continue
		}
		a.out.Rule("", "Build: "+r.Name)
		if d := t.prebuilt[r.Name]; d != "" {
			fmt.Fprintln(logf, "Reused: "+d)
			a.out.Say(ui.Green, "Reused:", fmt.Sprintf("%s (%s) from the local repository", r.Package(), t.versions[r.Package()]))
			debs = append(debs, d)
			a.out.Blank()
			continue
		}
		if build.Sourced(r) {
			a.out.Say(ui.Yellow, "Building:", "in the sandbox; log: "+build.LogPath(cache, r.Name))
		}
		// The live line counts down from the phase's last duration.
		l := a.out.Live(ui.Yellow, "Building", func(l *ui.Live) (string, string) {
			phase, since := build.Phase()
			if !build.Sourced(r) || phase == "" {
				return r.Name, ""
			}
			return r.Name + "  " + phase + "  " + ui.Countdown(time.Since(since), build.Estimate(cache, r.Name, phase)), lastLine(build.LogPath(cache, r.Name))
		})
		var m made
		if c := ready[r.Name]; c != nil {
			m = <-c
		} else {
			m = t.maker(r, cache)()
		}
		took, built := l.Since(), ""
		l.Stop()
		if m.err != nil {
			return fail(m.err.Error(), "unchanged", "report to the recipe's maintainer: "+r.Maintainer)
		}
		if build.Sourced(r) {
			built = " in " + ui.Duration(took)
		}
		// A vendor's package was planned with its own dependencies.
		_, known := t.ready[r.Package()]
		if missing := t.unplanned(m.deb); !known && len(missing) > 0 {
			return fail(r.Name+" needs "+strings.Join(missing, ", ")+", not in the plan", "unchanged; build kept in "+filepath.Join(cache, "debs"),
				"report to the recipe's maintainer ("+r.Maintainer+"): add them to packages")
		}
		if a.made == nil {
			a.made = map[string]made{}
		}
		a.made[r.Name] = m
		for _, p := range m.parts {
			t.part(p.Package, p.Version, p.Path)
		}
		fmt.Fprintln(logf, "Built: "+m.deb)
		a.out.Say(ui.Green, "Built:", fmt.Sprintf("%s (%s)%s", r.Package(), t.versions[r.Package()], built))
		debs = append(debs, m.deb)
		a.out.Blank()
	}
	for _, p := range sortedKeys(t.parts) {
		debs = append(debs, t.parts[p])
	}
	if conflicts, err := t.overlaps(debs); err != nil {
		return fail(err.Error(), "unchanged", again)
	} else if len(conflicts) > 0 {
		fmt.Fprintln(logf, "Refused: "+strings.Join(conflicts, "; "))
		a.errs.Refuse(what, "files belong to packages that stay; the recipe must list them in replaces", strings.Join(conflicts, "; "))
		return exitRefused
	}
	if len(debs) > 0 {
		if err := repo.Publish(repo.Dir, debs, a.root); err != nil {
			return fail(err.Error(), "unchanged", again)
		}
	}

	// Journal, capabilities, apt update, one transaction.
	holding.Store(true)
	defer holding.Store(false)
	a.out.Rule("", strings.ToUpper(t.verb[:1])+t.verb[1:])
	j := &state.Journal{Command: t.verb, Options: t.options, Recipes: t.names, Started: time.Now().UTC()}
	for _, x := range t.actions {
		j.Packages = append(j.Packages, state.Package{Name: x.Name, Version: x.Version})
	}
	marks := t.marks(manual)
	j.Auto, j.Manual = append(marks["auto"], sortedKeys(t.caps)...), marks["manual"]
	jp, err := j.Encode(t.tmp)
	if err == nil {
		err = a.root("install", "-m", "644", jp, state.JournalPath(state.Dir))
	}
	if err != nil {
		return fail(err.Error(), "unchanged", again)
	}
	clear := func() { a.root("rm", "-f", state.JournalPath(state.Dir)) }
	versions := map[string]string{}
	for _, x := range t.actions {
		versions[x.Name] = x.Version
		if x.Version == "" {
			versions[x.Name] = x.Old
		}
	}
	// cancelled: Ctrl-C since the build, noticed before anything is installed.
	cancelled := func() bool {
		if apt.Interrupted() || stopping.Load() {
			clear()
			stopped()
			return true
		}
		return false
	}
	if len(debs) > 0 {
		err := a.refreshDovy(t, logf, false)
		if cancelled() {
			return exitCancelled
		}
		if err != nil {
			clear()
			return fail(err.Error(), "unchanged", "check "+dovySources+", then: "+again)
		}
	}
	if len(t.caps) > 0 {
		var caps, names []string
		for p := range t.caps {
			caps, names = append(caps, p+"="+t.versions[p]), append(names, p)
		}
		sort.Strings(caps)
		sort.Strings(names)
		if err := apt.Run(logf, a.aptLine(versions, nil), append(append([]string{"install", "-y"}, apt.Options...), caps...)...); err != nil {
			return fail(err.Error(), "unknown; stopped during apt", "sudo dpkg --configure -a")
		}
		now := strings.Join(names, ", ") + " installed; nothing else changed"
		ui.Changed.Store(&now)
		// Capabilities come and go with the recipes that need them.
		if err := mark(append([]string{"auto"}, names...)...); err != nil {
			return fail(err.Error(), "unchanged", "sudo apt-mark auto "+strings.Join(names, " "))
		}
		if cancelled() {
			return exitCancelled
		}
		err := a.refreshDovy(t, logf, true)
		if cancelled() {
			return exitCancelled
		}
		if err != nil {
			clear()
			return fail(err.Error(), "unchanged", "check the network, then: "+again)
		}
	}
	args := t.named()
	skip := map[string]bool{}
	for p := range t.caps {
		skip[p] = true
	}
	for p := range t.final {
		skip[p] = true
	}
	out, err := apt.Simulate(nil, append(append([]string{"install"}, t.flags()...), args...)...)
	if cancelled() { // which also ends a simulation
		return exitCancelled
	}
	if err != nil {
		clear()
		return replan(strings.TrimPrefix(err.Error(), "apt-get -s: "))
	}
	if d := differences(t.actions, apt.Parse(out), skip); d != "" {
		clear()
		return replan(d)
	}
	a.preconfigure(t, debs, logf)
	if cancelled() {
		return exitCancelled
	}
	opts := apt.Options
	if len(t.configs) > 0 { // --restore-config: edited ones aside, dpkg recreates them
		for _, c := range t.configs {
			if _, err := os.Lstat(c); err != nil {
				continue // deleted: recreated as it is
			}
			if err := a.root("mv", "-f", c, c+".dpkg-old"); err != nil {
				clear()
				return fail(err.Error(), "unchanged, except config files before "+c+", moved to <file>.dpkg-old", "to recreate them: "+again)
			}
			fmt.Fprintln(logf, "Moved: "+c+" -> "+c+".dpkg-old")
		}
		opts = apt.RestoreConfig()
	}
	doing := map[string][2]string{"install": {ui.Green, "Installing"}, "remove": {ui.Red, "Removing"}, "upgrade": {ui.Green, "Upgrading"}}[t.verb]
	l := a.stepping(doing[0], doing[1], false, 0)
	err = apt.Run(logf, a.aptLine(versions, &t.warnings), append(append(append([]string{"install", "-y"}, t.flags()...), opts...), args...)...)
	l.Stop()
	if err != nil {
		return fail(err.Error(), "unknown; stopped during apt", "to recover: "+again)
	}
	if apt.Interrupted() {
		return fail("stopped after the apt transaction (Ctrl-C)", "apt transaction complete; later steps not run", "to finish: "+again)
	}

	// dovy's own packages are purged, sources before the next apt update; the
	// repository drops them.
	all := map[string]string{}
	for p := range t.removing {
		all[p] = ""
	}
	for p := range t.unused {
		all[p] = ""
	}
	var purge []string
	left := configOnly()
	for _, p := range sortedKeys(all) {
		i, _ := installedAs(t.inst, p)
		own := i.Recipe != "" || i.Capability != ""
		// Debian's upgrade removes as apt does; config the user changed stays.
		if left[p] && (own || t.verb == "remove" && !changedConfig(p)) {
			purge = append(purge, p)
		}
	}
	if len(purge) > 0 {
		l := a.stepping(ui.Red, "Purging", false, 0)
		err := apt.Run(logf, a.aptLine(versions, &t.warnings), append(append([]string{"purge", "-y", "-o", "APT::Get::AutomaticRemove=false"}, apt.Options...), purge...)...)
		l.Stop()
		if err != nil {
			names := strings.Join(purge, " ")
			return fail(err.Error(), "removed; config left: "+names, "sudo apt-get purge "+names)
		}
	}

	// i386 packages, then dovy-i386, whose postrm removes the architecture
	// once none is left.
	if len(t.final) > 0 {
		var i386 []string
		known, _ := exec.Command("dpkg-query", "-W", "-f", "${binary:Package}\n").Output()
		for _, p := range strings.Fields(string(known)) {
			if t.final[p] && p != capability.I386 {
				i386 = append(i386, p)
			}
		}
		sort.Strings(i386)
		for _, step := range [][]string{i386, {capability.I386}} {
			if len(step) == 0 {
				continue
			}
			pargs := append(append([]string{"purge", "-y", "--allow-remove-essential"}, apt.Options...), step...)
			line := a.aptLine(versions, &t.warnings)
			quiet := func(l string) {
				if !apt.Forced(l) {
					line(l)
				}
			}
			l := a.stepping(ui.Red, "Removing", false, 0)
			err := apt.Run(logf, quiet, pargs...)
			l.Stop()
			if err != nil {
				return fail(err.Error(), "unknown; stopped during apt", "sudo dpkg --configure -a")
			}
		}
		if err := a.refreshSystem(logf); err != nil {
			a.out.Say(ui.Yellow, "Warning:", err.Error())
		}
	}

	for _, m := range []string{"auto", "manual"} {
		if len(marks[m]) == 0 {
			continue
		}
		if err := mark(append([]string{m}, marks[m]...)...); err != nil {
			a.out.Say(ui.Yellow, "Warning:", "could not mark "+strings.Join(marks[m], ", ")+" "+m)
		}
	}

	clear()
	a.tidy(t, logf)
	// Notices, most urgent first. Setup last: its commands are copied from there.
	var notes []ui.Pair
	for _, w := range t.warnings {
		notes = append(notes, ui.Pair{Item: "warning", Reason: w})
	}
	notes = append(notes, t.sbNotes...)
	notes = append(notes, rebootNotice(versions)...)
	notes = append(notes, t.notices...)
	a.out.Blank()
	if len(notes) > 0 {
		a.out.Pairs(ui.Yellow, "Notices", notes) // ends with a blank line
	}
	if steps := append(shellSteps(t.build, t.actions), setupSteps(t.notes)...); len(steps) > 0 {
		a.out.Commands(ui.Cyan, "Setup", steps) // ends with a blank line
	}
	verb := map[string]string{"install": "installed", "remove": "removed", "upgrade": "upgraded"}[t.verb]
	if len(t.reinstall) > 0 {
		verb = "reinstalled"
	}
	if len(t.names) == 0 {
		t.names = []string{"Debian packages"}
	}
	fmt.Fprintln(a.out.Out, a.out.Paint(ui.Green, "Done.")+" "+strings.Join(t.names, ", ")+" "+verb+".")
	return exitOK
}

// overlaps checks dovy's builds and the vendor packages apt just downloaded
// against installed packages that stay (ADR 0016).
func (t *txn) overlaps(built []string) ([]string, error) {
	paths := append([]string{}, built...)
	leaving := map[string]bool{}
	for _, x := range t.actions {
		switch {
		case x.Op == "Remv" || x.Op == "Purg":
			leaving[strings.SplitN(x.Name, ":", 2)[0]] = true
		case x.Op == "Inst" && t.versions[x.Name] == "" && x.Origin != "Backports" && !strings.HasPrefix(x.Origin, "Debian"):
			paths = append(paths, archived(x)...)
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	owners, err := overlap.Owners("/var/lib/dpkg/info")
	if err != nil {
		return nil, err
	}
	var debs []*overlap.Deb
	for _, p := range paths {
		d, err := overlap.Read(p)
		if err != nil {
			return nil, err
		}
		debs = append(debs, d)
	}
	var out []string
	for _, c := range overlap.Check(debs, owners, leaving, overlap.Diverted()) {
		out = append(out, c.String())
	}
	return out, nil
}

// A missed dependency would change apt's plan after confirmation.
func (t *txn) unplanned(deb string) []string {
	out, err := exec.Command("dpkg-deb", "-f", deb, "Depends", "Pre-Depends").Output()
	if err != nil {
		return []string{"(unreadable Depends: " + err.Error() + ")"}
	}
	have := map[string]bool{}
	for p := range t.inst {
		have[strings.SplitN(p, ":", 2)[0]] = true
	}
	for _, x := range t.actions {
		if x.Op == "Inst" {
			have[strings.SplitN(x.Name, ":", 2)[0]] = true
		}
	}
	var missing []string
	for _, l := range strings.Split(string(out), "\n") {
		_, v, _ := strings.Cut(l, ":")
		for _, rel := range strings.Split(v, ",") {
			ok := false
			for _, alt := range strings.Split(rel, "|") {
				if f := strings.Fields(alt); len(f) > 0 && have[strings.SplitN(f[0], ":", 2)[0]] {
					ok = true
				}
			}
			if f := strings.Fields(rel); !ok && len(f) > 0 {
				missing = append(missing, f[0])
			}
		}
	}
	return missing
}

// archived is x's .deb among those apt has downloaded.
func archived(x apt.Action) (debs []string) {
	name, arch, named := strings.Cut(x.Name, ":")
	arches := []string{arch}
	if !named {
		arches = []string{deb.Arch, "all"}
	}
	for _, arch := range arches {
		p := filepath.Join(aptArchives, name+"_"+strings.ReplaceAll(x.Version, ":", "%3a")+"_"+arch+".deb")
		if _, err := os.Stat(p); err == nil {
			debs = append(debs, p)
		}
	}
	return debs
}

// dpkg-preconfigure asks on the terminal first, so the install runs
// non-interactively with the answers.
func (a *app) preconfigure(t *txn, built []string, logf *os.File) {
	debs := append([]string{}, built...)
	for _, x := range t.actions {
		if x.Op != "Inst" || t.versions[x.Name] != "" {
			continue
		}
		debs = append(debs, archived(x)...)
	}
	if len(debs) == 0 {
		return
	}
	cmd := exec.Command("sudo", append([]string{"--", "dpkg-preconfigure"}, debs...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, logf
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(logf, "dpkg-preconfigure: "+err.Error())
		t.warnings = append(t.warnings, "package questions: "+err.Error()+"; defaults used")
	}
}
