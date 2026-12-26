package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/log"
	"github.com/getdovy/dovy/internal/repo"
	"github.com/getdovy/dovy/internal/sandbox"
	"github.com/getdovy/dovy/internal/state"
	"github.com/getdovy/dovy/internal/ui"
)

// A run that succeeds deletes its downloads and builds. Kept: the index, .debs
// built from source, the sandbox's base. A run that fails or is cancelled keeps
// everything for the next. APT::Keep-Downloaded-Packages "true" keeps downloads.

// aptArchives is where apt keeps the packages it downloads; tests change it.
var aptArchives = "/var/cache/apt/archives"

// dropBuilt deletes the .debs built for a plan not confirmed.
func (t *txn) dropBuilt() {
	cache, err := build.CacheDir()
	if err != nil {
		return
	}
	paths := []string{}
	for _, d := range t.prebuilt {
		paths = append(paths, d)
	}
	for _, d := range t.parts {
		paths = append(paths, d)
	}
	for _, p := range paths {
		if filepath.Dir(p) == filepath.Join(cache, "debs") { // never the repository's copy a reinstall used
			os.Remove(p)
		}
	}
}

// tidy runs once a run has succeeded.
func (a *app) tidy(t *txn, logf io.Writer) {
	keep := apt.KeepsDownloads()
	warn := func(what string, err error) {
		if err != nil {
			a.out.Say(ui.Yellow, "Warning:", what+": "+err.Error())
		}
	}

	// The local repository keeps what is installed, without files that can be
	// downloaded again. apt is told when an entry went.
	inst, err := dpkgInstalled()
	if err == nil {
		rs, _ := catalog.Load(a.dir, nil)
		var changed bool
		changed, err = repo.Settle(repo.Dir, ours(inst), func(recipe string) bool { return !keep && downloaded(rs[recipe]) }, a.root)
		if changed && err == nil {
			err = a.refreshDovy(t, logf, false)
		}
	}
	warn("local repository", err)
	if keep {
		return
	}

	l := a.out.Live(ui.Cyan, "Cleaning", func(*ui.Live) (string, string) { return "downloads and builds", "" })
	defer l.Stop()
	var done []apt.Action // Debian's and vendors' packages of this run
	for _, x := range t.actions {
		if x.Op == "Inst" && t.versions[x.Name] == "" {
			done = append(done, x)
		}
	}
	warn("apt's downloads", a.dropArchived(done))
	if cache, err := build.CacheDir(); err == nil {
		dropCache(cache)
	}
}

// dropArchived deletes what apt downloaded of these packages.
func (a *app) dropArchived(done []apt.Action) error {
	var debs []string
	for _, x := range done {
		debs = append(debs, archived(x)...)
	}
	if len(debs) == 0 {
		return nil
	}
	return a.root(append([]string{"rm", "-f", "--"}, debs...)...)
}

// ours are dovy's packages with their versions.
func ours(inst map[string]pkgInfo) map[string]string {
	m := map[string]string{}
	for p, i := range inst {
		if i.Recipe != "" || i.Capability != "" {
			name, _, _ := strings.Cut(p, ":")
			m[name] = i.Version
		}
	}
	return m
}

// downloaded reports whether r's package comes back with a download, not a
// build. A recipe no longer in the catalog does not.
func downloaded(r *catalog.Recipe) bool {
	return r != nil && (r.Kind == catalog.UpstreamBinary || r.Repo != nil && r.Repo.Repack)
}

// dropCache empties dovy's cache except build logs and the sandbox's base. The
// folders stay: one may be a link to another disk.
func dropCache(cache string) {
	for _, d := range []string{"sources", "debs", "build", "vendor"} {
		es, _ := os.ReadDir(filepath.Join(cache, d))
		for _, e := range es {
			sandbox.Remove(filepath.Join(cache, d, e.Name()))
		}
	}
	sandbox.Trim(filepath.Join(cache, "sandbox"))
}

func (a *app) pruneLogs() {
	es, err := os.ReadDir(log.Dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	old := log.Old(names, log.Keep)
	if len(old) == 0 {
		return
	}
	args := []string{"rm", "-f", "--"}
	for _, n := range old {
		args = append(args, filepath.Join(log.Dir, n))
	}
	a.root(args...)
}

// clean deletes dovy's cache and, once confirmed, the packages apt keeps. The
// local repository and the logs are not touched.
func (a *app) clean() int {
	cache, err := build.CacheDir()
	if err != nil {
		a.errs.Fail(err.Error(), "unchanged", "set HOME or XDG_CACHE_HOME", "")
		return exitFailed
	}
	// Not while another dovy builds and installs from it.
	lock, err := state.Lock(state.Dir)
	if err == nil {
		defer lock.Close()
	} else if errors.Is(err, state.ErrBusy) {
		a.errs.Fail("another dovy is running", "unchanged", "wait for it to finish, then: dovy clean", "")
		return exitFailed
	}
	if _, err := os.Lstat(cache); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(a.out.Out, "Nothing to clean: "+cache+" does not exist.")
	} else {
		size := treeSize(cache)
		if err := sandbox.Remove(cache); err != nil { // the sandbox's files belong to subuids
			a.errs.Fail(err.Error(), "partly cleaned", "dovy clean", "")
			return exitFailed
		}
		a.out.Say(ui.Green, "Removed:", fmt.Sprintf("%s (%s)", cache, ui.Bytes(size)))
		fmt.Fprintln(a.out.Out, "Recreated when needed.")
	}
	n, size := aptKeeps()
	if n == 0 || apt.KeepsDownloads() {
		return exitOK
	}
	a.out.Blank()
	a.out.Say(ui.Yellow, "Kept by apt:", fmt.Sprintf("%d %s in %s (%s)", n, plural(n, "package"), aptArchives, ui.Bytes(size)))
	fmt.Fprintln(a.out.Out, "Once confirmed, deleted with: sudo apt-get clean")
	if !a.out.Confirm(a.in) {
		fmt.Fprintln(a.out.Out, "Kept.")
		return exitOK
	}
	stop, err := a.sudo()
	if err != nil {
		a.errs.Fail("sudo: "+err.Error(), "dovy's cache cleaned; apt's unchanged", "sudo apt-get clean", "")
		return exitFailed
	}
	defer stop()
	if err := apt.Run(io.Discard, a.aptLine(nil, nil), append([]string{"clean"}, apt.Options...)...); err != nil {
		a.errs.Fail(err.Error(), "dovy's cache cleaned; apt's possibly in part", "sudo apt-get clean", "")
		return exitFailed
	}
	a.out.Say(ui.Green, "Removed:", fmt.Sprintf("%d %s in %s (%s)", n, plural(n, "package"), aptArchives, ui.Bytes(size)))
	return exitOK
}

// aptKeeps counts the packages apt has kept after installing them.
func aptKeeps() (n int, size int64) {
	debs, _ := filepath.Glob(filepath.Join(aptArchives, "*.deb"))
	for _, d := range debs {
		if fi, err := os.Stat(d); err == nil {
			n, size = n+1, size+fi.Size()
		}
	}
	return n, size
}

func treeSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}
