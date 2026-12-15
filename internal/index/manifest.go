package index

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/govinddwivedi-git/atlas/internal/codec"
)

// An index directory holds immutable segments and one MANIFEST naming the live
// ones:
//
//	index/
//	  MANIFEST            framed JSON: format, generation, segment names
//	  seg-000001/ ...     one directory per segment
//
// The manifest is the only thing that makes a segment visible, and it is
// replaced atomically (write MANIFEST.tmp, fsync, rename over MANIFEST). A new
// segment is built in "seg-N.tmp", fsynced file by file, renamed to "seg-N",
// and only then added to the manifest. A crash at any point therefore leaves
// either the old manifest or the new one, and whatever the crash left behind is
// garbage that RecoverIndex deletes.
//
// This assumes a single writer. Windows has no directory fsync, so after a
// power loss (not a process crash) the rename itself may not be durable there;
// the CRC-protected manifest guarantees a damaged one is detected, not used.

const (
	manifestName   = "MANIFEST"
	manifestFormat = 1
)

// Manifest lists the live segments of an index.
type Manifest struct {
	Format     int      `json:"format"`
	Generation uint64   `json:"generation"` // increases by one per publish
	Segments   []string `json:"segments"`   // oldest first
	// Deletes maps a segment name to the file (in the index directory) holding
	// its tombstones. A segment without an entry has no deleted documents.
	Deletes map[string]string `json:"deletes,omitempty"`
}

// crashHook is called at the named points of a publish. It does nothing in
// production; tests replace it with a function that exits the process, which
// skips all deferred cleanup exactly like a kill would.
var crashHook = func(point string) {}

// ReadManifest reads the manifest. A missing file means an empty index; a
// damaged one is an error (never silently treated as empty).
func ReadManifest(indexDir string) (Manifest, error) {
	b, err := os.ReadFile(filepath.Join(indexDir, manifestName))
	if errors.Is(err, os.ErrNotExist) {
		return Manifest{Format: manifestFormat}, nil
	}
	if err != nil {
		return Manifest{}, err
	}
	payload, err := codec.Open(b, codec.KindManifest, true)
	if err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(payload, &m); err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	if m.Format != manifestFormat {
		return Manifest{}, fmt.Errorf("manifest: %w: format %d", codec.ErrUnsupportedVersion, m.Format)
	}
	return m, nil
}

// WriteManifest atomically replaces the manifest.
func WriteManifest(indexDir string, m Manifest) error {
	payload, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	framed, err := codec.Frame(codec.KindManifest, payload)
	if err != nil {
		return err
	}
	tmp := filepath.Join(indexDir, manifestName+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(framed)
	if e := f.Sync(); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	crashHook("manifest-tmp-written")
	if err := os.Rename(tmp, filepath.Join(indexDir, manifestName)); err != nil {
		return err
	}
	syncDir(indexDir)
	crashHook("manifest-renamed")
	return nil
}

// syncDir flushes a directory's entries to disk where the OS supports it.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return // a directory cannot be opened for fsync on Windows
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// RecoverIndex returns the current manifest and deletes whatever an
// interrupted publish left behind: temporary files and directories (names
// ending in ".tmp") and segment directories the manifest does not list. Other
// files in the directory are left alone. A segment listed in the manifest but
// missing on disk is an error.
func RecoverIndex(indexDir string) (Manifest, error) {
	m, err := ReadManifest(indexDir)
	if err != nil {
		return Manifest{}, err
	}
	entries, err := os.ReadDir(indexDir)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return Manifest{}, err
	}
	live := map[string]bool{}
	for _, s := range m.Segments {
		live[s] = true
	}
	liveDel := map[string]bool{}
	for _, f := range m.Deletes {
		liveDel[f] = true
	}
	present := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		present[name] = true
		garbage := strings.HasSuffix(name, ".tmp") || (strings.HasPrefix(name, "seg-") && !live[name]) ||
			(strings.HasPrefix(name, "del-") && !liveDel[name])
		if garbage {
			if err := os.RemoveAll(filepath.Join(indexDir, name)); err != nil {
				return Manifest{}, err
			}
		}
	}
	for _, s := range m.Segments {
		if !present[s] {
			return Manifest{}, fmt.Errorf("index: manifest lists %s but it is missing", s)
		}
	}
	for seg, f := range m.Deletes {
		if !live[seg] {
			return Manifest{}, fmt.Errorf("index: manifest has deletes for unlisted segment %s", seg)
		}
		if !present[f] {
			return Manifest{}, fmt.Errorf("index: manifest lists %s but it is missing", f)
		}
	}
	return m, nil
}

// Publish builds a new segment and adds it to the index atomically. build is
// given the path of a directory that must not exist yet and must create a
// complete segment there (for example Builder.Finish). If build fails nothing
// changes.
func Publish(indexDir string, build func(segDir string) error) (Manifest, error) {
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		return Manifest{}, err
	}
	m, err := RecoverIndex(indexDir)
	if err != nil {
		return Manifest{}, err
	}
	next := m.Generation + 1
	name := fmt.Sprintf("seg-%06d", next)
	tmp := filepath.Join(indexDir, name+".tmp")

	crashHook("before-segment")
	if err := build(tmp); err != nil {
		os.RemoveAll(tmp)
		return m, err
	}
	crashHook("segment-complete")
	syncDir(tmp)
	if err := os.Rename(tmp, filepath.Join(indexDir, name)); err != nil {
		os.RemoveAll(tmp)
		return m, err
	}
	syncDir(indexDir)
	crashHook("segment-renamed")

	updated := Manifest{Format: manifestFormat, Generation: next, Segments: append(append([]string(nil), m.Segments...), name), Deletes: m.Deletes}
	if err := WriteManifest(indexDir, updated); err != nil {
		return m, err
	}
	return updated, nil
}
