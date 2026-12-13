// Command fetchdata downloads a dataset archive, verifies its pinned SHA-256
// and unpacks it under the data directory.
//
//	go run ./cmd/fetchdata -data data scifact
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/govinddwivedi-git/atlas/internal/dataset"
)

func main() {
	dataDir := flag.String("data", "data", "directory that holds downloaded datasets")
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) != dataset.SciFact.Name {
		fmt.Fprintln(os.Stderr, "usage: fetchdata [-data dir] scifact")
		os.Exit(2)
	}
	if err := run(*dataDir, dataset.SciFact); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(dataDir string, src dataset.Source) error {
	zipPath := filepath.Join(dataDir, "downloads", src.Name+".zip")
	sum, err := dataset.Download(src.URL, zipPath, src.SHA256)
	if err != nil {
		return err
	}
	fmt.Printf("archive %s sha256=%s (matches pinned value)\n", zipPath, sum)

	out := filepath.Join(dataDir, src.Name)
	if _, err := os.Stat(out); err == nil {
		fmt.Printf("%s already exists; not extracting again\n", out)
		return nil
	}
	if err := dataset.Extract(zipPath, dataDir); err != nil {
		return err
	}
	fmt.Println("extracted to", out)
	return nil
}
