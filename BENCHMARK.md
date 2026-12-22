# Benchmark: gitproto versus `git upload-pack`

`BenchmarkFetchClone` (bench_test.go) serves one full-clone `fetch` request
(`want <HEAD>`, `ofs-delta`, `done`) through `Server.ServeRequest` with
`PackThreads: 1`, and through `git -c pack.threads=1 upload-pack
--stateless-rpc` with `GIT_PROTOCOL=version=2`. The two sides alternate inside
each iteration, each with its own timer, so load drift hits both. Output goes
to a counting discard writer; the byte counts are reported to show both sides
sent a pack of the same size. Allocations are the Go heap allocations of the
benchmark process around each side (`runtime.MemStats.Mallocs`): for git's
side that is only the harness's `os/exec` driver, since git is a C process.

```
GITPROTO_BENCH_REPO=/path/to/repo gotest -run '^$' -bench FetchClone -benchtime 20x .
```

`BenchmarkRefs` and `BenchmarkWritePack` time the two halves of a fetch alone.

## Profile (2026-11-25)

The Go process is on-CPU for about 2% of the wall time of `Refs`; everything
else is waiting for child processes. The extra time over upload-pack was the
five serial `git` spawns of `Refs` (`for-each-ref`, `cat-file`,
`symbolic-ref`, `rev-parse HEAD`, `rev-parse HEAD^{}`), each about 10 ms,
which upload-pack does in process.

## Result (2026-11-25 16:36, Apple M4 Max, git on PATH, one pack thread)

Repository: an 8.4 MB-pack clone of go-fleettools/fleettools (about 170 tags).
Load at the run: 1-min 7.97, 5-min 7.89 (under the limit of 8; borderline).
20 iterations, interleaved.

| Version of the Refs path                       | gitproto ns/op | git ns/op   | ratio | gitproto allocs/op | git allocs/op |
|------------------------------------------------|---------------:|------------:|------:|-------------------:|--------------:|
| one `rev-parse` per tag (load ~9, indicative)  |    376 896 842 | 149 864 592 | 2.52  | not measured       | not measured  |
| one `cat-file` for all tags (load ~9, indic.)  |    205 841 021 | 152 475 398 | 1.35  | not measured       | not measured  |
| concurrent `for-each-ref` + `symbolic-ref`, no `cat-file` unless tag-of-tag, HEAD from the listing | 157 305 915 | 146 493 033 | 1.074 | 1486 | 45 |
| `Refs` read in Go from the files backend (17:36, load 4.24 / 4.77, 3 runs of 20) | 153 311 827 / 150 864 948 / 152 758 890 | 146 064 327 / 144 926 225 / 146 695 665 | 1.050 / 1.041 / 1.041 | 2033 / 2031 / 2030 | 45 |

Pack sizes: gitproto 8 419 937 bytes, git 8 427 705 / 8 427 740 bytes.

The last row was taken at a load of 4.2 (under the limit of 8) and replaces
the 1.074 row as the reference; the rows above it were taken at load 8 to 9.
`Refs` now reads HEAD, `refs/` and `packed-refs` itself for a plain `files`
repository, and spawns `git` only for a loose ref outside `refs/heads/` (to
peel it) or for a layout it does not read (reftable, detached HEAD, linked
worktree, an include in the config, a dangling symref). The extra allocations
per request are the parse of about 170 refs in Go; the `git` column counts only
the `os/exec` driver.

## Where the last 4% went (2026-11-25, load < 8, 20 interleaved rounds)

`TestPhases` (phase_test.go, `GITPROTO_BENCH_REPO`) times each step of one
full clone, rotating the start order. Medians:

| Step                              | median ms | min ms |
|-----------------------------------|----------:|-------:|
| `Refs`                            |     13.35 |  12.60 |
| `WritePack`                       |    140.09 | 136.99 |
| `ServeRequest`                    |    154.44 | 148.16 |
| direct `pack-objects`, our args   |    140.27 | 137.91 |
| `git upload-pack`                 |    146.20 | 143.02 |

`WritePack` equals the direct `pack-objects` run, so the child, the pipe copy
and the sideband framing cost nothing measurable (the pack bytes are the same
size; a lean environment without global config changed nothing). `ServeRequest`
is `Refs` + `WritePack`: the whole gap was `Refs`. The benchmark repository has
loose refs outside `refs/heads/` (a tag, `refs/remotes/origin/*`), so the
native reader spawned one `cat-file --batch-check` (about 13 ms) to peel them,
and validating wants used that full peel. `git upload-pack` itself costs about
6 ms over its `pack-objects` child.

Fix: want validation asks `RefsUnpeeled` first, and only a want that matches
no ref object falls back to the peeled `Refs`. The accepted set is unchanged.

## After the fix (2026-11-26 08:44 CET, commit e789b10, PR #4 head)

Apple M4 Max, darwin/arm64, load 1-min 5.46 / 5-min 5.41 (under the limit of
8). Command: `GITPROTO_BENCH_REPO=<go-fleettools/fleettools clone> gotest -run
'^$' -bench FetchClone -benchmem -benchtime 20x -count 3 .`

| Run | gitproto ms/op | git ms/op | ratio  | gitproto allocs/op |
|-----|---------------:|----------:|-------:|-------------------:|
| 1   |         144.62 |    148.11 | 0.9765 | 2037               |
| 2   |         144.11 |    149.37 | 0.9647 | 2036               |
| 3   |         143.05 |    147.71 | 0.9685 | 2036               |

Pack bytes per clone: gitproto 8 419 937, git 8 427 675.

gitproto is now 2.3-3.5 % faster than `git upload-pack` on this repository.
The remaining allocations, about 2036 per request, are the next target.

## Allocations (2026-11-26, commit f215cbc then this change)

`go test -memprofile -memprofilerate 1` on `BenchmarkFetchClone` (20x) at
f215cbc, `alloc_objects`: `parsePackedRefs` 38 % flat, `strings.genSplit` (the
`strings.Split` in `validRefName`, one per ref) 20 %, `pktline.Writer.Sideband`
11 % of the objects and 93 % of the bytes (a fresh frame for each of about 270
packets, 8.4 MB per request), the rest `os` calls of the loose-ref walk.

Fixes: `Writer` reuses one frame buffer (`io.Writer` forbids retaining the
slice); `parsePackedRefs` converts the file to one string once, sizes its map
and keeps the records in one slice; `validRefName` walks the components with
`strings.Cut`. Tests: `TestWriterAllocs` (0 allocs per packet),
`TestRefParsingAllocs` (bounded independently of the ref count).

| Version | allocs/op | B/op        | gitproto ms/op | git ms/op | ratio |
|---------|----------:|------------:|---------------:|----------:|------:|
| f215cbc, 1-min load 6.51 / 5-min 5.65 | 2203 | 10 094 524 | 149.61 | 146.67 | 1.020 |
| this change, 1-min load 7.72 / 5-min 6.40 | 620 | 603 498 | 140.73 | 143.47 | 0.981 |

Both runs: 20 iterations, one run each, profile on (`-memprofilerate 1`
inflates times and the allocation counts include the profiler-visible
objects). The allocation counts are exact; the times are not an
interleaved comparison and are given only for context. 1-min load of the
second run was 7.72 and the times are not a result. The remaining 620 allocs
are `os` calls of the loose-ref walk (file open/stat/readdir) and the child
process.

## Repacked reference repository (2026-11-27, commit 4952844)

Taken 09:39-09:41 CET by the coordinator, Apple M4 Max, load 1-min 5.4-6.6 /
5-min 4.1-4.5 (under the limit of 8). Command: `GITPROTO_BENCH_REPO=<clone>
gotest -run '^$' -bench FetchClone -benchmem -benchtime 20x -count 6 .`

Input: `go-fleettools/fleettools`, which had been repacked since 2026-11-26: 5312
objects in 2 packs, 16.9 MB, 0 loose objects. It is not the repository of the
earlier tables in this file, whose numbers therefore do not compare with these.

| Run | gitproto ms/op | git upload-pack ms/op | ratio |
|-----|---------------:|----------------------:|------:|
| 1   |          85.00 |                 88.70 | 0.958 |
| 2   |          84.52 |                 88.70 | 0.953 |
| 3   |          86.77 |                 91.40 | 0.949 |
| 4   |          89.43 |                 93.89 | 0.953 |
| 5   |          88.74 |                 93.27 | 0.951 |
| 6   |          89.31 |                 96.31 | 0.927 |

gitproto 272-285 allocs/op and about 631 KB/op. Pack bytes per clone: gitproto
8 418 351, git 8 425 958. gitproto is 4-7 % faster than `git upload-pack` in
every run (the benchmark interleaves the two).

## `packfile.Index` against `git index-pack` (2026-11-28, commit of this file's PR)

Host `fractal` (linux/amd64), git 2.43.0, one core (`GOMAXPROCS=1`, `taskset -c
13`, `pack.threads=1`), 1-min load 1.3-1.4 (the harness refuses a round above
`GITPROTO_BENCH_MAXLOAD`, here 2). The test binary was cross-compiled and
copied; both binaries were deleted afterwards. Command:
`GITPROTO_BENCH=1 GITPROTO_BENCH_MAXLOAD=2 ./packfile.test -test.run TestBenchAgainstGit`.
Each round times `Index` and `git index-pack --stdin --strict --fix-thin` on the
same pack in alternating order (ABBA); 14 rounds, median reported, 0 skipped.
Input: 200 commits of a generated repository, packed by `git pack-objects`.

| Pack | Size | Index | git index-pack | ratio |
|---|---:|---:|---:|---:|
| 200 commits, deltas (window 50) | 67 442 B | 8.50 ms | 15.74 ms | 0.54 |
| 200 commits, no deltas (`--window=0`) | 566 128 B | 10.43 ms | 19.83 ms | 0.53 |

Two runs; the other gave 8.59 / 15.41 ms (0.56) and 10.35 / 18.70 ms (0.55).
Control: the same implementation in both slots (A/A) differs by 1 % without
deltas (10.35 / 10.24 ms) and by 17 % with them (10.30 / 8.55 ms, a noisy pair),
so the second table row's ratio is good to about that much, still below 1.

History: before the pack file was written in 256 KiB steps instead of one
write per entry, the same measurement gave 1.39 (no deltas) and 1.58 (deltas),
`Index` slower than git; 70 % of its time was in `write(2)`. That defect is
fixed by the step buffering and not present in these numbers.

### Re-measured with SHA-1DC (2026-11-29)

`Index` now hashes every object with SHA-1DC (`github.com/pjbgf/sha1cd`, the
collision detection git itself is built with), which costs more than
`crypto/sha1`. Same host, same harness and command (1-min load 1.06, one core,
14 rounds, 0 skipped), binary cross-compiled and deleted afterwards:

| Pack | Size | Index | git index-pack | ratio |
|---|---:|---:|---:|---:|
| 200 commits, deltas (window 50) | 67 442 B | 10.68 ms | 16.15 ms | 0.66 |
| 200 commits, no deltas (`--window=0`) | 566 128 B | 12.71 ms | 27.33 ms | 0.47 |

One run. A/A control (the same implementation in both slots): 10.14 / 10.73 ms
on the pack with deltas, 12.46 / 12.82 ms without, i.e. 6 % and 3 %. `Index` is
about 25 % slower than before the collision detection (8.50 and 10.43 ms) and
still faster than git on both packs. The unchanged claim: "not slower than git
on 70 KB to 570 KB packs".

Small packs only: no pack of tens of MB was measured, so the claim is "not
slower on 70 KB to 570 KB packs".

The README quotes the range of the SHA-1DC runs, 0.47 to 0.66 (the first runs,
without SHA-1DC, gave 0.53 to 0.56 and are history).

## `CheckConnectivity` against `git rev-list --objects <tip> --not --all`

Harness: `GITPROTO_BENCH=1 go test -run TestBenchConnectivityAgainstGit -v
./packfile`, one core (`GOMAXPROCS=1`), 14 ABBA rounds, A/A control, the load
guard of the other table. Both sides hold the same pack already indexed; only the
connectivity step is timed. git's figure includes starting the process, which
git pays at this point of a push too.

2026-12-01: not measured. The 1-min load of the host was 12.4 when the harness
was written (limit 8), so the run is deferred, not skipped silently; the
numbers go here when it is run.

## `odb` read of every object against `git cat-file --batch-all-objects --batch`

Harness: `GITPROTO_BENCH_REPO=<clone of go-fleettools/fleettools> go test -run
'^$' -bench ReadAll -benchtime 20x -count 3 ./odb/` (`odb/bench_test.go`), one
core, every object of the 8.4 MB-pack reference repository read once per
iteration; the git side is one `cat-file --batch` process fed the same ids.

2026-12-03: not measured. The 1-min load of the host was 34 to 43 when the
harness was written (limit 8), so the run is deferred, not skipped silently;
the numbers go here when it is run. If odb is slower than git, that is an open
defect.

## Native pack writer versus `git pack-objects` (2026-12-22)

`GitRepo.WritePack` writes the pack with `internal/packwrite` first and falls
back to `git pack-objects` before the first byte when the native path declines
(refusal or plan bound, store not readable, `NoNativePack` or `NoNativeObjects`,
alternates, grafts, shallow, promisor, or a reuse ratio under 0.5 with a git
binary configured). `PackThreads` only feeds git.

`TestBenchNativePackAgainstGit` (`GITPROTO_BENCH=1 GITPROTO_BENCH_REPO=<bare repo>`)
runs 7 ABBA rounds (native, git, git, native) on one core against
`git pack-objects --revs --stdout --quiet --threads=1 --delta-base-offset`; the
two native slots are an A/A control. It defers when the 1-minute load exceeds
`GITPROTO_BENCH_MAXLOAD` (default 8), waiting up to `GITPROTO_BENCH_WAIT` seconds.

Repository: a bare, fully repacked clone, 8672 packed objects, one 11.7 MB pack,
1126 commits. The request is every ref tip, as a clone asks. macOS, 1-minute load
about 4.5 (limit 8), 7 rounds, 0 skipped.

Before the work of this PR (request for HEAD only, as the first measurement had it):

| Writer                  | median ms | pack bytes |
|-------------------------|----------:|-----------:|
| native `WritePack`      |    295.4  | 10,337,889 |
| `git pack-objects`      |    102.8  |  8,600,526 |

The size gap had one cause. A request for HEAD alone makes the native writer
materialise 225 deltas whose base only another branch reaches (plan: 3110 reused,
1542 of them deltas, 225 materialised, 5.9 MB of materialised content), and it has
no delta search, so those are stored whole. Asked for every ref, the plan reuses
8672 of 8672 entries (5188 deltas) and materialises none. The limitation stays for
single-branch requests, and is the reason a reuse ratio under 0.5 falls back to git.

After (every ref):

| Step                                                              | native ms | git ms | ratio |
|-------------------------------------------------------------------|----------:|-------:|------:|
| reuse in one read, one deflater reset                             |     386.7 |   31.4 | 12.32 |
| + pack directory looked at once per 50 ms (opt-in)                |     253.3 |   32.2 |  7.86 |
| + 32 KiB block read cache (`Limits.ReadCache`)                    |     234.7 |   33.0 |  7.11 |
| + no inflate of reused entries (`SkipStreamCheck`, CRC32 kept)    |     109.7 |   32.6 |  3.37 |
| + delta-base cache (32 MiB), exact head-of-chain lookups          |      53.0 |   34.6 |  1.53 |

The fixture repository carries a reachability bitmap (`pack-*.bitmap`), so a plain
`git pack-objects --revs` answers from the bitmap WITHOUT walking the graph, while
the native writer walks. The bench therefore times two references in the same ABBA
rounds (native, git walk, git bitmap, git bitmap, git walk, native): git with
`-c pack.useBitmaps=false` (walk against walk, the comparison that decides) and git
with the bitmap (the gap there belongs to a bitmap reader, a follow-up).

Last build (head with the lending read path, the allocation-free tree walk and
the plan tables sized from the pack's object count; load about 4, 7 rounds, 0
skipped, A/A 46.0 and 45.4 ms):

| Reference                                   | native ms | git ms | ratio |
|---------------------------------------------|----------:|-------:|------:|
| git, walk (`pack.useBitmaps=false`)         |      45.5 |   36.8 |  1.24 |
| git, bitmap (as the fixture is)             |      45.5 |   30.2 |  1.50 |

Pack bytes: native 11,764,202; git walk 11,761,612; git bitmap 11,762,000.
`BenchmarkWritePack/native` (one core): 88.9 ms/op, 18,115,889 B/op, 58,666
allocs/op. Before the table sizing the walk-against-walk ratio was 1.27 (native 47.1
ms, git walk 37.2 ms), and before the lending read path and the tree walk the
bitmap ratio was 1.68 (native 53.4 ms, git 31.8 ms). At that head the native
writer was SLOWER than `git pack-objects --threads=1` in both columns.

Commit-graph (`internal/commitgraph`): the planner reads a commit's tree,
parents and time from `objects/info/commit-graph` (single file or split chain)
and inflates trees only. The fixture holds 224 loose objects (3552 KiB) beside
its 8672 packed ones and a split chain of 3 graph files. First, what the graph is
worth to git itself (`-c core.commitGraph=false`, load about 7.5-8, 7 rounds):
git walk 48.5 ms without it against 42.7 ms with it. With the reader (load about
8, two runs, A/A 32.1/32.1 and 31.7/31.8 ms, 0 skipped):

| Reference                                   | native ms | git ms | ratio |
|---------------------------------------------|----------:|-------:|------:|
| git, walk (`pack.useBitmaps=false`), run 1  |      32.1 |   40.1 |  0.80 |
| git, walk, run 2                            |      31.8 |   40.9 |  0.78 |
| git, bitmap (as the fixture is), run 1      |      32.1 |   32.5 |  0.99 |
| git, bitmap, run 2                          |      31.8 |   32.2 |  0.99 |

Pack bytes: native 11,764,202; git walk 11,761,612; git bitmap 11,762,000 (the
pack is byte-identical with and without the graph). `BenchmarkWritePack/native`
(`-test.cpu 1`, 150 iterations): 31.0 ms/op, 10,225,394 B/op, 118,795 allocs/op,
against 48.9 ms, 13,882,578 B/op and 139,932 allocs/op before. CPU profile, flat:
`syscall.rawsyscalln` 21.1 percent, `runtime.madvise` 10.4, `compress/flate`
`huffSym` 6.6; `builder.add` is 34.6 percent cumulative. These ratios were taken
at a load near 8, for git and native alike, in interleaved rounds. Re-run at
the head that hardens the graph reader (local machine, load 4.9-5.1, one core, 7
ABBA rounds, 0 skipped, A/A 36.6/37.1 ms):

| Reference                                   | native ms | git ms | ratio |
|---------------------------------------------|----------:|-------:|------:|
| git, walk (`pack.useBitmaps=false`)         |      37.0 |   36.5 |  1.01 |
| git, bitmap (as the fixture is)             |      37.0 |   29.9 |  1.24 |

The walk ratio is inside the A/A spread (1.01), so native is level with git
walking, not faster; the 0.78-0.80 above does not reproduce at this load.
Against a bitmap, native is 1.24 times slower. `GitRepo.NoCommitGraph` turns the graph off; the
graph is ignored with a replace ref, and anything inconsistent in it (checked
whole, checksum included, at load) is dropped for reading the commits.

CPU profile before the table sizing (740 ms of samples): `NewPlan` 82 percent;
`mallocgc` 66 percent, 40 percent of all samples in `runtime.memclrNoHeapPointers`
(fresh heap pages: with `GOGC=400` native took 47.1 ms against git 30.5 ms);
`walkTree` 43 percent (`ReadLent` 38, `EachTreeLink` 26); `builder.add` 32;
`baseFromCache` and `inflateAt` 24. The buffers `readExact` allocates are the
objects the delta cache then keeps and lends, so they cannot be pooled without
tracking their lifetime; that is not done. `NoNativePack` keeps git as the writer.

`SkipStreamCheck` is now the default of the native path: a reused entry is no
longer inflated to prove its zlib stream, which is git's own behaviour when it
reuses an entry. Its CRC32 is still checked against the idx. Inflating it cost 48
percent of the time. `Limits.ReadCache` and the pack-directory recheck are opt-in
for one store or one call because they weaken "a pack that shrinks under an open
store is noticed at once", which the default keeps.
