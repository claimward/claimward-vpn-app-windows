package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The existing regular file must be judged by its owner, and only then; the
// absent path is judged last so that a wrong verdict on the file fails by an
// assertion before anything else is looked at.
func TestLogPathTrustedJudgesAnExistingFileByItsOwner(t *testing.T) {
	saved := ownerCheck
	defer func() { ownerCheck = saved }()
	dir := t.TempDir()
	p := filepath.Join(dir, "helper.log")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := 0
	ownerCheck = func(string) (bool, error) { asked++; return true, nil }
	if !logPathTrusted(p) {
		t.Fatal("a regular file of a trusted owner was refused")
	}
	if asked != 1 {
		t.Fatalf("the owner was asked %d times, want 1", asked)
	}
	ownerCheck = func(string) (bool, error) { return false, nil }
	if logPathTrusted(p) {
		t.Fatal("a regular file of another owner was trusted")
	}
	if !logPathTrusted(filepath.Join(dir, "absent.log")) {
		t.Fatal("an absent path was refused")
	}
}

// An absent path is trusted, and a failed Lstat must be answered as such,
// not by looking at a file that is not there: a crash there is a wrong
// answer, so it is reported as one.
func TestLogPathTrustedAnswersForAnAbsentPath(t *testing.T) {
	saved := ownerCheck
	defer func() { ownerCheck = saved }()
	ownerCheck = func(string) (bool, error) { return true, nil }
	var trusted, crashed bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				crashed = true
			}
		}()
		trusted = logPathTrusted(filepath.Join(t.TempDir(), "absent.log"))
	}()
	if crashed {
		t.Error("the check for an absent path did not return an answer")
	}
	if !trusted {
		t.Error("an absent path was refused")
	}
}

func TestLogPathTrustedRefusesADirectory(t *testing.T) {
	saved := ownerCheck
	defer func() { ownerCheck = saved }()
	ownerCheck = func(string) (bool, error) { return true, nil }
	if logPathTrusted(t.TempDir()) {
		t.Fatal("a directory was trusted as a log file")
	}
}
