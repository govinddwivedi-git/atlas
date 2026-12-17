# Atlas

A search engine for programming documentation, written from scratch in Go.
The core (text analysis, inverted index, file format, compression, ranking,
WAND, segment merging, shard coordination) is implemented in this repository
rather than taken from a search library.

**Status:** Phases 0-7 complete: BM25 and SciFact evaluation, on-disk segments, WAND / Block-Max WAND / phrases, crawler, PageRank, spelling, UI, incremental updates with tombstones and tiered merging, sharding with a coordinator, replicas and a cache, and load tests. Phase 8 (hybrid/semantic search, optional) was not started. Measurements are in [BENCHMARKS.md](BENCHMARKS.md); known limitations are stated in each phase's section.

## Highlights

- **From scratch:** analyzer, inverted index, compressed on-disk format with block headers, SPIMI builder, BM25, WAND and
  Block-Max WAND, phrase queries, tombstones, segment merging, sharding with exact global scoring. Only HTML parsing,
  robots.txt, stemming and mmap use libraries.
- **Verified, not assumed:** the pruned algorithms, the multi-segment reader, the merge and the sharded coordinator are all
  tested to return bit-identical results to a plain scan or a single index; crash-safety is tested by killing a child
  process at every step of a commit; fuzz tests cover the file parsers.
- **Measured honestly:** SciFact NDCG@10 0.692 on the test split (one frozen run); every performance number comes from a
  script in this repo with the machine recorded, including the cases where the "faster" design is slower on this data
  (see [BENCHMARKS.md](BENCHMARKS.md)).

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
cmd/        fetchdata, eval, indexer, bench, crawl, atlas, cluster, loadtest
internal/   dataset, analysis, codec, index, search, eval, runinfo,
            docstore, htmlx, crawl, dedup, pagerank, suggest, snippet, site, web, cluster
loadtest/   k6 script (not run) and the query list
scripts/    gen_benchmarks.py (BENCHMARKS.md from results/)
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
7.7 GB RAM, on mains power (recorded as `power_source` in every report; `cmd/bench` warns on
battery, where this CPU ran at 900 of 2,401 MHz), SciFact (5,183 docs), analyzer
`identifiers=false camel=true`, segment format v2. Raw reports are in `results/`.

### Build time against memory budget (`results/bench_build_20261215T113540Z.json`)

`go run ./cmd/bench build`: 5 repetitions per budget, run in rotation. Time includes
analysis (analysis alone: 1.20 s, median).

| Budget | Runs merged | Median build | Estimated peak | Heap growth (coarse) |
|---|---|---|---|---|
| 64 KiB | 991 | 4.91 s | 96 KiB | 69 MiB |
| 1 MiB | 28 | 1.94 s | 1 MiB | 12 MiB |
| 16 MiB | 1 | 1.59 s | 12 MiB | 38 MiB |
| 64 MiB | 1 | 1.68 s | 12 MiB | 39 MiB |
| unlimited | 1 | 1.64 s | 12 MiB | 39 MiB |

The output hash was identical across all 25 builds. The whole corpus fits in 12 MiB of
estimated postings memory, so budgets of 16 MiB and up never spill; "heap growth" is a
sampled `HeapAlloc` that includes uncollected garbage, so treat it as a rough
guide only. At very small budgets the merge, not the budget, sets memory use: each
open run file had a 64 KiB read buffer, which explained the 69 MiB at 991 runs. Phase 5 sized those
buffers from the budget (see below). There is no multi-pass merge yet.

### Query latency, memory vs. mmap'd segment (`results/bench_query_20261215T113552Z.json`)

`go run ./cmd/bench query`: the 809 SciFact **train** queries, top 100, exhaustive
scoring, single thread, 5 alternating passes after a discarded warm-up each. Per-query
timing uses the Windows performance counter (100 ns resolution): Go's own clock steps by
~0.5 ms here.

| | mean | p50 | p95 | p99 |
|---|---|---|---|---|
| in-memory | 547 us | 453 us | 1,221 us | 2,014 us |
| on-disk (mmap) | 603 us | 515 us | 1,256 us | 1,840 us |

**Warm cache only** (opening verifies every CRC, so the pages are resident; cold cache was
not measured). The disk path is about 10% slower on the mean and 14% at the median, and
results are identical in every pass. The 61 ms disk maximum in this run is a single outlier.
Disk-vs-memory equality is also a test (`internal/search`: random multi-block corpora and
all 809 train queries), and `eval -index` reproduces train NDCG@10 0.7001 / Recall@100 0.9320.

### Reproduce

```
go run ./cmd/fetchdata scifact
go run ./cmd/indexer -beir data/scifact -index index/scifact -budget 4194304 -replace
go run ./cmd/bench build
go run ./cmd/bench query
go run ./cmd/bench algos
go test -race ./...
```

## Phase 3: WAND, Block-Max WAND, phrase queries

`search.Run(algo, reader, stats, params, query, k)` runs a query with `AlgoExhaustive`,
`AlgoWAND` or `AlgoBlockMaxWAND`. **All three return the same hits with bit-identical
scores**; that is a test, not a hope (see below). Score bounds come from each block's
`maxTF` and `minDocLen` (stored in format v2) and are exposed without decoding the block.

**Exactness.** A document is skipped only when an upper bound on its score is strictly
below the current k-th score, and equal scores are ranked by external ID, so ties
are never pruned. Bounds carry a relative 1e-9 slack because float64 BM25 is not exactly
monotone: with b=1 and an empty document, `Score(tf+1)` can round one ulp below
`Score(tf)` (found by search, pinned in `TestUpperBoundNeedsSlack`).

**Phrase queries** use double quotes: `python "list comprehension" tutorial`. A phrase is a
filter: the terms must occur in one field (title or body) at the query's relative positions.
Scoring is plain BM25 over all terms, with no phrase bonus. Stop-word positions are kept,
so a stop word inside a phrase is a one-word wildcard ("state of the art" also matches
"state or a art"). A phrase containing a term absent from the index matches nothing.
Candidates still come from the OR of all terms and are rejected afterwards, so phrase queries
are not optimized.

**Tests:** against the exhaustive search on random skewed corpora (memory and disk,
random k, b=0 and b=1, zero title weight), forced ties, all-zero scores, a block-skip stress
case (381,178 skips), a case where the best document is the first posting of a block, and all
809 SciFact train queries at k=10 and 100. Phrases are checked against a direct
implementation of the definition (34,709 accepted and 55,703 rejected document/query pairs).
Mutating the code (`>=` to `>`, skipping one document too far, dropping the slack, ignoring
offsets, letting a phrase span fields) makes these tests fail.

### Results (`results/bench_algos_20261215T114249Z.json`)

`go run ./cmd/bench algos`: warm cache, single thread, rotating order, 5 passes; the run
aborts if any algorithm returns different hits. Counters are per-query averages.

SciFact train queries (real data, 5,183 documents), on-disk segment:

| k | Algorithm | mean | p50 | p99 | postings scored | docs scored |
|---|---|---|---|---|---|---|
| 10 | exhaustive | 477 us | 419 us | 1,437 us | 4,988 | 2,749 |
| 10 | WAND | 637 us | 517 us | 2,380 us | 858 | 255 |
| 10 | Block-Max WAND | 848 us | 667 us | 3,463 us | 811 | 240 |
| 100 | exhaustive | 532 us | 471 us | 1,563 us | 4,988 | 2,749 |
| 100 | WAND | 842 us | 720 us | 2,643 us | 2,463 | 976 |
| 100 | Block-Max WAND | 1,007 us | 837 us | 3,260 us | 2,382 | 937 |

**On SciFact the pruned algorithms do 5 to 10 times less scoring work and are slower.** The
lists are short (about 51 blocks decoded per query in total, one or two per list, and the first block
of every list is always decoded), so there is almost nothing to skip, and the bookkeeping
(sorting lists by document, computing bounds) costs more than the scoring it saves.

Synthetic collection (**generated, not real**: 200,000 documents, Zipf(1.07) over 50,000 words,
1,000 queries of 2 to 6 words drawn from the same distribution):

| k | Algorithm | mean | p50 | p99 | postings scored | docs scored | blocks decoded |
|---|---|---|---|---|---|---|---|
| 10 | exhaustive | 16,028 us | 16,832 us | 32,251 us | 344,135 | 166,562 | 2,692 |
| 10 | WAND | 4,933 us | 3,367 us | 27,557 us | 13,125 | 4,056 | 1,836 |
| 10 | Block-Max WAND | 6,582 us | 3,958 us | 41,610 us | 9,608 | 2,953 | 1,648 |
| 100 | exhaustive | 16,234 us | 17,063 us | 31,939 us | 344,135 | 166,562 | 2,692 |
| 100 | WAND | 7,644 us | 6,095 us | 31,209 us | 32,482 | 11,122 | 2,397 |
| 100 | Block-Max WAND | 10,776 us | 7,854 us | 52,701 us | 27,010 | 9,271 | 2,332 |

With long lists WAND is 3.2 times faster than exhaustive at k=10 (2.1 times at k=100), at the
median. **Block-Max WAND does the least scoring work but is slower than plain WAND in my
implementation**, with a worse p99. Its per-pivot cost (a binary search in every list's skip table, then
a retry) outweighs the extra skipping at these list lengths; I did not profile or tune it, so this says
something about this implementation on this data, not about Block-Max WAND in general. The synthetic
queries draw their words from the document distribution, so they contain very frequent words; real
query logs differ.

Phrase queries on SciFact (first two words of each train query quoted; `results/` same file) are
not faster with pruning either. They show the cost of filter-after-OR candidates: about 2,000 to 2,600
documents per query are rejected by the filter.


## Phase 4: crawler, PageRank, spelling, autocomplete, UI

```
go run ./cmd/crawl -seed http://localhost:8000/ -allow localhost:8000 -out site   # crawl, dedup, build index + PageRank
go run ./cmd/atlas -site site                                                      # http://127.0.0.1:8080/
```

**Crawler safety is structural.** `-allow` is required and a host outside it is never requested, however it was
found (link or redirect). robots.txt is fetched first per host and obeyed, including `Crawl-delay`; a 5xx or
unreachable robots.txt means "disallow everything", 4xx means "allow everything". Requests to one host are
serialized and spaced by `-delay` (default 1 s); page count, depth, body size and redirect chain are capped. One
dispatcher goroutine owns all state; workers only do HTTP. The crawler has been run only against in-process test
servers and a local file server: **no real website has been crawled**.

**Pipeline.** Pages are parsed with `golang.org/x/net/html` (visible text, title, links, canonical, robots meta;
`noindex` pages are not stored, `nofollow` links are not followed), near-duplicates are dropped with SimHash
(64-bit fingerprint of word 3-grams; distance <= 3, found with a 4-block pigeonhole index that matches a brute-force
scan in the tests) and the survivors go to an append-only, checksummed document store (`internal/docstore`, torn-tail
recovery tested at every byte offset). Links from a dropped duplicate are credited to the page that was kept.

**Ranking.** BM25 retrieval is unchanged (WAND by default; all algorithms give identical results). The top 100 hits
are then re-ranked by `bm25 * (1 + 0.2 * pagerank / max_pagerank)`. PageRank is power iteration (damping 0.85,
dangling pages spread uniformly, self-links and repeated links ignored), checked against a hand solution and a dense
linear solve. **The 0.2 weight is a heuristic and has not been evaluated**: SciFact has no links and a crawled site has
no relevance judgments, so there is no measurement of whether the prior helps.

**Spelling and autocomplete.** "Did you mean" corrects words that do not occur in the indexed text to the nearest
dictionary word within 2 edits (insert, delete, substitute, adjacent swap), using a SymSpell-style delete index that returns
exactly what a full scan returns (the scan comparison found and fixed a bug with one-letter words). Autocomplete
returns up to 3 page titles starting with the input, then completions of the last word. Dictionaries are built from the
stored page text at startup.

**UI.** `internal/web` serves a single page and `/api/search`, `/api/suggest`, `/healthz`. Titles and snippets reach
the page as JSON strings and are inserted with `textContent` (a test fails if the script ever uses `innerHTML`),
snippets are lists of (text, matched) parts, and a strict Content-Security-Policy forbids inline script. The server
binds to 127.0.0.1 by default, has no authentication, and sets read/write timeouts.

No retrieval-quality numbers are claimed for Phase 4: the work is about correctness of the parts, and none of it
changes the SciFact results. Latency of the UI path was not benchmarked.

## Phase 5: incremental updates and merging

```
go run ./cmd/crawl -seed http://localhost:8000/ -allow localhost:8000 -out site -update   # add to an existing site
go run ./cmd/bench segments                                                               # multi-segment cost
```

**Model.** An index directory is a list of immutable segments plus, per segment, an optional *tombstone* file (a
checksummed bitset of deleted documents). One `MANIFEST` names them all and is replaced atomically. `Index.Commit`
writes a new segment and new tombstones and switches both with a single manifest rename, so an update (delete the old
version, add the new one) is visible all at once or not at all. Readers take a `Snapshot`, which pins the segments and
tombstones of one manifest generation by reference count; a segment that a commit or merge retires is closed and
deleted only after the last snapshot using it is released (Windows cannot delete a mapped file anyway).

**Reading several segments.** `MultiReader` gives the segments one DocID space, skips tombstoned postings, and
implements the block-max interface (list bounds are the max/min over segments, `ShallowAdvance` goes to the right
segment), so WAND and Block-Max WAND run unchanged. Statistics (document count, total length, DF) *include deleted
documents until a merge*, as Lucene does, so scores before a merge can differ slightly from a fresh build of the live
documents; after a merge they are identical.

**Merging.** `MergeSegments` k-way merges the term dictionaries, renumbers surviving documents and drops deleted ones.
Its output is byte-for-byte the segment a fresh build of the surviving documents produces (tested on random corpora with
0-90% deleted). The tiered policy (`ChooseMerge`, a pure function) merges 4 adjacent segments of the same size tier, and
rewrites any segment more than 30% deleted. Simulating 2000 equal flushes: at most 15 segments at any time and a write
amplification of 5.4 (each document is rewritten about 4.4 times on average). A merge holds the writer lock, so updates
wait for it; searches do not.

**Crawl updates.** `cmd/crawl -update` skips pages whose title and text are unchanged, stores changed pages as new
`docs.dat` records, and `site.Update` indexes just those: one new segment plus tombstones for the replaced versions, one
atomic commit, then tiered merging and a PageRank recomputation over the live pages. Pages a later crawl does not reach
are **not** deleted (absence from a crawl is not evidence a page is gone). The site must be restarted to see an update
(the index is live-updatable; the spelling dictionaries are built at startup).

### Results

Correctness (all in `go test -race ./internal/index`):

- search over N segments = search over one index (bit-identical scores) for Exhaustive, WAND and Block-Max WAND;
  with deletions, = the full index minus deleted documents; after a merge, = a fresh build of the live documents.
- 6 random-operation sequences (add, delete, update, merge) match a plain-map model after every step and after reopen.
- The process is killed at 6 points of a commit and 6 of a merge (child process, `os.Exit` skips all cleanup); the
  reopened index equals exactly the old or the new state, the directory holds no garbage and stays writable.
- Readers run concurrently with commits and merges under `-race`.
- Mutations that break the multi-reader or the commit logic (wrong base offset, ignoring tombstones, overshooting block
  ends, losing deletes, not retiring segments, no duplicate-ID check) are each caught by a test.

Query cost of reading several segments (`results/bench_segments_20261216T130454Z.json`; SciFact train queries,
5,183 docs, WAND k=10, single thread, warm cache, AC power, i5-1135G7, 5 passes, hits identical for every split):

| Segments | p50 | p95 | p99 | Merge into 1 (median of 3) |
|---|---|---|---|---|
| 1 | 488 us | 1.57 ms | 2.49 ms | |
| 2 | 568 us | 1.71 ms | 2.73 ms | 0.14 s |
| 4 | 681 us | 1.90 ms | 2.89 ms | 0.16 s |
| 8 | 908 us | 2.48 ms | 3.92 ms | 0.21 s |
| 16 | 1.28 ms | 3.26 ms | 4.58 ms | 0.49 s |
| 32 | 2.10 ms | 5.02 ms | 7.13 ms | 0.34 s |
| 64 | 3.76 ms | 8.37 ms | 10.99 ms | 0.46 s |
| 8 segments, 20% deleted | 868 us | 2.31 ms | 3.39 ms | |
| ...after merging them | 422 us | 1.36 ms | 2.20 ms | 0.23 s |

Latency grows roughly linearly with the segment count (about +60 us at p50 per extra segment here): every query
touches every segment's dictionary. That is the price of cheap updates and the reason the policy merges. The merge times
are noisy (the 16-segment merge took longer than the 32-segment one); only the order of magnitude should be read from
them. Segments here are 80-5,000 documents, far smaller than a real deployment would flush.

Memory of the build merge (`results/bench_build_20261216T125836Z.json`, same machine): with a 64 KiB budget (991 runs)
the sampled heap growth fell from 72 MiB to 11 MiB after sizing run read buffers from the budget; output hashes are still
identical for every budget. The wall times in that file are about 1.7x slower than the Phase 2 file (analysis alone took
2.1 s instead of 1.2 s), although the machine was on AC at full clock, so **timings are not comparable between the two
runs**; only the memory figure is claimed.

Not done: documents are never deleted by the site unless replaced; merges are not throttled or run in the background;
the tombstone-file name scheme leaves old tombstone files until the next commit removes them (recovery deletes strays).

## Phase 6: shards, coordinator, replicas, cache

```
go run ./cmd/cluster shard -dir data/s0 -addr 127.0.0.1:9000          # one process per shard replica
go run ./cmd/cluster coord -shards "http://127.0.0.1:9000;http://127.0.0.1:9001,http://127.0.0.1:9002" -addr 127.0.0.1:8080
go run ./cmd/cluster load  -coord http://127.0.0.1:8080 -beir data/scifact
curl "http://127.0.0.1:8080/search?q=garbage+collector&k=5"
```

`-shards` lists shards separated by `;` and a shard's replicas by `,`. Shards and coordinator speak HTTP/JSON from the
standard library (no gRPC: it would add a dependency and code generation for no behavioural gain at this size).

**Documents** are routed to a shard by FNV hash of the external ID. Each shard is a live index (Phase 5) with its own
segments, merging and crash safety. A write (`POST /write`: upserts and deletes) goes to every replica of each affected
shard as one atomic commit; an upsert is "delete the old ID + add the new segment" in a single manifest write.

**Scoring is the hard part.** BM25 needs collection statistics; per-shard statistics would score the same document
differently depending on its shard. So a query is two rounds: every shard reports its statistics for the query terms,
the coordinator sums them, and each shard scores its documents *with the global statistics* and returns its top k;
the coordinator merges by (score desc, ID asc). Each document is then scored by exactly the same float operations as on
one index, so the merged answer is **bit-identical** to a single index: tested for 1, 2, 3 and 5 shards, all three
algorithms, with phrase queries, at several k (`go test ./internal/cluster`; `bench cluster` also checks 100 SciFact
queries on 1/2/4/8 shards before timing anything).

**Replicas and failures.** Reads go round-robin over a shard's replicas; a replica that errors or exceeds the per-RPC
timeout is skipped for a few seconds and the next replica is tried (tested: closed server, HTTP 500, 2 s delay with a
150 ms timeout). If a whole shard is unreachable the query fails, or with `-allow-partial` returns the other shards'
results flagged `partial` (tested: no result from the missing shard is invented). A write that fails on one replica
marks that replica *stale*: it is never read again until restart and re-sync. **There is no replication log**, so
re-syncing means copying a healthy replica's directory; this is the main limitation of the replication design.
Replicas apply identical commits in identical order, so their segment layouts and (deleted-document-inclusive)
statistics match.

**Cache.** An LRU with TTL at the coordinator, keyed by (query text, k, algorithm). Entries are tagged with an *epoch*
that advances on every write through the coordinator and whenever any replica reports a different index generation, so
a write invalidates without scanning (`CheckGenerations`, run every 2 s by `cmd/cluster coord`, catches changes made
behind its back: staleness is bounded by that interval plus the TTL). Identical concurrent queries share one execution.
`-max-inflight N` sheds load with HTTP 503 + `Retry-After` instead of queueing without bound (unit-tested; **not** used
in the load test below, which therefore shows what unbounded queueing does).

### Results (`results/bench_cluster_20261216T131520Z.json`, AC power, i5-1135G7)

SciFact (5,183 docs), train queries, k=10, one process, loopback HTTP, one segment per shard, hits identical to a single
index. Sequential = one client; 16 clients = closed loop for 5 s; cached = 4096-entry cache, Zipf(1.1) popular queries.

| Shards | Sequential p50 | p99 | Queries/s (16 clients) | Cached p50 (hit ratio) |
|---|---|---|---|---|
| 1 | 1.09 ms | 3.26 ms | 2,766 | 1 us (0.88) |
| 2 | 1.42 ms | 5.84 ms | 1,334 | 1 us (0.88) |
| 4 | 1.52 ms | 5.10 ms | 858 | 2 us (0.88) |
| 8 | 2.08 ms | 6.35 ms | 496 | 2 us (0.88) |

**More shards is slower here, and I expected that:** the whole index is 3 MB and a query's work on one shard is
microseconds, so each extra shard adds two RPC rounds and goroutines competing for the same 8 threads while saving
nothing. Sharding buys capacity (data larger than one machine, more cores working on one query) that this data set
cannot show. The cache turns repeated queries into microsecond lookups; the 0.88 hit ratio is a property of the Zipf
query mix I chose, not a measured property of real traffic.

## Phase 7: load tests and documentation

`go run ./cmd/loadtest` starts real shard and coordinator processes on loopback, loads SciFact through the
coordinator, and offers load **open-loop**: requests are scheduled at a fixed rate and each latency is measured from the
scheduled time, so queueing delay is counted (a closed-loop client would stop sending exactly when the server struggles
and under-report latency). It stops only the processes it started, by handle. Full tables are in
[BENCHMARKS.md](BENCHMARKS.md) (generated from `results/` by `scripts/gen_benchmarks.py`). Summary
(`results/bench_load_20261216T132124Z.json`; 8 s per step, one run per step, load generator + coordinator + shards on
one laptop):

| Configuration | Sustained without errors | What happened beyond that |
|---|---|---|
| 1 shard, no cache | 1,500 qps offered, p50 4.7 ms, p99 176 ms | still keeping up but queueing builds (p95 29 ms) |
| 4 shards, no cache | 300 qps (p99 10 ms) | at 600 qps offered it achieved 482 with 303 timeouts (10 s) and p95 3.2 s; at 1,000+ qps it collapsed (p50 1.7-2.9 s, thousands of errors/drops) |
| 4 shards, cache on (Zipf mix) | 1,500 qps offered, p50 0.4 ms, p99 112 ms | tail from garbage collection and the generator, not saturation |

The 4-shard collapse is a real finding: with no admission control the coordinator accepts work faster than two RPC
rounds per shard can drain it, queues grow, and latency becomes the timeout. `-max-inflight` exists for that reason but
was not part of this measurement. The tails of the cached run (p99 112 ms at 1,500 qps) show the load generator and the
Go GC on a shared laptop; they should not be read as service latency.

`loadtest/search.k6.js` is a k6 script for the same open-loop pattern (constant-arrival-rate) with `loadtest/queries.txt`.
**It has not been run**: k6 is not installed on the development machine and I did not install software unasked, so no k6
number appears anywhere in this repository.

## Demo: search real programming docs

Crawls only the hosts and path prefixes named below (`-allow` + `-prefix`), obeys robots.txt (all three allow these
paths), waits 1 s between requests to a host, and sends the user agent `AtlasBot/0.1 (learning project)`. The crawl took
about 25 minutes. The resulting index (`data/demo-site`, 41 MB) **is** committed so the hosted demo can be built from the repo alone; the
crawled content belongs to its publishers and stays under their licences (see `NOTICE`). All other `data/` contents stay git-ignored.

```
UA="AtlasBot/0.1 (learning project)"
go run ./cmd/crawl -seed https://docs.python.org/3/ -allow docs.python.org -prefix https://docs.python.org/3/ \
    -out data/demo-site -max-pages 400 -depth 3 -delay 1s -workers 2 -user-agent "$UA"
go run ./cmd/crawl -update -seed https://go.dev/doc/,https://go.dev/blog/ -allow go.dev \
    -prefix https://go.dev/doc/,https://go.dev/blog/ -out data/demo-site -max-pages 300 -depth 2 -delay 1s -workers 2 -user-agent "$UA"
go run ./cmd/crawl -update -seed https://www.postgresql.org/docs/current/ -allow www.postgresql.org \
    -prefix https://www.postgresql.org/docs/current/ -out data/demo-site -max-pages 400 -depth 3 -delay 1s -workers 2 -user-agent "$UA"
go run ./cmd/atlas -site data/demo-site        # http://127.0.0.1:8080/
```

My run: 1,097 pages (399 Python docs, 299 go.dev, 399 PostgreSQL docs), a link graph of tens of thousands of edges, PageRank
converged. The second and third crawls use the Phase 5 incremental path (`-update`: new segment, atomic commit).
Queries worth trying: `garbage collector` (Python `gc`, Go GC guide and blog together), `vacuum autovacuum`,
`"write ahead log"` (phrase), `asyncio event loop`, and the typo `garbage collectr` (did-you-mean). Relevance on this
corpus has not been measured (no judgments exist); only SciFact is evaluated.

### Deploy the demo (Render)

The repo ships a `Dockerfile` (static Go build + the committed index, runs as a non-root user and binds `$PORT`) and a
`render.yaml` Blueprint. On Render: **New > Blueprint**, pick this repo, and apply; it health-checks `/healthz`. Any
Docker host works the same way:

```
docker build -t atlas-demo .
docker run --rm -p 8080:8080 atlas-demo      # http://127.0.0.1:8080/
```

The server is read-only and has no authentication, which is fine for a public demo of public docs; it sets a strict
CSP and request timeouts. On Render's free plan the service sleeps when idle, so the first request after a pause is slow.
To refresh the index, re-run the crawl commands above and commit `data/demo-site`.


## License and data

Code: MIT (see `LICENSE`). The committed demo index is third-party documentation under its publishers' licences, listed in `NOTICE`. The SciFact dataset (BEIR) is downloaded by `cmd/fetchdata` and is **not** part of this
repository; it is covered by its own terms, which you should read before reuse. `testdata/` holds a small hand-made fixture.
