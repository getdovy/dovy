package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/fetch"
	"github.com/getdovy/dovy/internal/pgp"
	"github.com/getdovy/dovy/internal/ui"
)

// foreign reports whether dpkg already has the i386 architecture.
func foreign() bool {
	out, _ := exec.Command("dpkg", "--print-foreign-architectures").Output()
	return strings.Contains(" "+strings.Join(strings.Fields(string(out)), " ")+" ", " i386 ")
}

// simConfig extends the simulation's temporary apt configuration; a "" source or pin removes one.
type simConfig struct {
	sources, prefs, keys map[string]string
	i386                 bool
}

func newSimConfig() *simConfig {
	return &simConfig{sources: map[string]string{}, prefs: map[string]string{}, keys: map[string]string{}}
}

func (c *simConfig) empty() bool {
	return len(c.sources) == 0 && len(c.prefs) == 0 && !c.i386
}

// planCap skips a package whose installed version ships the same content.
func (t *txn) planCap(r *catalog.Recipe) (added, updated bool) {
	pkg := r.Package()
	i, installed := t.inst[pkg]
	if installed && i.Content == deb.ContentHash(r) {
		return false, false
	}
	if installed { // a new version, never reused (ADR 0010)
		n, _ := strconv.Atoi(strings.SplitN(i.Version, "-", 2)[0])
		r.Version = strconv.Itoa(n + 1)
	}
	t.build = append([]*catalog.Recipe{r}, t.build...)
	t.versions[pkg] = deb.Version(r, t.release)
	t.caps[pkg] = true
	return true, installed
}

// Capabilities are built and installed first. needs maps a capability to the
// recipes asking for it; lists has the Release files of the system's sources.
func (t *txn) capabilities(needs map[string][]string, codename, lists string, sim *simConfig) error {
	srcs := capability.System("/etc/apt")
	capability.Resolve(srcs, lists) // sources naming stable count as the release's
	compText, added := capability.ComponentsSource(srcs, codename)
	_, compInstalled := t.inst[capability.Components]
	var extra []string
	if needs["components"] != nil || compInstalled {
		extra = added
	}
	for _, name := range []string{"components", "backports", "i386"} {
		if _, installed := t.inst[capability.Package(name)]; needs[name] == nil && !installed {
			continue
		}
		var r *catalog.Recipe
		switch name {
		case "components":
			r = capability.ComponentsRecipe(compText)
		case "backports":
			text, _, err := capability.BackportsSource(srcs, codename, extra)
			if err != nil {
				if needs[name] == nil {
					continue
				}
				return err
			}
			r = capability.BackportsRecipe(text)
		case "i386":
			r = capability.I386Recipe()
		}
		ok, updated := t.planCap(r)
		if !ok {
			continue
		}
		if name == "i386" {
			sim.i386 = !foreign()
		} else {
			file := "dovy-" + name + ".sources"
			sim.sources[file] = ""
			for _, f := range r.Files {
				sim.sources[file] = f.Content
			}
		}
		reason := strings.Join(needs[name], ", ")
		if updated {
			reason = "updated"
		}
		switch {
		case name == "i386":
			t.system = append(t.system, ui.Pair{Item: "i386 architecture", Reason: reason})
		case name == "components" && len(added) > 0:
			t.system = append(t.system, ui.Pair{Item: strings.Join(added, ", "), Reason: reason})
		case name == "backports":
			t.system = append(t.system, ui.Pair{Item: "Debian backports", Reason: reason})
		}
	}
	return nil
}

// repoPackages is q's pin list: packages of the recipes using q that stay or
// come installed (ADR 0013).
func repoPackages(q *catalog.Repository, rs map[string]*catalog.Recipe, using map[string]bool) []string {
	set := map[string]bool{}
	for name := range using {
		if r := rs[name]; r != nil && r.Repo == q {
			for _, p := range r.Packages {
				set[p] = true
			}
		}
	}
	pkgs := make([]string, 0, len(set))
	for p := range set {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)
	return pkgs
}

// repositories are those the recipes named in using take packages from, sorted by
// name, with those recipes.
func repositories(rs map[string]*catalog.Recipe, using []string) (qs []*catalog.Repository, users map[*catalog.Repository][]string) {
	users = map[*catalog.Repository][]string{}
	for _, name := range using {
		if r := rs[name]; r != nil && r.Repo != nil && !r.Repo.Repack && !contains(users[r.Repo], name) {
			if users[r.Repo] == nil {
				qs = append(qs, r.Repo)
			}
			users[r.Repo] = append(users[r.Repo], name)
		}
	}
	sort.Slice(qs, func(i, j int) bool { return qs[i].Name < qs[j].Name })
	return qs, users
}

type keyOf func() ([]byte, error)

// liveKeys fetches the repositories' keys in parallel; a key is waited for when
// used.
func liveKeys(qs []*catalog.Repository) map[*catalog.Repository]keyOf {
	keys := map[*catalog.Repository]keyOf{}
	for _, q := range qs {
		get := sync.OnceValues(func() ([]byte, error) { return fetch.Bytes(q.KeyURL, 1<<20) })
		go get()
		keys[q] = get
	}
	return keys
}

// repository plans q's capability package. key is live or from the installed
// keyring; either is checked by fingerprint (ADR 0013).
func (t *txn) repository(q *catalog.Repository, pkgs []string, key keyOf, users string, sim *simConfig) (refusal [2]string, err error) {
	host := capability.Host(q.URI)
	if s := capability.UsedBy(capability.System("/etc/apt"), host); s != nil {
		return [2]string{host + " is already configured outside dovy", s.File + "; remove it, then retry"}, nil
	}
	b, err := key()
	if err != nil {
		return refusal, err
	}
	k, err := pgp.Read(b)
	if err != nil {
		return [2]string{"vendor key unreadable", err.Error()}, nil
	}
	if !k.Matches(q.Fingerprints) {
		return [2]string{q.Name + " key fingerprints differ from the catalog", strings.Join(k.Fingerprints, ", ")}, nil
	}
	ok, updated := t.planCap(capability.RepoRecipe(q, k.Binary, pkgs))
	if !ok {
		return refusal, nil
	}
	if sim != nil {
		name := "dovy-" + q.Name
		sim.keys[name+".pgp"] = string(k.Binary)
		sim.sources[name+".sources"] = capability.RepoSource(q, "@KEYS@/"+name+".pgp", pkgs)
		if q.Pinned() {
			sim.prefs[name+".pref"] = capability.RepoPin(q, pkgs)
		}
	}
	if updated {
		users = "updated: " + strings.Join(pkgs, ", ")
	}
	item := host + " repository"
	if !q.Pinned() {
		item += ", not pinned"
		t.unpinned = append(t.unpinned, host)
	}
	t.system = append(t.system, ui.Pair{Item: item, Reason: users})
	return refusal, nil
}

// Every i386 package is purged in a final step, then dovy-i386's postrm
// removes the architecture.
func (t *txn) leaveI386(stubs []string) error {
	if _, ok := t.removing[capability.I386]; !ok && !t.unused[capability.I386] {
		return nil
	}
	t.final = map[string]bool{capability.I386: true}
	if _, err := os.Stat(capability.I386Added); err != nil {
		return nil // i386 was there before dovy: it stays
	}
	var own []string
	for n := range manualPkgs() {
		if strings.HasSuffix(n, ":i386") {
			own = append(own, n)
		}
	}
	if len(own) > 0 {
		sort.Strings(own)
		t.kept = append(t.kept, ui.Pair{Item: "i386 architecture", Reason: strings.Join(own, ", ") + " installed by the user"})
		return nil
	}
	out, _ := exec.Command("dpkg-query", "-W", "-f", "${binary:Package}\t${db:Status-Abbrev}\n").Output()
	var i386 []string
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Split(l, "\t")
		if len(f) == 2 && strings.HasSuffix(f[0], ":i386") {
			t.final[f[0]] = true
			if isInstalled(f[1]) && !t.unused[f[0]] {
				if _, gone := t.removing[f[0]]; !gone {
					i386 = append(i386, f[0])
				}
			}
		}
	}
	if len(i386) == 0 {
		return t.noNewI386(stubs)
	}
	// Anything else apt would remove with them is the user's: i386 stays.
	trial := append(append([]string{}, t.request...), suffix(i386, "-")...)
	sim, err := apt.Simulate(t.opts, append([]string{"install", "--allow-downgrades"}, append(stubs, trial...)...)...)
	if err != nil {
		return err
	}
	needed := removedToo(apt.Parse(sim), t.actions)
	if len(needed) > 0 {
		for _, p := range i386 {
			delete(t.final, p)
		}
		t.kept = append(t.kept, ui.Pair{Item: "i386 architecture", Reason: "needed by " + strings.Join(needed, ", ")})
		return nil
	}
	for _, p := range i386 {
		t.removing[p] = "i386, purged"
	}
	t.request = trial
	return t.noNewI386(stubs)
}

// noNewI386 keeps i386 packages from coming as others go: the i386 ones are
// purged after the transaction, so in it apt could still add what a package
// brought back recommends.
func (t *txn) noNewI386(stubs []string) error {
	for round := 0; round < rounds; round++ {
		args := append([]string{"install"}, t.flags()...)
		out, err := apt.Simulate(t.opts, append(append(args, stubs...), t.before()...)...)
		if err != nil {
			return err
		}
		more := newI386(apt.Parse(out))
		if len(more) == 0 {
			return nil
		}
		t.request = append(t.request, suffix(more, "-")...)
	}
	return nil
}

// newI386 are the i386 packages a plan installs that were not there.
func newI386(plan []apt.Action) []string {
	var names []string
	for _, x := range plan {
		if x.Op == "Inst" && x.Old == "" && strings.HasSuffix(x.Name, ":i386") {
			names = append(names, x.Name)
		}
	}
	return names
}

// removedToo are the packages of other architectures than i386 that plan removes
// and before did not.
func removedToo(plan, before []apt.Action) []string {
	gone := func(x apt.Action) bool { return x.Op == "Remv" || x.Op == "Purg" }
	going := map[string]bool{}
	for _, x := range before {
		going[x.Name] = going[x.Name] || gone(x)
	}
	var names []string
	for _, x := range plan {
		if gone(x) && !going[x.Name] && !strings.HasSuffix(x.Name, ":i386") {
			names = append(names, x.Name)
		}
	}
	return names
}

func suffix(names []string, s string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = n + s
	}
	return out
}

// pkgName strips an apt-get argument to the package: foo/suite, foo=1, foo-.
func pkgName(arg string) string {
	n := strings.FieldsFunc(arg, func(c rune) bool { return c == '/' || c == '=' })[0]
	return strings.TrimSuffix(n, "-")
}

// offer is a recipe's package in a repacked repository, from its signed index.
type offer struct {
	Version, URL, SHA256, Control string
	Size                          int64
	Refusal                       [2]string // why it cannot be used; Version is then ""
}

// readOffers reads each repacked repository once, in parallel, and downloads no
// package. It uses a temporary apt configuration, never the system's (ADR 0014).
func (t *txn) readOffers(rs []*catalog.Recipe) (map[string]offer, error) {
	byRepo := map[*catalog.Repository][]*catalog.Recipe{}
	for _, r := range rs {
		byRepo[r.Repo] = append(byRepo[r.Repo], r)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	out, errs := map[string]offer{}, map[string]error{}
	for q, who := range byRepo {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := t.readRepo(q, who)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[q.Name], got = err, map[string]offer{}
				for _, r := range who {
					got[r.Name] = offer{Refusal: [2]string{err.Error(), ""}}
				}
			}
			for n, o := range got {
				out[n] = o
			}
		}()
	}
	wg.Wait()
	for _, n := range sortedKeys(errs) { // the same error every run
		return out, errs[n]
	}
	return out, nil
}

func (t *txn) readRepo(q *catalog.Repository, rs []*catalog.Recipe) (map[string]offer, error) {
	out := map[string]offer{}
	host := capability.Host(q.URI)
	refuse := func(why, found string) (map[string]offer, error) {
		for _, r := range rs {
			out[r.Name] = offer{Refusal: [2]string{why, found}}
		}
		return out, nil
	}
	if s := capability.UsedBy(capability.System("/etc/apt"), host); s != nil {
		return refuse(host+" is already configured outside dovy", s.File+"; remove it, then retry")
	}
	b, err := fetch.Bytes(q.KeyURL, 1<<20)
	if err != nil {
		return nil, err
	}
	k, err := pgp.Read(b)
	if err != nil {
		return refuse("vendor key unreadable", err.Error())
	}
	if !k.Matches(q.Fingerprints) {
		return refuse(q.Name+" key fingerprints differ from the catalog", strings.Join(k.Fingerprints, ", "))
	}
	dir := filepath.Join(t.tmp, "repack", q.Name)
	parts, lists := filepath.Join(dir, "parts"), filepath.Join(dir, "lists")
	for _, d := range []string{parts, filepath.Join(lists, "partial"), filepath.Join(dir, "cache", "archives", "partial")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	keyring := filepath.Join(dir, "key.pgp")
	if err := os.WriteFile(keyring, k.Binary, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(parts, q.Name+".sources"), []byte(capability.RepoSource(q, keyring, nil)), 0o644); err != nil {
		return nil, err
	}
	// No dpkg status: an installed repack (2.105.0-1~dovy13) sorts above
	// the vendor version (2.105.0), becomes the candidate and has no source here.
	opts := []string{"-q", "-o", "Dir::Etc::SourceList=/dev/null", "-o", "Dir::Etc::SourceParts=" + parts,
		"-o", "Dir::Etc::PreferencesParts=" + parts, "-o", "Dir::State::Lists=" + lists,
		"-o", "Dir::State::status=/dev/null",
		"-o", "Dir::Cache=" + filepath.Join(dir, "cache"), "-o", "Debug::NoLocking=1"}
	run := func(tool string, args ...string) (string, error) {
		var out, errb bytes.Buffer
		cmd := exec.Command(tool, append(append([]string{}, opts...), args...)...)
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("%s repository: %s", q.Name, apt.Errors(errb.String(), err))
		}
		return out.String(), nil
	}
	// No answer is an error here, not a warning about old lists.
	if _, err := run("apt-get", "update", "-o", "APT::Update::Error-Mode=any", "-o", "Acquire::Languages=none"); err != nil {
		return nil, err
	}
	for _, r := range rs {
		show, err := run("apt-cache", "show", "--no-all-versions", r.Name)
		if err != nil {
			return nil, err
		}
		uris, err := run("apt-get", "--print-uris", "download", r.Name)
		if err != nil {
			return nil, err
		}
		o, err := parseOffer(show, uris)
		if err != nil {
			return nil, fmt.Errorf("%s repository: %s: %w", q.Name, r.Name, err)
		}
		if apt.Compare(o.Version, r.Version) < 0 {
			o = offer{Refusal: [2]string{"repository offers " + o.Version + ", older than the reviewed " + r.Version, host}}
		}
		out[r.Name] = o
	}
	return out, nil
}

// parseOffer reads the index entry (apt-cache show) and the URL from apt-get
// --print-uris ("'url' file size HASH:value"). That hash is the strongest the
// index has, such as SHA512, so it is not used.
func parseOffer(show, uris string) (offer, error) {
	var o offer
	index := false // in a field the index adds to the package's own
	for _, l := range strings.Split(show, "\n") {
		if l == "" {
			if o.Version != "" { // the first entry only
				break
			}
			continue
		}
		if l[0] != ' ' && l[0] != '\t' {
			k, v, _ := strings.Cut(l, ":")
			index = true
			switch v = strings.TrimSpace(v); k {
			case "Size":
				o.Size, _ = strconv.ParseInt(v, 10, 64)
			case "SHA256":
				o.SHA256 = v
			case "Filename", "MD5sum", "SHA1", "SHA512", "Description-md5":
			case "Version":
				o.Version, index = v, false
			default:
				index = false
			}
		}
		if !index {
			o.Control += l + "\n"
		}
	}
	for _, l := range strings.Split(uris, "\n") {
		if f := strings.Fields(l); len(f) == 4 && strings.HasPrefix(f[0], "'https://") {
			o.URL = strings.Trim(f[0], "'")
		}
	}
	switch {
	case o.Version == "" || o.URL == "":
		return offer{}, fmt.Errorf("not in the index, or not over https")
	case len(o.SHA256) != 64:
		return offer{}, fmt.Errorf("no SHA256 in the index")
	}
	return o, nil
}

// accept has r planned, and later built, from its repository's package.
func (t *txn) accept(r *catalog.Recipe, o offer) {
	if t.vendor == nil {
		t.vendor = map[string]offer{}
	}
	t.vendor[r.Name] = o
	t.versions[r.Package()] = t.dovyVersion(r, o)
	t.src.offered(r.Name, o)
}

// dovyVersion is the version a repack of o installs as (ADR 0010).
func (t *txn) dovyVersion(r *catalog.Recipe, o offer) string {
	return fmt.Sprintf("%s-%d~dovy%d", o.Version, r.Rev(), t.release)
}
