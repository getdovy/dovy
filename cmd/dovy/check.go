package main

import (
	"bytes"
	"fmt"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/state"
	"github.com/getdovy/dovy/internal/ui"
)

// check only reports; it changes nothing.
func (a *app) check() int {
	problems := 0
	ok := func(what string) { a.out.Say(ui.Green, "OK:", what) }
	bad := func(what, fix string) {
		problems++
		a.out.Say(ui.Red, "Problem:", what)
		a.out.Under("fix: " + fix)
	}

	var rs map[string]*catalog.Recipe
	if err := catalog.Verify(a.dir, a.signers); err != nil {
		bad("catalog: "+err.Error(), "dovy update")
	} else if rs, _ = catalog.Load(a.dir, nil); rs == nil {
		bad("catalog: recipes fail their checks", "dovy update")
	} else {
		tag, _ := catalog.Tag(a.dir)
		ok("catalog " + tag + " signed by a trusted key")
		localInputs(rs)
	}

	if j, err := state.Unfinished(state.Dir); err != nil || j != nil {
		what := "journal unreadable"
		if j != nil {
			what = "unfinished: dovy " + j.Command + " " + strings.Join(j.Recipes, " ")
		}
		bad(what, "to recover: dovy upgrade")
	} else {
		ok("no unfinished operation")
	}

	inst, err := dpkgInstalled()
	if err != nil {
		bad("dpkg: "+err.Error(), "sudo dpkg --configure -a")
		return exitFailed
	}
	var ours []string
	for p, i := range inst {
		if i.Recipe != "" || i.Capability != "" {
			ours = append(ours, p)
		}
	}
	sort.Strings(ours)
	// A vendor's package runs the vendor's scripts, which may rewrite its files:
	// reported, not a problem.
	// Each set is checked once: dpkg's output does not say whose file it is.
	var vendor, own []string
	for _, p := range ours {
		if r := rs[inst[p].Recipe]; r != nil && (build.IsDeb(r) || r.Repo != nil && r.Repo.Repack) {
			vendor = append(vendor, p)
		} else {
			own = append(own, p)
		}
	}
	byHand, edited, closed := verify(own)
	theirs, edited2, closed2 := verify(vendor)
	edited, closed = append(edited, edited2...), append(closed, closed2...)
	sort.Strings(edited)
	if len(byHand) > 0 {
		bad("dovy's files changed by hand: "+brief(byHand), "dovy install --reinstall <recipe>")
	} else {
		ok(fmt.Sprintf("files of %d dovy %s as installed", len(ours), plural(len(ours), "package")))
	}
	if len(theirs) > 0 {
		a.out.Say(ui.Dim, "Note:", fmt.Sprintf("%d files changed by vendor scripts: %s", len(theirs), brief(theirs)))
	}
	if len(closed) > 0 {
		a.out.Say(ui.Dim, "Note:", "not readable, not checked: "+brief(closed))
	}
	if len(edited) > 0 {
		a.out.Say(ui.Dim, "Kept:", "edited config files: "+strings.Join(edited, ", ")+"; to restore: dovy install --reinstall --restore-config <recipe>")
	}

	if d := duplicates(); len(d) > 0 {
		bad("apt sources configured more than once: "+strings.Join(d, "; "), "remove duplicates outside /etc/apt/sources.list.d/dovy-*")
	} else {
		ok("no duplicate apt sources")
	}
	// Not a problem: the shell runs, without the recipes' setup.
	for _, sh := range shellNotes() {
		a.out.Say(ui.Dim, "Note:", sh+" does not load dovy's shell setup; to load it:")
		a.out.Raw(loaderLine(sh))
	}

	if rs != nil {
		release, _ := deb.Release("/etc/os-release")
		var hw, rel []string
		for _, i := range inst {
			r := rs[i.Recipe]
			if i.Recipe == "" || r == nil {
				continue
			}
			// A local-build's folder may go: what it installed stays.
			if why := unavailable(r, rs); why != "" && r.Kind != catalog.LocalBuild {
				hw = append(hw, i.Recipe+" ("+why+")")
			}
			if !supports(r, release) {
				rel = append(rel, i.Recipe)
			}
		}
		sort.Strings(hw)
		sort.Strings(rel)
		if len(hw) > 0 {
			bad("hardware checks fail: "+strings.Join(hw, ", "), "dovy remove <recipe>")
		} else {
			ok("installed recipes pass their hardware checks")
		}
		if len(rel) > 0 {
			bad(fmt.Sprintf("not built for Debian %d: %s", release, strings.Join(rel, ", ")), "wait for support, or: dovy remove <recipe>")
		} else {
			ok(fmt.Sprintf("installed recipes support Debian %d", release))
		}
	}
	// Not a problem: downloaded by other programs or an earlier dovy.
	if n, size := aptKeeps(); size >= 500<<20 && !apt.KeepsDownloads() {
		a.out.Say(ui.Dim, "Note:", fmt.Sprintf("apt keeps %d packages (%s) in %s; to delete: dovy clean", n, ui.Bytes(size), aptArchives))
	}
	if problems > 0 {
		return exitFailed
	}
	return exitOK
}

func brief(s []string) string {
	if len(s) <= 5 {
		return strings.Join(s, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(s[:5], ", "), len(s)-5)
}

// verify runs dpkg --verify, spread over the CPUs. Edited conffiles and files
// this user may not read are returned apart.
func verify(pkgs []string) (altered, edited, closed []string) {
	if len(pkgs) == 0 {
		return nil, nil, nil
	}
	n := min(runtime.NumCPU(), len(pkgs))
	groups := make([][]string, n)
	for i, p := range pkgs {
		groups[i%n] = append(groups[i%n], p)
	}
	outs := make([][]byte, n)
	var wg sync.WaitGroup
	for i, g := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], _ = exec.Command("dpkg", append([]string{"--verify"}, g...)...).Output()
		}()
	}
	wg.Wait()
	return verified(string(bytes.Join(outs, []byte("\n"))))
}

// verified reads dpkg --verify's lines, such as "??5?????? c /etc/x.conf".
func verified(out string) (altered, edited, closed []string) {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 3 && f[1] == "c": // or one that may be: --restore-config is for these
			edited = append(edited, f[2])
		case len(f) == 2 && f[0] == "?????????": // nothing could be checked
			closed = append(closed, f[1])
		case len(f) == 2:
			altered = append(altered, f[1])
		}
	}
	sort.Strings(altered)
	sort.Strings(edited)
	sort.Strings(closed)
	return altered, edited, closed
}

// duplicates lists apt's "configured multiple times" warnings.
func duplicates() []string {
	out, _ := exec.Command("apt-cache", "-o", "Debug::NoLocking=1", "policy").CombinedOutput()
	var d []string
	seen := map[string]bool{}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "is configured multiple times") && !seen[l] {
			seen[l] = true
			d = append(d, strings.TrimPrefix(strings.TrimSpace(l), "W: "))
		}
	}
	return d
}
