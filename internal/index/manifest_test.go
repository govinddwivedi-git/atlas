package index

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

func docsForSeed(seed int64) []Document {
	return randomDocs(rand.New(rand.NewSource(seed)), 60, 20)
}

// buildInto returns a Publish build function that indexes docs with a small
// budget (so the merge runs) into the segment directory it is given.
func buildInto(docs []Document, tempDir string) func(string) error {
	return func(segDir string) error {
		b, err := NewBuilder(BuilderOptions{MemBudget: 400, TempDir: tempDir})
		if err != nil {
			return err
		}
		for _, d := range docs {
			if err := b.Add(d); err != nil {
				b.Abort()
				return err
			}
		}
		_, err = b.Finish(segDir)
		return err
	}
}

// ---- the crash-test child process ------------------------------------------

// TestCrashHelperProcess is not a test: it is the body of the child process
// started by runChild. Without ATLAS_CRASH_POINT it returns immediately.
// With it, it publishes a segment and calls os.Exit at the named point, which
// skips every deferred cleanup just as a kill would.
func TestCrashHelperProcess(t *testing.T) {
	point := os.Getenv("ATLAS_CRASH_POINT")
	if point == "" {
		return
	}
	seed, _ := strconv.ParseInt(os.Getenv("ATLAS_SEED"), 10, 64)
	crashHook = func(p string) {
		if p == point {
			os.Exit(3)
		}
	}
	_, err := Publish(os.Getenv("ATLAS_INDEX_DIR"), buildInto(docsForSeed(seed), os.Getenv("ATLAS_TEMP")))
	if err != nil {
		fmt.Fprintln(os.Stderr, "child publish failed:", err)
		os.Exit(4)
	}
	os.Exit(0) // finished without reaching the crash point
}

func runChild(t *testing.T, point, indexDir string, seed int64) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperProcess$")
	cmd.Env = append(os.Environ(),
		"ATLAS_CRASH_POINT="+point, "ATLAS_INDEX_DIR="+indexDir,
		"ATLAS_SEED="+strconv.FormatInt(seed, 10), "ATLAS_TEMP="+t.TempDir())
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

// ---- helpers ------------------------------------------------------------------

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// assertIndexState checks the recovered index: the manifest has the expected
// segments, nothing else is in the directory, and every segment is intact and
// holds exactly the documents of its seed.
func assertIndexState(t *testing.T, dir string, m Manifest, seeds []int64) {
	t.Helper()
	if len(m.Segments) != len(seeds) || m.Generation != uint64(len(seeds)) {
		t.Fatalf("manifest = %+v, want %d segment(s)", m, len(seeds))
	}
	want := append([]string(nil), m.Segments...)
	if len(seeds) > 0 {
		want = append(want, manifestName)
	}
	sort.Strings(want)
	if got := listDir(t, dir); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("directory holds %v, want exactly %v (garbage left or file missing)", got, want)
	}
	for i, name := range m.Segments {
		seg, err := OpenSegment(filepath.Join(dir, name), true)
		if err != nil {
			t.Fatalf("segment %s does not open: %v", name, err)
		}
		assertSameReaders(t, memOf(t, docsForSeed(seeds[i])), seg, rand.New(rand.NewSource(1)))
		seg.Close()
	}
}

// ---- tests ------------------------------------------------------------------

func TestPublishTwiceAndRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	temp := t.TempDir()
	for i, seed := range []int64{1, 2} {
		m, err := Publish(dir, buildInto(docsForSeed(seed), temp))
		if err != nil || m.Generation != uint64(i+1) {
			t.Fatalf("publish %d: %+v %v", i, m, err)
		}
	}
	m, err := ReadManifest(dir)
	if err != nil || fmt.Sprint(m.Segments) != "[seg-000001 seg-000002]" {
		t.Fatalf("manifest %+v %v", m, err)
	}
	assertIndexState(t, dir, m, []int64{1, 2})
}

func TestReadManifestMissingIsEmptyButDamagedIsAnError(t *testing.T) {
	dir := t.TempDir()
	m, err := ReadManifest(dir)
	if err != nil || m.Generation != 0 || len(m.Segments) != 0 {
		t.Fatalf("missing manifest: %+v %v", m, err)
	}
	if _, err := Publish(dir, buildInto(docsForSeed(1), t.TempDir())); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, manifestName)
	b, _ := os.ReadFile(path)
	b[len(b)/2] ^= 0x01
	os.WriteFile(path, b, 0o644)
	if _, err := ReadManifest(dir); !errors.Is(err, codec.ErrChecksum) {
		t.Fatalf("damaged manifest: err = %v, want checksum error (it must not read as an empty index)", err)
	}
	// And recovery must refuse to guess rather than delete segments.
	if _, err := RecoverIndex(dir); err == nil {
		t.Fatal("RecoverIndex accepted a damaged manifest")
	}
	if _, err := os.Stat(filepath.Join(dir, "seg-000001")); err != nil {
		t.Fatalf("segment was deleted although the manifest is only damaged: %v", err)
	}
}

func TestFailedBuildChangesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	if _, err := Publish(dir, buildInto(docsForSeed(1), t.TempDir())); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	if _, err := Publish(dir, func(segDir string) error {
		os.Mkdir(segDir, 0o755) // a half-built segment
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	m, _ := ReadManifest(dir)
	assertIndexState(t, dir, m, []int64{1})
}

func TestRecoverRemovesOnlyGarbage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	if _, err := Publish(dir, buildInto(docsForSeed(1), t.TempDir())); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(dir, "seg-000099"), 0o755)     // renamed but never published
	os.Mkdir(filepath.Join(dir, "seg-000002.tmp"), 0o755) // half-built
	os.WriteFile(filepath.Join(dir, "MANIFEST.tmp"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o644)

	if _, err := RecoverIndex(dir); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(listDir(t, dir)); got != "[MANIFEST notes.txt seg-000001]" {
		t.Fatalf("after recovery: %s (garbage must go, unrelated files must stay)", got)
	}
}

func TestRecoverDetectsMissingSegment(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	if _, err := Publish(dir, buildInto(docsForSeed(1), t.TempDir())); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(dir, "seg-000001"))
	if _, err := RecoverIndex(dir); err == nil {
		t.Fatal("a manifest naming a missing segment must be an error")
	}
}

// Every point at which a publish can be killed. Until the manifest rename the
// index must come back exactly as it was; after it, exactly as published.
func TestCrashAtEveryPublishPoint(t *testing.T) {
	points := []string{
		"before-segment",
		"segfile:" + filePostings, "segfile:" + filePositions, "segfile:" + fileDict,
		"segfile:" + fileDocLens, "segfile:" + fileIDs, "segfile:" + fileMeta,
		"segment-complete", "segment-renamed", "manifest-tmp-written", "manifest-renamed",
	}
	for _, populated := range []bool{false, true} {
		for _, point := range points {
			t.Run(fmt.Sprintf("populated=%v/%s", populated, point), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "index")
				var before []int64
				if populated {
					if _, err := Publish(dir, buildInto(docsForSeed(1), t.TempDir())); err != nil {
						t.Fatal(err)
					}
					before = []int64{1}
				}
				if code := runChild(t, point, dir, 2); code != 3 {
					t.Fatalf("child exited with %d; it never reached crash point %q", code, point)
				}

				want := before
				if point == "manifest-renamed" {
					want = append(append([]int64(nil), before...), 2)
				}
				m, err := RecoverIndex(dir)
				if err != nil {
					t.Fatalf("recovery failed: %v", err)
				}
				assertIndexState(t, dir, m, want)

				// The recovered index must accept the next publish.
				m2, err := Publish(dir, buildInto(docsForSeed(3), t.TempDir()))
				if err != nil {
					t.Fatalf("publish after recovery: %v", err)
				}
				assertIndexState(t, dir, m2, append(append([]int64(nil), want...), 3))
			})
		}
	}
}

// Control: the child reaches the end when told to crash nowhere.
func TestChildWithoutCrashPublishes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	if code := runChild(t, "no-such-point", dir, 2); code != 0 {
		t.Fatalf("child exit code %d", code)
	}
	m, err := RecoverIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertIndexState(t, dir, m, []int64{2})
}
