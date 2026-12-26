package apt

import (
	"fmt"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	control := map[string]string{
		"linux-image-amd64=7.3~bpo": "Depends: linux-image-7.3 (= 7.3~bpo)",
		"linux-image-7.3=7.3~bpo":   "Pre-Depends: linux-base (>= 4.17~)\nDepends: kmod, initramfs-tools (>= 0.120) | linux-initramfs-tool",
		"portal=1.4~bpo":            "Depends: libpipewire (>= 0.3.1), libgbm1 (>= 26), libc6 (>= 2.38), awk",
	}
	madison := map[string][2]string{ // stable, backports
		"linux-image-7.3": {"", "7.3~bpo"}, "linux-base": {"4.12.1", "4.17~bpo"}, "kmod": {"34", ""}, "initramfs-tools": {"0.148", "0.150~bpo"},
		"libpipewire": {"1.4.2", "1.6.9~bpo"}, "libgbm1": {"25.0", "26.1~bpo"}, "libc6": {"2.41", ""},
	}
	show := func(names []string) string {
		var b strings.Builder
		for _, n := range names {
			b.WriteString("Package: x\n" + control[n] + "\n\n")
		}
		return b.String()
	}
	list := func(names []string) string {
		var b strings.Builder
		for _, n := range names {
			for i, suite := range []string{"trixie/main", "trixie-backports/main"} {
				if v := madison[n][i]; v != "" {
					fmt.Fprintf(&b, "%s | %s | http://deb.debian.org/debian %s amd64 Packages\n", n, v, suite)
				}
			}
		}
		return b.String()
	}
	for _, c := range []struct {
		pkgs, installed map[string]string
		want            string
	}{
		// The kernel needs a newer linux-base; nothing else moves.
		{map[string]string{"linux-image-amd64": "7.3~bpo"}, nil, "map[linux-base:4.17~bpo linux-image-amd64:7.3~bpo]"},
		{map[string]string{"linux-image-amd64": "7.3~bpo"}, map[string]string{"linux-base": "4.17~bpo"}, "map[linux-image-amd64:7.3~bpo]"},
		// Stable's PipeWire is new enough, its Mesa is not.
		{map[string]string{"portal": "1.4~bpo"}, nil, "map[libgbm1:26.1~bpo portal:1.4~bpo]"},
		{map[string]string{"portal": "1.4~bpo", "libgbm1": "26.1~bpo", "libgbm1:i386": "26.1~bpo"}, nil, "map[libgbm1:26.1~bpo libgbm1:i386:26.1~bpo portal:1.4~bpo]"},
	} {
		if got := fmt.Sprint(newer(c.pkgs, func(n string) string { return c.installed[n] }, show, list)); got != c.want {
			t.Errorf("%v: got %s, want %s", c.pkgs, got, c.want)
		}
	}
}

func TestDepMet(t *testing.T) {
	for s, want := range map[string]bool{"x": true, "x (>= 1.0)": true, "x (>> 1.0)": false, "x (= 1.0)": true, "x (<< 1.0)": false, "x (<= 1.0)": true, "x:any (>= 2)": false} {
		if d := parseDeps(s)[0][0]; d.name != "x" || d.met("1.0") != want {
			t.Errorf("%s: %+v met is %v", s, d, !want)
		}
	}
}
