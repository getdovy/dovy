package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/capability"
)

// follow keeps packages apt would remove only because they pin the exact version
// of a package moving between stable and backports (firmware-linux-nonfree).
func (t *txn) follow(stubs []string) error {
	if t.verb == "upgrade" { // Debian's dist-upgrade removes as apt does
		return nil
	}
	for round := 0; round < 4; round++ {
		asked := t.asked()
		var toBpo, toStable, broken []string
		for _, x := range t.actions {
			if x.Op != "Remv" && x.Op != "Purg" {
				continue
			}
			if _, ok := t.removing[x.Name]; ok || t.unused[x.Name] || asked[x.Name] {
				continue
			}
			switch {
			case strings.Contains(x.Old, "~bpo") && len(t.down) > 0:
				toStable = append(toStable, x.Name)
			case len(t.bpo) > 0 && !strings.Contains(x.Old, "~bpo") && !strings.Contains(x.Old, "~dovy"):
				toBpo = append(toBpo, x.Name)
			case len(t.down) > 0:
				broken = append(broken, x.Name)
			}
		}
		n := len(t.request)
		down, removing, moving, restored := maps.Clone(t.down), maps.Clone(t.removing), maps.Clone(t.bpo), maps.Clone(t.restored)
		if there := sortedKeys(apt.Backports(t.opts, toBpo)); len(there) > 0 {
			t.toBackports(there)
		}
		if len(toStable) > 0 {
			t.leaveBackports(toStable, nil, t.inst, nil)
		}
		if len(broken) > 0 {
			t.splitAgain(broken)
		}
		if len(t.request) == n {
			return nil
		}
		out, err := apt.Simulate(t.opts, t.args(stubs)...)
		if err != nil { // apt cannot move them: the removals stay, and are refused
			t.request, t.down, t.removing, t.bpo, t.restored = t.request[:n], down, removing, moving, restored
			return nil
		}
		t.actions = apt.Parse(out)
	}
	return nil
}

// splitAgain brings the packages that backports merged into others and stable
// has on their own, where broken needs them: Mesa's VA-API and VDPAU drivers,
// part of backports' mesa-libgallium.
func (t *txn) splitAgain(broken []string) {
	query := func(field string, pkgs []string) map[string][]string {
		out, _ := exec.Command("dpkg-query", append([]string{"-W", "-f", "${binary:Package}\t" + field + "\n"}, pkgs...)...).Output()
		names := map[string][]string{}
		for _, l := range strings.Split(string(out), "\n") {
			if p, v, ok := strings.Cut(l, "\t"); ok {
				names[p] = relNames(v)
			}
		}
		return names
	}
	names := merged(query("${Provides}", sortedKeys(t.down)), query("${Pre-Depends}, ${Depends}", broken), t.inst)
	stable := apt.Stable(t.opts, names)
	for _, n := range names {
		if stable[n] == "" {
			continue // only a virtual name
		}
		if t.restored == nil {
			t.restored = map[string]string{}
		}
		t.restored[n] = "auto"
		t.request = append(t.request, n+"="+stable[n])
	}
}

// merged are the names needed by some packages, provided by others of the same
// architecture and not installed. An amd64 name has no suffix.
func merged(provides, needs map[string][]string, inst map[string]pkgInfo) []string {
	suffix := func(p string) string {
		if strings.HasSuffix(p, ":i386") {
			return ":i386"
		}
		return ""
	}
	provided, found := map[string]bool{}, map[string]bool{}
	for p, names := range provides {
		for _, n := range names {
			provided[n+suffix(p)] = true
		}
	}
	for p, names := range needs {
		for _, n := range names {
			if n += suffix(p); provided[n] {
				if _, here := installedAs(inst, n); !here {
					found[n] = true
				}
			}
		}
	}
	return sortedKeys(found)
}

// followI386 takes i386 packages from backports when the plan takes the amd64
// ones from there: both need one version (Steam's Mesa). The pin comes with the
// recipe's package, so apt is asked with a temporary one.
func (t *txn) followI386(opts, stubs []string) bool {
	pins := sortedKeys(t.bpo)
	if len(pins) == 0 {
		return false
	}
	have, _ := os.ReadFile("/etc/apt/preferences")
	file := filepath.Join(t.tmp, "pins")
	pin := capability.Pin(pins, strings.TrimSuffix(t.suite, "-backports"))
	if os.WriteFile(file, []byte(string(have)+"\n"+pin), 0o644) != nil {
		return false
	}
	out, err := apt.Simulate(append(append([]string{}, opts...), "-o", "Dir::Etc::Preferences="+file), t.args(stubs)...)
	if err != nil {
		return false
	}
	more := sameI386(pins, t.asked(), apt.Parse(out))
	if len(more) > 0 {
		t.toBackports(more)
	}
	return len(more) > 0
}

// sameI386 are the i386 packages of a plan whose amd64 ones are in moving.
func sameI386(moving []string, asked map[string]bool, plan []apt.Action) []string {
	from := map[string]bool{}
	for _, p := range moving {
		from[p] = true
	}
	var more []string
	for _, x := range plan {
		if p, i386 := strings.CutSuffix(x.Name, ":i386"); i386 && x.Op == "Inst" && from[p] && !asked[x.Name] {
			more = append(more, x.Name)
		}
	}
	return more
}

// toBackports takes names from backports, with what they need newer than
// stable has and their installed i386 copies: both architectures need one
// version. Versions are exact: with name/suite apt may take other dependencies
// from backports too, which no recipe asks for.
func (t *txn) toBackports(names []string) {
	bpo := apt.Backports(t.opts, names)
	for _, n := range names {
		if bpo[n] == "" {
			t.request = append(t.request, n+"/"+t.suite) // not there: apt says so
		}
	}
	bpo = apt.Newer(t.opts, bpo, func(n string) string {
		i, _ := installedAs(t.inst, n)
		return i.Version
	})
	var i386 []string
	for _, n := range sortedKeys(bpo) {
		if _, ok := t.inst[n+":i386"]; ok {
			i386 = append(i386, n+":i386")
		}
	}
	for n, v := range apt.Backports(t.opts, i386) {
		bpo[n] = v
	}
	if t.bpo == nil {
		t.bpo = map[string]string{}
	}
	for _, n := range sortedKeys(bpo) {
		if t.bpo[n] == "" {
			t.bpo[n] = bpo[n]
			t.request = append(t.request, n+"="+bpo[n])
		}
	}
}
