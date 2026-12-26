package apt

import (
	"os/exec"
	"sort"
	"strings"
)

// dep is one alternative of a relation: "linux-base (>= 4.17~)".
type dep struct{ name, op, version string }

func (d dep) met(version string) bool {
	if version == "" || d.op == "" {
		return version != ""
	}
	c := Compare(version, d.version)
	switch d.op {
	case "<<":
		return c < 0
	case "<=":
		return c <= 0
	case ">=":
		return c >= 0
	case ">>":
		return c > 0
	}
	return c == 0
}

func parseDeps(v string) [][]dep {
	var all [][]dep
	for _, rel := range strings.Split(v, ",") {
		var alts []dep
		for _, a := range strings.Split(rel, "|") {
			f := strings.Fields(strings.NewReplacer("(", " ", ")", " ").Replace(a))
			if len(f) == 0 {
				continue
			}
			d := dep{name: strings.SplitN(f[0], ":", 2)[0]}
			if len(f) == 3 {
				d.op, d.version = f[1], f[2]
			}
			alts = append(alts, d)
		}
		if len(alts) > 0 {
			all = append(all, alts)
		}
	}
	return all
}

// Newer adds to pkgs, versions from backports, the dependencies for which
// neither the installed version nor stable's is new enough.
func Newer(opts []string, pkgs map[string]string, installed func(string) string) map[string]string {
	cache := func(args ...string) string {
		out, _ := exec.Command("apt-cache", append(append([]string{}, opts...), args...)...).Output()
		return string(out)
	}
	return newer(pkgs, installed, func(names []string) string {
		return cache(append([]string{"show", "--no-all-versions"}, names...)...)
	}, func(names []string) string {
		return cache(append([]string{"madison"}, names...)...)
	})
}

func newer(pkgs map[string]string, installed func(string) string, show, madison func([]string) string) map[string]string {
	want, seen, asked := map[string]string{}, map[string]bool{}, map[string]bool{}
	stable, bpo := map[string]string{}, map[string]string{}
	var next []string
	visit := func(name, version string) {
		if !seen[name] {
			seen[name] = true
			next = append(next, name+"="+version)
		}
	}
	for n, v := range pkgs {
		want[n] = v
		if !strings.Contains(n, ":") { // an i386 copy needs what the amd64 one does
			visit(n, v)
		}
	}
	for len(next) > 0 {
		sort.Strings(next)
		var deps [][]dep
		for _, l := range strings.Split(show(next), "\n") {
			if k, v, _ := strings.Cut(l, ": "); k == "Depends" || k == "Pre-Depends" {
				deps = append(deps, parseDeps(v)...)
			}
		}
		next = nil
		var names []string
		for _, alts := range deps {
			for _, d := range alts {
				if !asked[d.name] {
					asked[d.name] = true
					names = append(names, d.name)
				}
			}
		}
		if len(names) > 0 {
			out := madison(names)
			for n, v := range parseMadison(out, false) {
				stable[n] = v
			}
			for n, v := range parseMadison(out, true) {
				bpo[n] = v
			}
		}
		for _, alts := range deps {
			met, from := false, dep{}
			for _, d := range alts {
				virtual := stable[d.name] == "" && bpo[d.name] == "" // provided by others: apt's to settle
				if virtual || d.met(installed(d.name)) || d.met(stable[d.name]) || want[d.name] != "" && d.met(want[d.name]) {
					met = true
				} else if from.name == "" && d.met(bpo[d.name]) {
					from = d
				}
			}
			if met || from.name == "" {
				continue
			}
			if stable[from.name] != "" || installed(from.name) != "" { // else apt has only backports' to take
				want[from.name] = bpo[from.name]
			}
			visit(from.name, bpo[from.name])
		}
	}
	return want
}
