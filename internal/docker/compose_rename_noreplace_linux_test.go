// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"path/filepath"
	"testing"
)

// raceCreate makes the rename of from to to lose a race: the first time it is
// asked to move from onto target, the workload has just created target.
func raceCreate(t *testing.T, dir, from, target string) {
	t.Helper()
	orig := txnRenameNoReplace
	fired := false
	txnRenameNoReplace = func(fromfd int, f string, tofd int, to string) error {
		if !fired && f == from && to == target {
			fired = true
			covWrite(t, filepath.Join(dir, target), "workload write")
		}
		return orig(fromfd, f, tofd, to)
	}
	t.Cleanup(func() { txnRenameNoReplace = orig })
	putBack := txnPutBackRename
	txnPutBackRename = func(fd int, f, to string) error {
		if !fired && f == from && to == target {
			fired = true
			covWrite(t, filepath.Join(dir, target), "workload write")
		}
		return putBack(fd, f, to)
	}
	t.Cleanup(func() { txnPutBackRename = putBack })
}

func TestAsideDoesNotReplaceANameTakenAfterTheCheck(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
	covWrite(t, filepath.Join(dir, "a"), "live")
	first := displacedName(d.opID, 0)
	raceCreate(t, dir, "a", first)
	ref, err := walkDir(d.pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.aside(ref, ".", 0, "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := displacedName(d.opID, displacedStride); got != want {
		t.Fatalf("aside used %q, want the next slot %q", got, want)
	}
	if v111Read(t, filepath.Join(dir, first)) != "workload write" {
		t.Fatal("the entry the workload created was replaced")
	}
	if v111Read(t, filepath.Join(dir, got)) != "live" {
		t.Fatal("the live entry was not moved to the next slot")
	}
}

func TestPlaceWithoutHardLinksDoesNotReplaceANameTakenAfterTheAside(t *testing.T) {
	v111NoHardLinks(t)
	d, dir, _ := covDisplacer(t, []stackChange{{Rel: "f", Hashed: true}}, 1)
	covWrite(t, filepath.Join(dir, "f"), "live")
	covWrite(t, filepath.Join(dir, ".portwing-r"), "restored")
	raceCreate(t, dir, ".portwing-r", "f")
	ref, err := walkDir(d.pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.place(ref, ".portwing-r", ref, ".", "f", 0); err != nil {
		t.Fatal(err)
	}
	if got := v111Read(t, filepath.Join(dir, "f")); got != "restored" {
		t.Fatalf("f = %q", got)
	}
	// The workload's file was moved aside, not destroyed.
	kept := ""
	for k := range displacedSlots {
		p := filepath.Join(dir, displacedName(d.opID, k*displacedStride))
		if v111Exists(t, p) && v111Read(t, p) == "workload write" {
			kept = p
		}
	}
	if kept == "" {
		t.Fatal("the entry the workload created was lost")
	}
}

func TestUndisplaceWithoutHardLinksDoesNotReplaceANameTakenAfterTheCheck(t *testing.T) {
	v111NoHardLinks(t)
	dir := t.TempDir()
	covWrite(t, filepath.Join(dir, "dname"), "displaced")
	raceCreate(t, dir, "dname", "name")
	if err := undisplace(dirRef{fd: int(gapsPinned(t, dir).Fd())}, "dname", "name"); err != nil {
		t.Fatal(err)
	}
	if v111Read(t, filepath.Join(dir, "name")) != "workload write" || v111Read(t, filepath.Join(dir, "dname")) != "displaced" {
		t.Fatal("undisplace replaced the name taken meanwhile")
	}
}
