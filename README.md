# Atlas

A search engine for programming documentation, written from scratch in Go.
The core (text analysis, inverted index, file format, compression, ranking,
WAND, segment merging, shard coordination) is implemented in this repository
rather than taken from a search library.

**Status:** Phase 1 complete (in-memory index, BM25, evaluation on BEIR SciFact). Next: on-disk segments (Phase 2).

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
