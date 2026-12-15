# Atlas

A search engine for programming documentation, written from scratch in Go.
The core (text analysis, inverted index, file format, compression, ranking,
WAND, segment merging, shard coordination) is implemented in this repository
rather than taken from a search library.

**Status:** Phase 2 complete (on-disk segments, SPIMI builder, compression, crash-safe publish; segment format v2). Phase 1 (in-memory index, BM25, SciFact evaluation) is the baseline. Next: WAND and Block-Max WAND (Phase 3).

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
cmd/        fetchdata, eval, indexer, bench
internal/   dataset, analysis, codec, index, search, eval, runinfo
testdata/   small hand-made fixtures used by tests
data/       downloaded datasets (git-ignored)
```

## Evaluation protocol (BEIR SciFact)

SciFact ships `qrels/train.tsv` (809 queries) and `qrels/test.tsv` (300 queries);
the two sets of queries are disjoint, and all judgments are binary.

- All tuning uses the **train** queries only. `cmd/eval` refuses to run more than
  one configuration on the test split, and appends every test run to
  `results/test_ledger.jsonl`, so the number of times the test set was used is
  auditable.
- Every run writes a JSON report with dataset file checksums, Go version, CPU,
  git commit and command line (`results/`).
- Reproduce: `go run ./cmd/fetchdata scifact`, then `go run ./cmd/eval -split train ...`.

### Tuning on the train split (NDCG@10, Recall@100)

| Experiment | Result |
|---|---|
| Defaults (k1=1.2, b=0.75, title boost 2.0, identifiers on, camel on) | 0.6321 / 0.9066 |
| Same, title boost 0 (body only) | 0.6782 / 0.9215 |
| Title boost sweep 0 to 2 | best around 0.3 (0.7001); flat from 0.2 to 0.5 |
| k1 in 0.6..2.0, b in 0.4..0.9 at boost 0.3 | plateau; best cell beats k1=1.2,b=0.75 by 0.0013 (noise) |
| Full identifier tokens on vs off (paired bootstrap, 809 queries) | -0.0070, 95% CI [-0.0129, -0.0010]: small real loss on SciFact (no code identifiers in it) |
| camelCase splitting on vs off | -0.0033, CI [-0.0085, +0.0014]: not significant |

The starting title boost (2.0) was a poor value for this corpus: titles are short,
so a single matching title word scored too high. Raw logs: `results/train_*.json`;
the bootstrap is `scripts/paired_bootstrap.py` over `results/paired/`.

### Frozen configuration (chosen on train only, before any test run)

`k1=1.2 b=0.75 title-boost=0.3 identifiers=false camel=true`

k1 and b stay at the textbook values because the surface is flat. Identifier
tokens are off *for the SciFact evaluation only*; the default for the
programming-documentation index keeps them on, since SciFact cannot measure
their value there.

```
go run ./cmd/eval -split test -title-boost 0.3 -identifiers=false -camel=true
```

### Final result (test split, frozen configuration, one run)

| Split | Queries | NDCG@10 | Recall@100 |
|---|---|---|---|
| test | 300 | **0.6924** | **0.9242** |
| train (for reference, the tuning set) | 809 | 0.7001 | 0.9320 |

Commit `2fd4236`, Go 1.26.0, Windows 11, Intel i5-1135G7 (8 logical CPUs), 7.7 GB RAM.
Raw report: `results/test_20261213T200149Z.json`; the run is recorded in
`results/test_ledger.jsonl` (one entry: the test split was used once).

The target for this phase was about 0.65 or higher. Published BM25 numbers for
SciFact are roughly 0.665 to 0.68 depending on the field setup; this repository
makes no claim of beating them: the pipeline, tokenizer and field handling
differ, and the point here is a correct, measured baseline.
Caveats: 181 documents are judged relevant in both splits, and claims come in
near-duplicate pairs across splits, so train-tuned settings are a little
optimistic proxies for an independent test set.

## Phase 2: on-disk index

An index is a directory with a `MANIFEST` and one or more `seg-N/` segments. A
segment is six files, each framed `magic | version | kind | payload | CRC32C`:
`terms.dict` (front-coded term blocks), `postings.bin` (per term a skip table,
then blocks of up to 128 postings, delta + varint), `positions.bin`, `doclens.bin`,
`ids.bin` and `seg.meta` (JSON, including the analyzer options the index was
built with). Segments are memory-mapped (`github.com/edsrzf/mmap-go`).

`cmd/indexer` builds an index with SPIMI: postings accumulate in memory up to a
budget, spill to sorted run files, and are merged by a k-way heap. The merged
segment is **byte-identical for every budget**. A segment is written to a
temporary directory, renamed, and only then added to the manifest (itself
replaced by write-temp, fsync, rename), so a crash leaves either the old or the
new index; `RecoverIndex` removes what a crash left behind. This is tested by
re-running the test binary as a child process that exits at each of 11 points.

Platform for all numbers: Windows 11, Go 1.26.0, Intel i5-1135G7 (8 logical CPUs),
7.7 GB RAM, SciFact (5,183 docs), analyzer `identifiers=false camel=true`. Sizes are
deterministic. **The timing tables below were measured on format v1** (the power source was
not recorded then, though the speed matched a full-clock CPU), and a v2 re-measurement is
pending: a first attempt ran on battery at 900 of 2,401 MHz, about 2.5 times slower for
everything including the unchanged analysis step, and was discarded. Reports now record
`power_source`, and `cmd/bench` warns when it is on battery.
Raw reports are in `results/`.

### Size (`results/index_20261215T110047Z.json`, format v2)

| File | On disk | Fixed-width baseline | Ratio |
|---|---|---|---|
| terms.dict | 523,687 | 1,187,235 | 2.27x |
| postings.bin | 1,290,422 | 4,480,000 | 3.47x |
| positions.bin | 1,048,201 | 3,449,364 | 3.29x |
| doclens.bin + ids.bin (+ 268 B seg.meta) | 102,068 | 101,800 | 1.00x |
| **total** | **2,964,378** | **9,218,399** | **3.11x** |

560,000 postings, 862,341 positions, 33,458 terms, 35,751 blocks. The index is 38.1% of the
raw corpus text (7.77 MB). The "fixed-width baseline" is a layout with 4-byte
doc IDs/frequencies/positions, which is what the ratio is against, not against
a general-purpose compressor.

**Format v1 to v2.** In v1 every term had a 20-byte skip table, which was 36.8% of
`postings.bin` (715,020 of 1,941,782 bytes) because almost every term has a single
block (total index 3,538,105 bytes, `results/index_20261213T203536Z.json`). In v2 a
term with at most 128 postings has no skip table: its block starts at its postings
offset and its `maxTF` and `minDocLen` (the bounds Block-Max WAND needs) are stored in its
dictionary entry. Skip tables are now 63,660 bytes (4.9% of `postings.bin`). The
dictionary grew by 77,633 bytes, `postings.bin` shrank by 651,360, and the total
fell 16.2%. Search results are unchanged: per-query scores are identical to the in-memory run.
v1 segments are rejected at open (rebuild them).

### Build time against memory budget (`results/bench_build_20261213T204211Z.json`)

`go run ./cmd/bench build`: 5 repetitions per budget, run in rotation. Time includes
analysis (analysis alone: 1.53 s, median).

| Budget | Runs merged | Median build | Estimated peak | Heap growth (coarse) |
|---|---|---|---|---|
| 64 KiB | 991 | 6.44 s (5.15 to 12.6) | 96 KiB | 68 MiB |
| 1 MiB | 28 | 2.58 s | 1 MiB | 11 MiB |
| 16 MiB | 1 | 1.99 s | 12 MiB | 39 MiB |
| 64 MiB | 1 | 1.92 s | 12 MiB | 38 MiB |
| unlimited | 1 | 1.94 s | 12 MiB | 38 MiB |

The output hash was identical across all 25 builds. The whole corpus fits in 12 MiB of
estimated postings memory, so budgets of 16 MiB and up never spill; "heap growth" is a
sampled `HeapAlloc` that includes uncollected garbage, so treat it as a rough
guide only. At very small budgets the merge, not the budget, sets memory use: each
open run file has a 64 KiB read buffer, which explains the 68 MiB at 991 runs.
There is no multi-pass merge yet (a build with a tiny budget over a large corpus
would also hold thousands of files open).

### Query latency, memory vs. mmap'd segment (`results/bench_query_20261213T204349Z.json`)

`go run ./cmd/bench query`: the 809 SciFact **train** queries, top 100, exhaustive
scoring, single thread, 5 alternating passes after a discarded warm-up each
(4,035,536 postings scored per pass). Per-query timing uses the Windows
performance counter (100 ns resolution): Go's own clock steps by ~0.5 ms here.

| | mean | p50 | p95 | p99 | max |
|---|---|---|---|---|---|
| in-memory | 524 µs | 449 µs | 1,122 µs | 1,703 µs | 21,890 µs |
| on-disk (mmap) | 596 µs | 533 µs | 1,243 µs | 1,655 µs | 3,632 µs |

**Warm cache only.** Opening a segment verifies every CRC, which reads all of its
files, so they are resident in the OS cache; a cold-cache run was not measured. The
single 21.9 ms in-memory maximum is a one-off outlier, not a property of the
index. The two paths return identical hits and bit-identical scores in every pass.
The on-disk path is about 14% slower on the mean and 19% at the median here (the
p99 values are within noise of each other); the gap is plausibly block decoding, but I did not profile it; this is an exhaustive scorer, so it says nothing yet about the pruned
algorithms of Phase 3.

Equality of the disk and memory paths is also a test: `internal/search` compares
`Exhaustive` on both for random multi-block corpora and for all 809 train queries.
`go run ./cmd/eval -index index/scifact -split train -title-boost 0.3` evaluates the
on-disk index and reproduces NDCG@10 0.7001 / Recall@100 0.9320 (train) with
per-query scores identical to the in-memory run.

### Reproduce

```
go run ./cmd/fetchdata scifact
go run ./cmd/indexer -beir data/scifact -index index/scifact -budget 4194304 -replace
go run ./cmd/bench build
go run ./cmd/bench query
go test -race ./...
```
