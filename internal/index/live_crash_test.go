package index

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Crash safety of Commit and MaybeMerge. A child process runs the operation
// and os.Exit()s at a chosen point (no deferred cleanup, like a kill). The
// parent then reopens the index: it must hold exactly the old state (crash
// before the manifest switch) or exactly the new one (after), and nothing but
// the manifest's files may remain in the directory.

type crashScenario struct {
	base      map[string]Document // state before the operation
	after     map[string]Document // state after the operation
	baseSegs  [][]Document
	commitAdd []Document
	commitDel []string
}

func newCrashScenario() crashScenario {
	rng := rand.New(rand.NewSource(99))
	sc := crashScenario{base: map[string]Document{}, after: map[string]Document{}}
	for i := 0; i < 3; i++ {
		docs := docsNamed(rng, fmt.Sprintf("b%d-", i), 25, 10)
		sc.baseSegs = append(sc.baseSegs, docs)
		for _, d := range docs {
			sc.base[d.ExtID] = d
		}
	}
	sc.commitAdd = docsNamed(rng, "new-", 20, 10)
	for i := 0; i < 8; i++ {
		sc.commitDel = append(sc.commitDel, sc.baseSegs[1][i].ExtID)
	}
	return sc
}

// setup creates the base index: three segments, then some deletions in the
// first one (so tombstone files are involved).
func (sc crashScenario) setup(t testing.TB, dir string) {
	ix, err := OpenIndex(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, docs := range sc.baseSegs {
		if _, err := ix.Commit(CommitOps{Build: buildDocs(t, docs)}); err != nil {
			t.Fatal(err)
		}
	}
	var del []string
	for i := 0; i < 5; i++ {
		del = append(del, sc.baseSegs[0][i].ExtID)
		delete(sc.base, sc.baseSegs[0][i].ExtID)
	}
	if _, err := ix.Commit(CommitOps{Delete: del}); err != nil {
		t.Fatal(err)
	}
	ix.Close()
}

func (sc crashScenario) expectAfter(op string) map[string]Document {
	m := map[string]Document{}
	for k, v := range sc.base {
		m[k] = v
	}
	if op == "commit" {
		for _, id := range sc.commitDel {
			delete(m, id)
		}
		for _, d := range sc.commitAdd {
			m[d.ExtID] = d
		}
	}
	return m // a merge changes no content
}

func TestCrashHelperIndexOp(t *testing.T) {
	point := os.Getenv("ATLAS_CRASH_POINT")
	op := os.Getenv("ATLAS_OP")
	if point == "" || op == "" {
		return
	}
	crashHook = func(p string) {
		if p == point {
			os.Exit(3)
		}
	}
	sc := newCrashScenario()
	ix, err := OpenIndex(os.Getenv("ATLAS_INDEX_DIR"), false)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(4)
	}
	switch op {
	case "commit":
		_, err = ix.Commit(CommitOps{Build: buildDocs(t, sc.commitAdd), Delete: sc.commitDel})
	case "merge":
		_, err = ix.MaybeMerge(MergePolicy{Factor: 2, FloorDocs: 1000})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "child:", err)
		os.Exit(4)
	}
	os.Exit(0)
}

func TestCommitAndMergeSurviveCrashes(t *testing.T) {
	sc := newCrashScenario()
	points := map[string][]string{
		"commit": {"before-segment", "segfile:" + filePostings, "segment-complete", "segment-renamed", "manifest-tmp-written", "manifest-renamed"},
		"merge":  {"before-merge", "segfile:" + filePostings, "merge-complete", "merge-renamed", "manifest-tmp-written", "manifest-renamed"},
	}
	for _, op := range []string{"commit", "merge"} {
		for _, point := range points[op] {
			t.Run(op+"/"+point, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "ix")
				sc.setup(t, dir)
				code := runChildOp(t, op, point, dir)
				if code != 3 {
					t.Fatalf("crash point %s never reached (exit %d)", point, code)
				}
				ix, err := OpenIndex(dir, true)
				if err != nil {
					t.Fatalf("reopen after crash (exit %d): %v", code, err)
				}
				defer ix.Close()
				want := sc.base
				if point == "manifest-renamed" {
					want = sc.expectAfter(op)
				}
				s := ix.Snapshot()
				checkAgainstModel(t, s, want)
				s.Release()
				m, _ := ReadManifest(dir)
				if got, exp := len(listDir(t, dir)), len(m.Segments)+len(m.Deletes)+1; got != exp {
					t.Fatalf("directory holds %v, manifest %+v", listDir(t, dir), m)
				}
				// The index must stay writable after recovery.
				if _, err := ix.Commit(CommitOps{Build: buildDocs(t, docsNamed(rand.New(rand.NewSource(5)), "post-", 3, 4))}); err != nil {
					t.Fatalf("commit after recovery: %v", err)
				}
			})
		}
	}
}

func runChildOp(t *testing.T, op, point, dir string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperIndexOp$")
	cmd.Env = append(os.Environ(), "ATLAS_CRASH_POINT="+point, "ATLAS_OP="+op, "ATLAS_INDEX_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.ExitCode() == 4 {
			t.Fatalf("child failed: %s", out)
		}
		return ee.ExitCode()
	}
	t.Fatal(err)
	return -1
}
