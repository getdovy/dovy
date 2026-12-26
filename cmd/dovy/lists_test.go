package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Release files decide whether the system's lists are the plan's.
func TestMoved(t *testing.T) {
	old := systemLists
	systemLists = t.TempDir()
	defer func() { systemLists = old }()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(systemLists, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("deb.debian.org_debian_dists_trixie_InRelease", "1")
	write("deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages", "p")
	write("_var_lib_dovy_repo_._Release", "a")
	tx := &txn{releases: releases(systemLists)}
	if len(tx.releases) != 1 {
		t.Fatalf("%v", tx.releases)
	}
	write("_var_lib_dovy_repo_._Release", "b") // dovy's own, after a build
	if other, missing := tx.moved(); other || missing {
		t.Error("nothing moved")
	}
	tx.releases["repo.example.org_dists_stable_InRelease"] = "x" // the system never fetched it
	if other, missing := tx.moved(); other || !missing {
		t.Errorf("a source the system lacks: %v %v", other, missing)
	}
	write("deb.debian.org_debian_dists_trixie_InRelease", "2")
	if other, _ := tx.moved(); !other {
		t.Error("newer lists not noticed")
	}
	if other, missing := (&txn{}).moved(); other || missing {
		t.Error("a removal plans without a refresh")
	}
}

func TestSourceOpts(t *testing.T) {
	tx := &txn{opts: []string{"-o", "Dir::State::Lists=/tmp/l", "-o", "Dir::Cache=/tmp/c", "-o", "Debug::NoLocking=1", "-o", "Dir::Etc::SourceParts=/tmp/p"}}
	if o := tx.sourceOpts(); len(o) != 0 {
		t.Errorf("root has the system's sources, yet gets %v", o)
	}
	tx.added = true
	if o := strings.Join(tx.sourceOpts(), " "); o != "-o Dir::State::Lists=/tmp/l -o Dir::Etc::SourceParts=/tmp/p" {
		t.Errorf("got %s", o)
	}
}

func TestTargets(t *testing.T) {
	got := targets(`Acquire "";
Acquire::IndexTargets "";
Acquire::IndexTargets::deb "";
Acquire::IndexTargets::deb::Packages "";
Acquire::IndexTargets::deb::Packages::MetaKey "$(COMPONENT)/binary-$(ARCHITECTURE)/Packages";
Acquire::IndexTargets::deb::Contents-deb::MetaKey "$(COMPONENT)/Contents-$(ARCHITECTURE)";
Acquire::IndexTargets::deb::DEP-11::KeepCompressedAs "gz";
Acquire::IndexTargets::deb-src::Sources::MetaKey "$(COMPONENT)/source/Sources";
`)
	if len(got) != 3 || !got["Packages"] || !got["Contents-deb"] || !got["DEP-11"] {
		t.Errorf("got %v", got)
	}
}
