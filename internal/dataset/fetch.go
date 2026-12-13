package dataset

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Limits protect against a malicious or corrupt archive ("zip bomb").
const (
	maxEntryBytes = 256 << 20 // 256 MiB per extracted file
	maxTotalBytes = 1 << 30   // 1 GiB per archive
	maxEntries    = 1000
)

// Download fetches url into destFile. If destFile already exists it is reused.
// It returns the SHA-256 (hex) of the file. If wantSHA256 is not empty, the
// checksum must match or an error is returned (a mismatching existing file is
// left in place so it can be inspected, never silently replaced).
func Download(url, destFile, wantSHA256 string) (string, error) {
	if _, err := os.Stat(destFile); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(destFile), 0o755); err != nil {
			return "", err
		}
		if err := httpGet(url, destFile); err != nil {
			return "", err
		}
	}
	got, err := FileSHA256(destFile)
	if err != nil {
		return "", err
	}
	if wantSHA256 != "" && got != wantSHA256 {
		return got, fmt.Errorf("checksum mismatch for %s: got %s, want %s", destFile, got, wantSHA256)
	}
	return got, nil
}

func httpGet(url, destFile string) error {
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	// Write to a temporary name, then rename, so a partial download is never
	// mistaken for a complete one.
	tmp := destFile + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, destFile)
}

// FileSHA256 returns the lowercase hex SHA-256 of a file.
func FileSHA256(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Extract unpacks a zip archive into destDir. The archive is untrusted, so
// every entry is checked before anything is written:
//   - the name must be a relative, forward-slash path that stays inside destDir
//     (rejects "../x", "/x", "C:\x", "a\..\..\x");
//   - only regular files and directories are allowed (no symlinks);
//   - sizes and entry counts are capped;
//   - existing files are never overwritten.
//
// All entries are validated before the first byte is written.
func Extract(zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if len(zr.File) > maxEntries {
		return fmt.Errorf("archive has %d entries (limit %d)", len(zr.File), maxEntries)
	}
	var total uint64
	for _, f := range zr.File {
		if _, err := safeTarget(destDir, f.Name); err != nil {
			return err
		}
		if !f.Mode().IsRegular() && !f.FileInfo().IsDir() {
			return fmt.Errorf("unsupported entry type %v: %q", f.Mode().Type(), f.Name)
		}
		if f.UncompressedSize64 > maxEntryBytes {
			return fmt.Errorf("entry %q too large (%d bytes)", f.Name, f.UncompressedSize64)
		}
		total += f.UncompressedSize64
		if total > maxTotalBytes {
			return fmt.Errorf("archive expands beyond %d bytes", int64(maxTotalBytes))
		}
	}
	for _, f := range zr.File {
		target, _ := safeTarget(destDir, f.Name) // already validated
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := extractFile(f, target); err != nil {
			return err
		}
	}
	return nil
}

// safeTarget maps an archive entry name to a path under destDir, or errors.
func safeTarget(destDir, name string) (string, error) {
	bad := name == "" ||
		strings.ContainsRune(name, '\\') ||
		strings.ContainsRune(name, 0) ||
		strings.Contains(name, ":") ||
		strings.HasPrefix(name, "/") ||
		path.Clean(name) == ".." ||
		strings.HasPrefix(path.Clean(name), "../") ||
		!filepath.IsLocal(filepath.FromSlash(name))
	if bad {
		return "", fmt.Errorf("unsafe path in archive: %q", name)
	}
	return filepath.Join(destDir, filepath.FromSlash(name)), nil
}

func extractFile(f *zip.File, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	// O_EXCL: refuse to overwrite anything that already exists.
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	// Cap the real number of bytes read, not just the size the header claims.
	n, err := io.Copy(out, io.LimitReader(rc, maxEntryBytes+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > maxEntryBytes {
		return fmt.Errorf("entry %q exceeds %d bytes", f.Name, int64(maxEntryBytes))
	}
	return nil
}
