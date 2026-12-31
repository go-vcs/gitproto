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

## `CheckReachable` against git 2.98's `transfer.connectivityCheck`

Harness: `GITPROTO_BENCH=1 GITPROTO_GIT298=<git 2.98> go test -run
TestBenchReachableAgainstGit -v ./packfile`, one core (`GOMAXPROCS=1`), a
history of 3000 commits over 2000 files, pushes of 1, 10 and 100 commits,
medians of 14 ABBA rounds. Measured 2026-12-26 at commit `63aa244` with
`offload bench` on one 32-core Linux host (1-min load 4.47), git 2.98.0 built
from source. One run, no A/A control.

| push | 1 commit | 10 | 100 |
|---|---:|---:|---:|
| `CheckConnectivity` (links only, the check before this one) | 21 µs | 117 µs | 858 µs |
| `CheckReachable` full | 0.56 ms | 1.28 ms | 7.86 ms |
| `CheckReachable` incremental | 0.19 ms | 1.08 ms | 8.76 ms |
| `git rev-list` full | 2.71 ms | 3.57 ms | 9.03 ms |
| `git rev-list` incremental | 1.72 ms | 2.65 ms | 10.42 ms |
| `git rev-list` auto | 1.89 ms | 3.12 ms | 12.34 ms |
| `Index` + `CheckReachable` full | 79 ms | 175 ms | 276 ms |
| `Index` + `CheckReachable` incremental | 65 ms | 130 ms | 318 ms |
| `git receive-pack` full | 7.4 ms | 16.5 ms | 236 ms |
| `git receive-pack` incremental | 6.3 ms | 15.6 ms | 156 ms |
| `git receive-pack` auto | 6.1 ms | 15.5 ms | 204 ms |

| allocations / bytes | 1 commit | 10 | 100 |
|---|---:|---:|---:|
| `CheckConnectivity` | 14 / 5968 | 18 / 24464 | 34 / 196768 |
| `CheckReachable` full | 230 / 268096 | 903 / 407685 | 7473 / 1746754 |
| `CheckReachable` incremental | 221 / 95048 | 983 / 349789 | 7977 / 2279864 |

What this does and does not show:

- `CheckReachable` costs more than `CheckConnectivity`: it is an added
  guarantee (no hole under an object no ref reaches), not a speed-up.
- The check alone is not comparable one to one: the `gitproto` store is in
  memory, which favours it, and git's figures include starting the process.
- Incremental is slower than full at 100 commits, as with `git rev-list` here.
- **End to end, `Index` plus the check is slower than `git receive-pack`** (up
  to 10 times), but at 1 and 10 commits the two do not do the same work: `Index`
  syncs a pack and its idx to disk, and git, under `receive.unpackLimit` (100
  objects), writes loose objects, which it does not sync by default. The next
  section separates the syncs from the rest.
- git's allocations are not measured.

### Where the time of `Index` goes

Harness: `GITPROTO_BENCH=1 GITPROTO_GIT298=<git 2.98> go test -run
TestBenchIndexPhases -v ./packfile`, one core (`GOMAXPROCS=1`), the same pushes
(4, 40 and 400 objects), medians of 14 interleaved rounds, each subject there
twice (A / B). Measured 2026-12-27 at `v0.15.0` with `offload bench` on a shared
32-core Linux host (1-min load 6.01 at the start). `Index` alone, without the
connectivity check. git's figure includes starting the process and its own check
(`incremental`).

| push | 1 commit | 10 | 100 |
|---|---:|---:|---:|
| `Index` | 165 / 78 ms | 289 / 216 ms | 1362 / 752 ms |
| of which in `Sync` | 165 / 78 ms | 288 / 215 ms | 1355 / 744 ms |
| `Index`, garbage collected before the clock | 98 / 389 ms | 421 / 265 ms | 1368 / 2199 ms |
| `Index` without `Sync` (measurement only) | 0.22 / 0.26 ms | 0.85 / 0.88 ms | 7.60 / 7.38 ms |
| `git receive-pack`, forced to loose objects (not synced) | 6.85 / 6.56 ms | 17.0 / 17.1 ms | 100 / 103 ms |
| `git receive-pack`, forced to a pack (synced) | 323 / 709 ms | 2195 / 1206 ms | 2090 / 1615 ms |

- About 99 % of `Index` is the two syncs. The garbage collector is not the cause:
  no collection ran during the 1 and 10 commit pushes.
- Two copies of the same subject differ by up to 4 times when they sync: that is
  the disk of a shared host. The rows that sync do not rank `Index` and git.
- The rows that do not sync repeat within 20 %. There `Index` takes 13 to 32
  times less than git, but the two do not do the same work: git's figure also
  holds the process start, the check, compressing and creating the loose files,
  reading bases from disk (`Index` has them in memory) and the ref update.
- The row without `Sync` also has its garbage collected before the clock.
- `Index` keeps its syncs: both files are synced before it returns, so before a
  caller moves a ref to them.

## `odb` read of every object against `git cat-file --batch-all-objects --batch`

Harness: `GITPROTO_BENCH_REPO=<clone of go-fleettools/fleettools> go test -run
'^$' -bench ReadAll -benchtime 20x -count 3 ./odb/` (`odb/bench_test.go`), one
core, every object of the 8.4 MB-pack reference repository read once per
iteration; the git side is one `cat-file --batch` process that lists the same
objects itself. Not measured on that repository yet.

### Deep delta chains, and the delta base cache (2026-12-31)

`go test -run '^$' -bench 'ReadDeepChains|BaseCacheRetire' -benchtime 4x -count 6
./odb/`, one core of an AMD EPYC 7702 (linux/amd64). The benchmark makes its repository: 1000
revisions of one 64 KiB file, 3000 objects, repacked with `--window=2` and one
pack thread so that the chains reach the stated depth. The sides take turns in
every iteration, and each Go pass opens a new store, so its cache starts empty
as git's does. Ranges over the six runs, in ms for one pass over all objects:

| deepest chain | odb, no cache | odb | odb, `TrustPackIndex` | git | odb / git |
|---|---|---|---|---|---|
| 50  | 1380-1393 | 124-127 | 72-83 | 89-90 | 1.38-1.41 |
| 250 | 2698-2717 | 118-121 | 77-82 | 97-99 | 1.20-1.24 |

- The cache makes the pass about 11 times faster at depth 50 and 22 to 23 times
  at 250.
- The spread between sessions is wider than these ranges. Another session that day,
  on an earlier commit of the same change, gave 132-159 ms (1.28 to 1.55 times git)
  at depth 50 and 146-149 ms (1.31 to 1.39 times git) at depth 250. A third, run
  with `-count 2` by the reviewer of the change, gave 1.53 to 1.68 times git at
  depth 50 and 1.12 to 1.16 at depth 250. The cause is not known.
- A read stops at the first base the cache holds, so with the cache the pass takes
  no longer at depth 250 than at 50.
- odb is still slower than git, which is an open defect. The check that each
  object hashes to its id takes about 41 to 51 ms (depth 50) and 37 to 42 ms
  (depth 250). With `TrustPackIndex`, which turns it off, odb takes less time than
  git.
- When packs are deleted, one pass over the cache drops all their bases. With
  100000 cached bases that takes 1 to 4 ms, whether 1, 100 or 1000 packs go
  (`BenchmarkBaseCacheRetire`). The time grows with the number of bases the
  deleted packs own.
- The reviewer of the change timed a synthetic worst case once, on another machine
  (a Mac, load not recorded): 370000 tiny bases, all owned by one of 1000 deleted
  packs. The whole lookup miss that followed took 58 ms. Do not compare it with the
  1 to 4 ms above, which time only the pass over the cache, on the EPYC.
