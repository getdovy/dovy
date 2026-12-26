package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/repo"
	"github.com/getdovy/dovy/internal/state"
	"github.com/getdovy/dovy/internal/ui"
)

// A plan made with old lists may differ from what apt does later, and name files
// the mirrors no longer have. So lists are refreshed first, in a private copy;
// the system's are root's, and wait for the plan to be confirmed.

// systemLists is where apt keeps its lists; tests change it.
var systemLists = "/var/lib/apt/lists"

// aptLists is the copy one plan is made with.
type aptLists struct {
	dir  string // the lists, and apt's configuration and cache beside them
	ctx  context.Context
	stop func()          // ends a refresh nothing waits for, before its folder goes
	done chan struct{}   // refreshed
	err  error           // why some lists could not be, and are the system's
	only map[string]bool // Release files of sources only the plan has
}

func (l *aptLists) path(name string) string { return filepath.Join(l.dir, name) }

// known is the folder with the system's Release files: apt's own, or the
// refreshed copy when apt has none yet.
func (l *aptLists) known() string {
	if m, _ := filepath.Glob(filepath.Join(systemLists, "*Release")); len(m) > 0 {
		return systemLists
	}
	<-l.done
	return l.path("lists")
}

// refresh updates a copy of the lists in the background. A plan made again uses
// the system's: root updated them.
func (a *app) refresh(tmp string) (*aptLists, error) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &aptLists{dir: filepath.Join(tmp, "apt"), ctx: ctx, done: make(chan struct{}), only: map[string]bool{}}
	l.stop = func() { cancel(); <-l.done }
	for _, d := range []string{"lists/partial", "cache/archives/partial"} {
		if err := os.MkdirAll(l.path(d), 0o755); err != nil {
			cancel()
			return nil, err
		}
	}
	// Linked, not copied: hundreds of MB, often in a /tmp held in memory. apt
	// replaces a changed list with its own file.
	system, _ := filepath.Glob(filepath.Join(systemLists, "*_*"))
	for _, p := range system {
		if err := os.Symlink(p, l.path("lists/"+filepath.Base(p))); err != nil {
			cancel()
			return nil, err
		}
	}
	if a.round > 1 {
		close(l.done)
		return l, nil
	}
	go func() {
		l.err = l.update("lists", "-o", "Acquire::Retries=1", "-o", "Acquire::http::Timeout=10", "-o", "Acquire::https::Timeout=10")
		close(l.done)
	}()
	return l, nil
}

// update runs apt-get update as the user, into one of l's folders.
func (l *aptLists) update(into string, opts ...string) error {
	// The hooks are for root's updates (AppStream, command-not-found).
	conf := l.path("user.conf")
	const hooks = "#clear APT::Update::Pre-Invoke;\n#clear APT::Update::Post-Invoke;\n#clear APT::Update::Post-Invoke-Success;\n"
	if err := os.WriteFile(conf, []byte(hooks), 0o644); err != nil {
		return err
	}
	args := append([]string{"update", "-q", "-c=" + conf, "-o", "Dir::State::Lists=" + l.path(into), "-o", "Dir::Cache=" + l.path("cache"),
		"-o", "Debug::NoLocking=1", "-o", "APT::Get::List-Cleanup=0", "-o", "APT::Update::Error-Mode=any",
		"-o", "pkgCacheFile::Generate=false", "-o", "Acquire::Languages=none"}, opts...)
	// Packages only, not apt-file's Contents or AppStream's DEP-11.
	dump, _ := exec.Command("apt-config", "dump", "Acquire::IndexTargets::deb").Output()
	for name := range targets(string(dump)) {
		if name != "Packages" {
			args = append(args, "-o", "Acquire::IndexTargets::deb::"+name+"::DefaultEnabled=false")
		}
	}
	cmd := exec.CommandContext(l.ctx, "apt-get", args...)
	cmd.WaitDelay = time.Second // its download helpers hold the output open
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New(apt.Errors(string(out), err))
	}
	return nil
}

// targets reads the names of the files apt fetches from a source, from lines
// such as: Acquire::IndexTargets::deb::Contents-deb::MetaKey "...";
func targets(dump string) map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Split(dump, "\n") {
		if f := strings.Split(l, "::"); len(f) > 4 && f[2] == "deb" {
			m[f[3]] = true
		}
	}
	return m
}

var bothArchitectures = []string{"-o", "APT::Architectures::=amd64", "-o", "APT::Architectures::=i386"}

// add gives the plan c's sources and pins, and fetches their lists.
func (l *aptLists) add(c *simConfig) error {
	for _, d := range []string{"parts", "prefs", "keys", "fresh", "new/partial"} {
		if err := os.MkdirAll(l.path(d), 0o755); err != nil {
			return err
		}
	}
	copyAll := `cp /etc/apt/sources.list.d/* "$1"/ 2>/dev/null; cp /etc/apt/preferences.d/* "$2"/ 2>/dev/null; true`
	if err := exec.Command("sh", "-c", copyAll, "sh", l.path("parts"), l.path("prefs")).Run(); err != nil {
		return err
	}
	for d, files := range map[string]map[string]string{"parts": c.sources, "prefs": c.prefs, "keys": c.keys, "fresh": c.sources} {
		for name, text := range files {
			p := filepath.Join(l.path(d), name)
			if text == "" {
				os.Remove(p)
			} else if err := os.WriteFile(p, []byte(strings.ReplaceAll(text, "@KEYS@", l.path("keys"))), 0o644); err != nil {
				return err
			}
		}
	}
	var old error
	if fresh, _ := os.ReadDir(l.path("fresh")); len(fresh) > 0 {
		opts := []string{"-o", "Dir::Etc::SourceList=/dev/null", "-o", "Dir::Etc::SourceParts=" + l.path("fresh")}
		if c.i386 {
			opts = append(opts, bothArchitectures...)
		}
		if err := l.update("new", opts...); err != nil {
			for name, text := range c.sources {
				if _, have := os.Stat(filepath.Join(filepath.Dir(dovySources), name)); text != "" && have != nil {
					return err
				}
			}
			old = err // the system has them all: their last lists are used
		}
	}
	<-l.done
	if l.err == nil {
		l.err = old
	}
	got, _ := filepath.Glob(l.path("new/*_*"))
	for _, p := range got {
		name := filepath.Base(p)
		if _, err := os.Lstat(filepath.Join(systemLists, name)); err != nil {
			l.only[name] = true
		}
		if err := os.Rename(p, l.path("lists/"+name)); err != nil {
			return err
		}
	}
	if c.i386 { // every source has a second list to fetch
		l.err = l.update("lists", append([]string{"-o", "Dir::Etc::SourceParts=" + l.path("parts")}, bothArchitectures...)...)
	}
	return nil
}

// changed reports whether the refresh found anything newer than the system has.
func (l *aptLists) changed() bool {
	files, _ := filepath.Glob(l.path("lists/*_*"))
	for _, p := range files {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// withConfig has apt plan with the refreshed lists and c's sources, pins and
// architecture. The system gets those once the plan is confirmed.
func (a *app) withConfig(t *txn, l *aptLists, c *simConfig) error {
	a.at("refreshing package lists")
	if !c.empty() {
		if err := l.add(c); err != nil {
			return fmt.Errorf("new sources: %w", err)
		}
	}
	<-l.done
	if l.err != nil {
		a.out.Say(ui.Yellow, "Warning:", "package lists not refreshed, using the last: "+l.err.Error())
	}
	t.added, t.i386 = !c.empty(), c.i386
	if t.added || l.changed() { // else the system's own, whose cache apt has ready
		t.opts = []string{"-o", "Dir::State::Lists=" + l.path("lists"), "-o", "Dir::Cache=" + l.path("cache"), "-o", "Debug::NoLocking=1"}
	}
	if t.added {
		t.opts = append(t.opts, "-o", "Dir::Etc::SourceParts="+l.path("parts"), "-o", "Dir::Etc::PreferencesParts="+l.path("prefs"))
	}
	if c.i386 {
		t.opts = append(t.opts, bothArchitectures...)
	}
	t.releases = releases(l.path("lists"))
	for name := range l.only {
		delete(t.releases, name)
	}
	return nil
}

// sourceOpts lets root download from sources the plan adds, before the system
// has them: t.opts without the private cache.
func (t *txn) sourceOpts() []string {
	var o []string
	for i := 0; t.added && i+1 < len(t.opts); i += 2 {
		if v := t.opts[i+1]; !strings.HasPrefix(v, "Dir::Cache=") && !strings.HasPrefix(v, "Debug::") {
			o = append(o, t.opts[i], v)
		}
	}
	return o
}

// releases hashes the Release files of a folder of lists: same files, same
// packages. dovy's own repository is left out: it changes with every build.
func releases(dir string) map[string]string {
	m := map[string]string{}
	files, _ := filepath.Glob(filepath.Join(dir, "*Release"))
	for _, p := range files {
		name := filepath.Base(p)
		if strings.HasPrefix(name, strings.ReplaceAll(repo.Dir, "/", "_")) {
			continue
		}
		if b, err := os.ReadFile(p); err == nil {
			m[name] = fmt.Sprintf("%x", sha256.Sum256(b))
		}
	}
	return m
}

// moved reports whether the system's lists differ from the plan's or lack some.
func (t *txn) moved() (other, missing bool) {
	now := releases(systemLists)
	for name, sum := range t.releases {
		other = other || now[name] != "" && now[name] != sum
		missing = missing || now[name] == ""
	}
	return other, missing
}

// dovySources is the apt source of dovy's own repository, from its package.
const dovySources = "/etc/apt/sources.list.d/dovy.sources"

// vendors names the catalog's repositories, by their origin in apt's plan and by
// the packages recipes take from them. Mozilla's origin is
// "namespaces/moz-fx-productdelivery-pr-38b5/repositories/mozilla".
func (t *txn) vendors() (origins, packages map[string]string) {
	origins, packages = map[string]string{}, map[string]string{}
	for _, r := range t.recipes {
		q := r.Repo
		if q == nil || q.Repack {
			continue
		}
		_, uri, _ := strings.Cut(strings.TrimRight(q.URI, "/"), "://")
		// One that called itself Debian would give Debian's packages its name.
		if o := originOf(t.listsDir(), strings.NewReplacer("_", "%5f", "/", "_").Replace(uri)); o != "" && !strings.HasPrefix(o, "Debian") {
			origins[o] = q.Name
		}
		if _, ok := t.inst[r.Package()]; ok {
			for _, p := range r.Packages {
				packages[p] = q.Name
			}
		}
	}
	return origins, packages
}

// refreshSystem is apt-get update, as root.
func (a *app) refreshSystem(logf io.Writer, opts ...string) error {
	l := a.stepping(ui.Cyan, "Refreshing", true, 0)
	defer l.Stop()
	return apt.Run(logf, a.aptLine(nil, nil), append(append([]string{"update"}, apt.Options...), opts...)...)
}

// refreshDovy has apt read dovy's repository again and, once capabilities are
// installed, their sources. Others stay as the plan has them.
func (a *app) refreshDovy(t *txn, logf io.Writer, capabilities bool) error {
	if _, err := os.Stat(dovySources); err != nil || capabilities && t.i386 { // i386: a second list of every source
		return a.refreshSystem(logf)
	}
	files := []string{dovySources}
	for _, r := range t.build {
		for _, f := range r.Files {
			if capabilities && t.caps[r.Package()] && strings.HasPrefix(f.Path, filepath.Dir(dovySources)+"/") {
				files = append(files, f.Path)
			}
		}
	}
	list := files[0]
	if len(files) > 1 { // apt takes one file: root puts them together
		list = filepath.Join(state.Dir, "refresh.sources")
		const together = `out=$1; shift; for f; do cat "$f"; echo; done >"$out"`
		if err := a.root(append([]string{"sh", "-ec", together, "sh", list}, files...)...); err != nil {
			return err
		}
		defer a.root("rm", "-f", list)
	}
	return a.refreshSystem(logf, "-o", "Dir::Etc::SourceList="+list, "-o", "Dir::Etc::SourceParts=/dev/null", "-o", "APT::Get::List-Cleanup=0")
}
