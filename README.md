# Atlas

A search engine for programming documentation, written from scratch in Go.
The core (text analysis, inverted index, file format, compression, ranking,
WAND, segment merging, shard coordination) is implemented in this repository
rather than taken from a search library.

**Status:** Phase 1 in progress (in-memory index, BM25, evaluation on BEIR SciFact).

## Requirements

- Go 1.26 or newer.
- For `go test -race` on Windows: a 64-bit MinGW-w64 gcc, selected explicitly
  with `go env -w CC=<path to x86_64 gcc.exe>`.

## Module path

The module is `github.com/govinddwivedi-git/atlas`. To rename it:

```
go mod edit -module NEW/PATH
# then replace the old import prefix in all .go files
```

## Layout

```
cmd/        programs (eval is the first)
internal/   dataset, analysis, index, search, eval
testdata/   small hand-made fixtures used by tests
data/       downloaded datasets (git-ignored)
```
