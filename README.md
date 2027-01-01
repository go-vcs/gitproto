# gitproto

<img src="https://raw.githubusercontent.com/go-vcs/brand/main/avatar/go-vcs-gitproto.png" width="96" alt="go-vcs gitproto" align="right">

[![Go Reference](https://pkg.go.dev/badge/github.com/go-vcs/gitproto.svg)](https://pkg.go.dev/github.com/go-vcs/gitproto)
[![License](https://img.shields.io/badge/license-BSD--3--Clause-blue.svg)](LICENSE)
[![CI](https://github.com/go-vcs/gitproto/actions/workflows/ci.yml/badge.svg)](https://github.com/go-vcs/gitproto/actions/workflows/ci.yml)
[![Landing](https://img.shields.io/badge/landing-go--vcs.github.io-0079A8.svg)](https://go-vcs.github.io) [![Docs](https://img.shields.io/badge/docs-go--vcs.github.io%2Fdocs-0079A8.svg)](https://go-vcs.github.io/docs/main/)

Git wire protocol v2 (fetch side) as a Go library, with no knowledge of any
forge: it takes an `io.Reader`, an `io.Writer` and a `Repository`, so a forge
can mount it on SSH and on smart HTTP. Part of [go-vcs](https://github.com/go-vcs),
a light, secure Git forge.

Status: **v0.2.0** adds the `receivepack` package, the request side of a push:
it parses the receive-pack command list and push options, checks ref names
(`CheckRefName`), finds refs that a case-folding file system would store as one
file (`FoldKey`, `Request.FoldCollision`) and writes the status report (see
[Push](#push-receive-pack-request-side-receivepack)). The fetch side, released
as v0.1.0, serves `ls-refs` and `fetch` from an on-disk repository; there is
no shallow and no filters. A full clone takes 0.93 to 0.96 of the time of
`git upload-pack` (six interleaved runs on one reference repository, v0.1.0,
see [BENCHMARK.md](BENCHMARK.md)). You can try `receivepack` in the
[browser playground](https://go-vcs.github.io/playground/). The pack side of
a push (the `packfile` indexer and the connectivity check) is not yet released.

## Use

```go
srv := &gitproto.Server{Repo: &gitproto.GitRepo{Dir: "/srv/git/x.git"}}

// Stateful transports (ssh, stdio, git://): advertise, then loop.
err := srv.Serve(ctx, conn, conn)

// Smart HTTP: GET info/refs -> Advertise; POST git-upload-pack -> ServeRequest.
err := srv.Advertise(w)
err := srv.ServeRequest(ctx, r, w) // io.EOF = empty request
```

A refused request is answered with an `ERR <reason>` pkt-line and returned as
`*gitproto.ProtocolError`; repository failures are answered with the generic
`ERR internal error` (paths and git's stderr never reach the client) and
returned to the caller as is.

`cmd/gitproto-upload-pack` serves `git-upload-pack` over stdio (cobra), so the
real git client can drive it:

```
git -c protocol.version=2 clone --upload-pack=gitproto-upload-pack file:///srv/git/x.git
```

It requires `GIT_PROTOCOL=version=2` and refuses protocol 0 and 1.
`--advertise-refs` and `--stateless-rpc` give the smart-HTTP halves.

## Object storage: delegated to `git`, behind one interface

`Repository` is the narrow seam (`Refs`, `CommonCommits`, `WritePack`).
Milestone 1 implements it with the `git` binary (`GitRepo`): refs are read
directly from a "files" repository and through `for-each-ref`,
`symbolic-ref`, `rev-parse` otherwise; tags are peeled and commits are
checked by reading the object store through `odb` (no `cat-file` process when
the native read answers; git decides when `odb` refuses, e.g. alternates;
`GitRepo.NoNativeObjects` turns it off). The object store is opened once per `GitRepo` and shared by its
calls and goroutines (the pack indexes are read once, and rescanned when a
lookup misses, as git's `reprepare_packed_git` does, so a pack a push adds is
seen); call `GitRepo.Close` to release it. `GitRepo.GitTimeout` bounds these
native reads as it bounds the git processes (see the
bibliography). The open of the store has the same bound, counted apart: when it
takes longer, `git` answers that call and those of the next ten minutes, then
the open is tried again. A call that finds another one opening the store waits
at most that long too, then asks `git`; every wait also ends with the caller's
context. A caller whose own deadline is shorter than the open gets that deadline
as its error, and the next call opens the store again. When the native read answers, `Refs` (with loose tags to peel) and
`CommonCommits` start no process (one `cat-file` each before); on a 30 000-object
pack the first call allocates about 865 632 B (the idx load), later calls about
4 792 B. Time against git is not measured yet (#57). `git` still answers for:
reftable (`for-each-ref`, `symbolic-ref`), alternates or anything else `odb`
refuses, a tag over 1 MiB, a corrupt object, a tag
chain deeper than 64, and a tag git would refuse (one `cat-file` for the refs
concerned). A SHA-256 repository is not supported, even with `git` present,
because object ids are 40 hex digits here: from v0.16.0 `Refs`, `CommonCommits`
and `WritePack` refuse it with `ErrConfigRefused`. Before, `CommonCommits`
found nothing in common, without an error.
Packs come from `pack-objects --revs --stdout`. Every command line is fixed in
`gitrepo.go`; no wire input reaches argv (object ids are validated as 40
lowercase hex digits and written to stdin), no shell is involved, and git runs
with a minimal environment (`GIT_DIR`, no user or system config, no replace
objects). A pure-Go object store is a later decision, to be taken from
measurements; it only has to implement `Repository`.

## Security: a repository names no program to run

A repository's configuration and files can name programs that `git` runs:
`core.fsmonitor`, hooks, filters, diff and merge drivers, credential helpers,
aliases and more ([git-config](https://git-scm.com/docs/git-config),
[githooks](https://git-scm.com/docs/githooks)). gitproto runs `git` itself (see
above), and is tested to run nothing the repository names. The tests
(`noexec_unix_test.go`) plant a marker program, hand the hostile repository to
gitproto and assert the marker was never written. gitproto serves it, except
with `include.path` and `includeIf`, where it refuses to start `git`
(`ErrConfigRefused`). For each case below real `git` then runs the marker, as
the positive control:

- `core.fsmonitor`, `core.hooksPath`, `.git/hooks`, `hook.<name>.command`
  (control needs git 2.54);
- filters (`filter.<d>.clean`, `.smudge`, `.process`), also through `attr.tree`;
- `diff.external`, `diff.<d>.textconv` and `.command`, `difftool.<t>.cmd`,
  `interactive.diffFilter`, `mergetool.<t>.cmd`, `merge.<d>.driver`;
- `trailer.<a>.command` and `.cmd`, `tar.<format>.command`,
  `gc.recentObjectsHook`;
- `credential.helper`, `core.askPass`, `core.sshCommand`, `core.gitProxy`,
  `core.editor`, `sequence.editor`, `core.pager`;
- `gpg.program`, `gpg.openpgp.program`, `gpg.x509.program`, `gpg.ssh.program`,
  `gpg.ssh.defaultKeyCommand`;
- `uploadpack.packObjectsHook` (git reads it from protected configuration only,
  so the control sets it in the global file);
- `remote.<n>.uploadpack` and `.receivepack`, `ext::` URLs,
  `core.alternateRefsCommand`, `submodule.<n>.update` (the configuration value;
  the `.gitmodules` one has no control), `alias`, `include.path`, `includeIf`.

Not tested, because no control runs them unattended: `pager.<command>`,
`browser.<tool>.cmd`, `man.<tool>.cmd`, the `*.path` keys of `mergetool`,
`difftool`, `man` and `browser`, `guitool.<name>.cmd`, `sendemail.*`,
`imap.tunnel` and the `receive-report` hook.

`noexec_static_test.go` reads this module's non-test source, except `testdata`
and `internal/ci`, under every build tag. It pins the files importing `os/exec`,
the one `exec.CommandContext` call, every git subcommand passed to it, and every
symbol taken from `syscall` and `golang.org/x/sys`; `os.StartProcess`, cgo,
`plugin` and assembly files are refused. It does not see processes started by a
dependency or another standard package, by `go:linkname` or through reflection.
The attack tests are Unix only; this is what the tests cover, not a sandbox.

Discovery follows a `.git` file and `commondir` as `git` does, which can lead to
another repository. A caller serving untrusted directories sets
`repo.Options.Confine`.

## What is supported, what is refused

Supported: capability advertisement (`version 2`, `agent`, `ls-refs=unborn`,
`fetch`, `object-format=sha1`); `ls-refs` with `peel`, `symrefs`, `ref-prefix`,
`unborn`; `fetch` with `want`, `have`, `done`, `thin-pack`, `no-progress`,
`include-tag`, `ofs-delta`, acknowledgments (`ACK`/`NAK`/`ready`) and the
side-band-64k packfile section.

Refused explicitly, each with a test (`server_test.go`, `TestRefusals`,
`TestLimits`, `pktline_test.go`):

- pkt-lines: length not four lowercase hex digits, `0003`, longer than 65520
  bytes (refused after the 4 header bytes, before any payload is read),
  truncated packets, NUL in a request line;
- request shape: no `command=`, invalid command or capability names, delim or
  response-end packets where they do not belong, a second delim, truncation;
- capabilities not advertised: `server-option`, unknown keys, any
  `object-format` but `sha1`, empty / non-printable / duplicated `agent`;
- commands not advertised: `object-info`, `bundle-uri`, anything else;
- `ls-refs` arguments the spec does not define;
- `fetch` features not advertised, by name: `shallow`, `deepen`,
  `deepen-relative`, `deepen-since`, `deepen-not`, `filter`, `want-ref`,
  `sideband-all`, `packfile-uris`, `wait-for-done`; unknown arguments; malformed
  object ids; values on flag arguments;
- a `want` that is not an advertised tip (or the peeled object of one):
  `not our ref`. Unlike a bare `git upload-pack`, an object is never served
  just because the client can name it;
- bounded requests (`Limits`, defaults 8 MiB, 100 000 lines, 50 000 wants and
  haves, 1 024 ref-prefixes); a request that never ends is cut off at the limit
  (`TestBomb*`, run under `GOMEMLIMIT=64MiB` in CI).

Fuzz targets: `FuzzReader` (pkt-line), `FuzzParseRequest`, `FuzzParseFetch`,
`FuzzParseLsRefs`, `FuzzServe` (whole server over a fake repository). Seed
corpus under `testdata/fuzz`; CI runs each target for 20 s.

Real `git` is the oracle: `ls-refs` output is compared byte for byte with
`git upload-pack --stateless-rpc` on seven repository shapes (normal, empty,
detached HEAD, HEAD at a tag, symbolic ref, loose refs overriding packed ones,
dangling symbolic ref), and `Refs` is compared with `git for-each-ref` on nine; packs are checked with
`git index-pack --strict --fix-thin` and `git fsck`; `git clone` and
`git fetch` run through the built binary.

## Push, pack side: `packfile`

`packfile.Index(ctx, src, dir, store, limits)` reads a pack stream as
`git index-pack --stdin --strict --fix-thin` does and writes
`pack-<sha1>.pack` and `.idx` (version 2) into `dir`, a quarantine the caller
owns. Nothing the client says is believed: every object id is recomputed from
the inflated content, the trailer is verified, commits, trees and tags are
parsed strictly (`ParseObject`: one tree line, well-formed idents, tree entry
modes and order, no `.`/`..`/`.git` names in any case nor in their NTFS
(`git~1`, trailing spaces and dots, `:stream`) and HFS+ (ignorable code points)
spellings, no symbolic link named `.gitmodules`; the content of a `.gitmodules`
blob is not checked), duplicates are refused, and a `REF_DELTA` whose base is
not in the pack is read from the `Store` and appended (a thin pack is
completed, also when a delta's base is itself a delta on a thin base). Object
ids are SHA-1DC (`github.com/pjbgf/sha1cd`, the collision detection git is
built with): an input carrying the signature of a collision attack is refused
as `ErrCollision` (wrapping `ErrCorrupt`), and an object whose id the `Store`
already holds is compared with the stored content, as `git index-pack` does.
Every `Store` method takes the context of the call. `Result` carries the type of every object and the
links between them, for the connectivity check. On any error `dir` is left
empty.

Every resource has a bound, defaults in `DefaultLimits`, each refused with an
error wrapping `ErrLimit` and proved by a test that runs in a child process
under `GOMEMLIMIT` and, on Linux without `-race`, `RLIMIT_AS`: object count (a header
announcing 2^32-1), one object's size (declared 1 GiB, 5 bytes shipped), total
inflated bytes, delta result size, delta chain depth, a fan-out of deltas on one
base, live memory while resolving, tree/commit links, the pack stream length
(an endless zlib stream), and the timeout. The timeout and the context also
interrupt a read of the source that blocks (`Index` returns as soon as they
end; a source with `SetReadDeadline` is given the deadline; the source must
not be used after such an error). The memory held is bounded by
`MaxLiveBytes`, scratch buffer and collected links included. A zlib bomb (the stream inflates
past the size it announced) is refused as `ErrCorrupt` without being inflated
past that size.

`Result.Walk(ctx, fn)` streams the verified objects (id, type, content, deltas
resolved), so a consumer that keeps objects in memory or in its own cache
needs no pack on disk: index into a scratch directory, `Walk`, delete. A
consumer migrating from its own parser supplies its lookup as the `Store`.

Tested against git: `git pack-objects` output (OFS and REF deltas, window 50)
yields a `.idx` byte-identical to `git index-pack`'s; a thin pack from
`git pack-objects --thin` is completed and its idx equals git's; empty pack,
and 25 corrupt-pack shapes. Fuzzed: `FuzzIndex`, `FuzzIndexBody` (trailer and
count recomputed so the inflate and delta code is reached),
`FuzzIndexAgentd` (the 160-input corpus of go-vcs/agentd's `FuzzParsePack`),
`FuzzApplyDelta`, `FuzzParseObject`, and `FuzzIndexStructured` (the fuzzed
bytes are a program that builds entries with the real zlib writer: types,
delta bases and announced sizes are steered, so refusals deep in the reader
are reached), all with committed corpora. Bomb tests (`TestBomb*`) run in a
child process under `GOMEMLIMIT` and, on Linux without `-race`, `RLIMIT_AS`; the
`TestBombDefault*` ones use `DefaultLimits` for the object count and size, the
numbers an unconfigured server runs with; the delta-depth and delta-fan-out
ones run the same code at scaled values (depth 256 instead of 4095, a total of
256 MiB instead of 4 GiB) because the race detector cannot afford the
defaults, and assert the default depth is the 4095 stated here.
`internal/refusalcov` replays a cover profile and lists any
refusal branch never executed:

    GITPROTO_BOMB_INPROCESS=1 go test -coverprofile=c.out ./packfile
    go run ./internal/refusalcov --module github.com/go-vcs/gitproto --dir . c.out

(63 of 63 refusal blocks executed.) Only SHA-1 repositories
(`object-format sha1`).

### Connectivity

`packfile.CheckConnectivity(ctx, res, store, tips)` is the check a receiving
server runs before it publishes refs: every link of every object of the pack
(commit tree and parents, tag target, tree entries other than gitlinks) must
resolve to an object of the pack or of the `Store`, with the type the referrer
requires, and every tip must exist with the type its ref requires. It refuses
a missing object with `ErrNotConnected`, a type mismatch as `ErrCorrupt`.

The `Store` invariant: every object the store holds is connected, that is, its
whole closure is in the store (what git assumes of the objects its refs reach).
An object found in the store is trusted and not walked. Two differences from
git, one each way. It is stricter: it checks the links of every object the pack
carries, not only those a tip reaches. It is laxer in one case: git walks from
the tip down to what the refs reach (`rev-list --objects <tip> --not --all`), so
it also finds the hole of a dangling object of the repository (one that no ref
reaches and whose closure is incomplete, such as a commit whose tree is missing)
and refuses the push with "bad tree object"; this check accepts a push that
links to it. A store that keeps unreachable objects it did not verify must
verify them itself or not report them; walking the whole store on every push
is not done. `TestConnectivityTrustsADanglingStoreObject` holds both sides.

`packfile.CheckReachable(ctx, res, store, refs, tips, opt)` closes that case. It
runs `CheckConnectivity` first, so it never accepts a push the latter refuses,
then does what git does: it walks from the tips down to what `refs` (the values
of the visible refs, peeled or not) reach, and verifies the trees of the commits
it finds. It is a port of git 2.98's `transfer.connectivityCheck`:

- `ReachFull` (the default, and git's) verifies every tree of every new commit;
- `ReachIncremental` compares each new commit's trees with its parents' trees and
  descends only into what differs (git's `tree-verify.c`);
- `ReachAuto` is incremental for up to 1000 new commits (`AutoCommits`), full
  beyond.

`ParseReachMode` reads the value of the git setting (`full`, `incremental`,
`auto`, `auto=<n>`). The work and the live memory of the walk are bounded
(`MaxWorkBytes`, `MaxLiveBytes`), and a tree deeper than 2048 is refused. With
no ref in the repository the check is full.

The known differences with git 2.98, each held by a test:

- a tree entry with a blob mode that names a tree or a commit is refused in
  every mode; git's full check does not read what a blob entry names, and
  accepts it unless it read that object elsewhere in the walk, as its
  incremental check does under a pushed tag;
- a tree entry of a mode git does not know (`0`, `644`, `10000`, `170000`) that
  names an absent object is refused; git takes the entry for a gitlink;
- a tag whose `object` line is in upper case is refused; git reads it;
- when what the refs already name gives an object a type it does not have, or
  two different types (a ref to a tag of a commit that says `type blob`), git
  can refuse every later push; here the push itself is still judged. A ref to
  such a tag excludes nothing from the walk; a ref to a commit whose parent has
  the wrong type still excludes that commit and its tree.

The verdicts are tested against git 2.98's `receive-pack` in all modes
(`GITPROTO_GIT298`), on adversarial and random pushes. `FuzzReachable` checks
that the modes agree. Timings are in [BENCHMARK.md](BENCHMARK.md).

`packfile.CheckReferenced` is the other
direction: it refuses with `ErrUnreferenced` a pack carrying an object that no
tip reaches (the bases a thin pack was completed with excepted), so a push
cannot fill a store with unrelated objects. `Result.Bases` lists those bases.
Store lookups are made once per distinct id.

### Migrating go-vcs/agentd

agentd's `ParsePack` becomes: `Index` into a scratch directory with a `Store`
supplying its lookups for thin bases, then `Result.Walk` to stream the
verified objects, then delete the scratch directory. Caveat: `ParsePack`
supports sha256 and this package is sha1-only, so a sha256 repository cannot
migrate until that is added here.

Measured against `git index-pack` on small packs, `Index` takes 0.47 to 0.66
of its time, the range of the runs with SHA-1DC (see
[BENCHMARK.md](BENCHMARK.md)).

## Push (receive-pack), request side: `receivepack`

`receivepack.Parse(pktline.NewReader(conn), limits)` reads the command list
and the push options, and returns a plain `*Request` (commands, capabilities,
push options, `WantsPack`) so a forge can decide policy BEFORE one byte of
pack is read; the source is left on the first byte of the pack.
`receivepack.WriteReport` writes `report-status` / `report-status-v2`
(side-band-64k wrapped when negotiated); `Advertise` writes the v0 ref
advertisement. Refused, each with a test: `shallow`, push certificates,
`side-band` (small), unknown capabilities, `object-format` other than sha1,
malformed ids, bad ref names (git-check-ref-format, plus C1 controls, U+FFFD and
invalid UTF-8, which `WriteReport` cannot print), duplicate refs, bounds on
commands, push options and request bytes. `MaxMemoryBytes` is finite by default
(64 MiB) and charged before each allocation. `FoldKey` and
`Request.FoldCollision` find refs that a folding file system (APFS, NTFS)
stores as one file (canonical caseless match, Unicode D145, Unicode 17.0.0);
`FoldCollision` uses the request's budget and deadline. The fold follows the
Unicode tables of the Go toolchain that built the binary (`unicode.Version`), so
`CheckRefName` fails closed: it refuses a ref name with a code point those
tables leave unassigned (a Unicode 16 letter under Go 1.26, for instance), which
could otherwise alias a protected name on a file system that knows it. It also
refuses a name in which any normalisation of the fold holds a U+034F, in the
input or inserted by x/text (UAX #15, Stream-Safe Text Format: it cuts a long
run of marks and does not reorder across the cut, APFS does). It asks the
normaliser itself, because its count also includes some starters (jamo, vowel
signs, U+FF9E, compatibility decompositions, Hangul syllables).
`CheckRefName` also applies the component rules to the FOLDED component
(`main.LOCK` and `main.loc` + Kelvin sign are the lock file of `main` on APFS, so
they are refused), refuses default-ignorable code points outright, the
characters `"`, `<`, `>` and `|`, a component ending with `.`, the Windows
device names (`nul`, `con`, `aux`, `prn`, `com1`-`com9`, `lpt0`-`lpt9`, `conin$`,
`conout$`, with any extension, in any case: git's `is_valid_win32_path`,
`compat/mingw.c`, under `core.protectNTFS`; plus `com0` and the superscript
digits of `com`/`lpt`, which Microsoft's naming documentation lists and git
does not), every blank, separator and format code point (Zs, Zl, Zp, Cf, U+2800,
U+FFFC) and a name longer than 65520 bytes. `Parse` allows a one-level name
(`refs/stash`) on a delete only, as git's `receive-pack.c` does (`update()`:
`check_refname_format(name + 5, is_null_oid(new_oid) ? REFNAME_ALLOW_ONELEVEL : 0)`);
`CheckRefName` itself still refuses it.
`FoldKey` itself refuses nothing; call it on names that passed `CheckRefName`.
A key depends on the toolchain's Unicode tables: never persist it, and check
stored refs again with `CheckRefName`.
`FoldCollision` refuses a `Request` that `Parse` did not make (it carries the
budget and the deadline), and a deadline overrun is an error, in `Parse` and in
`FoldCollision`, never a late answer. `FuzzParse` has a committed corpus;
`TestRealGitPush` runs the real `git push` against a server built on the
package. The pack side (index, delta resolution, bounds) is a separate package.

## Object decoding: `objects`

Step 1 of [#23](https://github.com/go-vcs/gitproto/issues/23) (no `git`
binary): the inflated content of an object, decoded.

```go
c, err := objects.DecodeCommit(data) // Tree, Parents, Author, Committer (Name,
                                     // Email, When, TZ as written), Headers
                                     // (gpgsig, mergetag, encoding, verbatim),
                                     // Message
t, err := objects.DecodeTag(data)    // Target, TargetType, Name, Tagger (nil on
                                     // an old tag), Message, Signature
tr, err := objects.DecodeTree(data)  // Entries: Mode, Name, ID
id, err := objects.ComputeHash(objects.SHA1, objects.Blob, data) // "blob <len>\0"
h, err := objects.NewHasher(objects.SHA1, objects.Blob, size)    // streamed
```

Modes are `ModeRegular`, `ModeExecutable`, `ModeSymlink`, `ModeDir`,
`ModeSubmodule` and the legacy `ModeDeprecated` (100664); `Mode.Canonical` gives
what git writes today, and `IsDir`, `IsRegular`, `IsSymlink`, `IsGitlink` tell
the kind. A tree name that is empty, `.`, `..` or holds `/` or NUL is refused.

The decoders keep one invariant: `DecodeX(b)` either fails or returns a value
whose `Encode()` is `b`, byte for byte (a fuzz property of all three). Two
different objects, which are two different ids, never decode to the same value,
and re-encoding a decoded object never hashes another one. The price: what git
reads but would not write is refused with `ErrNonCanonical` (which also wraps
`ErrCorrupt`): a zero-padded mode (`040000`) or date, a commit or tag without
the blank line after its headers, a header with no space, an identity with no
space before `<`. Such an object stays readable as bytes, and `ComputeHash` gives
its id. `Encode` returns an error and refuses what the decoders refuse (LF, `<`
or `>` in a name or email, a bad zone, a header key with a space or LF, a bad
tree mode or name, a signature that does not split back), so it only emits what
`Decode` reads back as the same value. A tag's signature starts at the LAST line
that begins a PGP, SSH or X.509 block, as git's `parse_signed_buffer` does. The
tests check `Encode` against `git cat-file -p` on this repository and on a
synthetic one with `-0130` zones, a `gpgsig`, a `mergetag`, an `encoding` header
and an old tag with no tagger. The strict fsck rules (entry order, `.git`
spellings) stay in `packfile.ParseObject`; sharing its name check is a follow-up
once the `packfile` pull request lands. `ComputeHash` refuses a type that is not
commit, tree, blob or tag (`ErrType`).

Bounds: an object over `MaxObjectBytes` (64 MiB), a tree over `MaxTreeEntries`
(2^20), or more than `MaxHeaders` extra commit headers, is refused with
`ErrLimit`; malformed input is `ErrCorrupt` (both wrap the `packfile` errors).
`ComputeHash` uses SHA-1DC and reports `packfile.ErrCollision`. `Algo` is the
hook for SHA-256: it will come with a wider id type. Every decoder has a fuzz
target (`FuzzDecodeCommit`, `FuzzDecodeTag`, `FuzzDecodeTree`,
`FuzzComputeHash`) with a committed corpus, and the `Bomb` tests assert the
refusals under `GOMEMLIMIT` in CI. `BenchmarkDecode` reads
`GITPROTO_BENCH_REPO`.

## On-disk object store: `odb`

Step 2 of [#23](https://github.com/go-vcs/gitproto/issues/23): a read-only
object database that implements `packfile.Store`, with no `git` binary.

```go
s, err := odb.Open("/srv/git/x.git/objects", odb.Limits{})
defer s.Close()
ty, ok, err := s.Type(ctx, id)        // header only for a loose or packed object
ty, data, err := s.Read(ctx, id, max) // an absent object wraps packfile.ErrNotFound
```

It reads loose objects and packs with a version 2 `.idx` (pack version 2 or 3),
OFS and REF deltas included (a REF base may be loose). Every id is verified for a
loose object, and by default for a packed one too (SHA-1DC, `packfile.ErrCollision`):
`Limits.TrustPackIndex` turns that off for a store whose packs the server
indexed itself. A pack that appears after `Open` (a `git gc`, a push) is found
by a rescan on a miss, and a pack that was deleted is dropped (its descriptor
closes once no call reads it); a malformed pack is an error, never "absent",
and an unchanged malformed pack is not read again by every miss. An unchanged
`objects/pack` directory that is older than two seconds is not listed again,
also when a bound below refused some of its packs or its listing
(a file system whose clock disagrees with the host, NFS, can defeat that:
`Close` and `Open` again). `Close` makes every later call fail with `ErrClosed`.

The bases of the delta chains read last stay in memory, so reading many objects
of one chain does not start from its base each time. `Limits.DeltaCacheBytes`
bounds them in bytes (96 MiB by default, as git's `core.deltaBaseCacheLimit`),
the least recently used goes first, and `Limits.NoDeltaCache` turns the cache
off. A base goes away with its pack. A read that finds one is charged for the
whole chain, so it meets the same limits as a read from the pack, and what it
returns is hashed as well, unless `TrustPackIndex` turns that check off. It does
not read the pack below that base:
damage done there since then goes unseen until the base leaves the cache. The
bound counts the bytes of the bases and a fixed overhead for each; with what the
allocator rounds up, the memory in use can be about a quarter more.

Bounds, each refused with `packfile.ErrLimit` and tested: one object
(`MaxObjectBytes`, 64 MiB), the bytes inflated by one call (`MaxInflateBytes`),
the bytes a call materialises by applying deltas (`MaxDeltaWork`), delta chain
depth (`MaxDeltaDepth`, 4095 as git's maximum, cycles refused as `ErrCorrupt`),
the size of an idx (`MaxIdxBytes`) and of all idx files together
(`MaxIdxTotalBytes`), the number of packs (`MaxPacks`). An idx is validated in
full on load (fanout, ordering, offsets inside the pack, the 64-bit table); a
zlib stream longer or shorter than declared, a bad adler32 and a symlink or a
FIFO where a pack, an idx or an object file should be are refused. A zlib stream
may use no more compressed bytes than its declared size allows, and the context
is checked on every read of the file. Symlinked directories are followed only
inside the objects directory (`os.Root`).

Refused or ignored, and said so: SHA-256 repositories and a non-sha1
`extensions.objectformat` (`ErrUnsupported`), `objects/info/alternates` with
entries (refused by `Open`, and checked again before an object is declared
absent: with an entry added since, that call fails with `ErrUnsupported`, and
`GitRepo` asks git), idx version 1 (refused), multi-pack-index and commit-graph
(ignored, they only speed up lookups), http-alternates (not read).

Tests: git is the oracle (`cat-file --batch-all-objects --batch`) on loose, gc'd,
repacked with chains 48 deep, REF-delta and mixed repositories, and a pack added
after `Open`; crafted packs for each refusal, a sparse pack over 2 GiB, zlib
bombs under a memory limit; fuzz targets `FuzzParseIdx`, `FuzzEntryHeader`,
`FuzzLooseDecode`, `FuzzPackEntry` with committed corpora. Bibliography opened:
`gitformat-pack` and `gitrepository-layout` (git-scm.com/docs, read 2026-12-02).

Raw entries (for a pack writer that reuses stored bytes): `s.Locate(ctx, id)`
returns an `*odb.Entry` (kind `Kind*`, sizes, pack name, offset, header and data
length, the delta base offset and id, the idx CRC32 and the pack checksum), and
`s.ObjectAt(ctx, pack, offset)` finds the object that starts there. `e.Raw()` /
`e.RawEntry()` read the compressed data / the whole entry in place, and
`e.VerifyCRC(ctx)` checks the entry against the idx CRC32. An `Entry` holds its pack open: call `e.Close()`. Entry ends
come from the pack's `.rev` file when present (refused when wrong, never
silently ignored) or from a reverse index built from the idx (one allocation,
4 bytes per object); both count against `Limits.MaxIdxTotalBytes`. Loose
objects are located too, but they have no raw entry: check `e.Loose` first, as
`e.Raw()` is then empty (copying it writes nothing, without an error) and
`e.VerifyCRC` answers `ErrNoCRC`.

`odb.OpenRoot(root *os.Root, lim)` opens the store on a handle of the objects
directory that the caller has already checked, so nothing is resolved by path
again and a swap of the path after the check cannot redirect the store. The
store opens its own handle: the caller may close `root` at once. It refuses
`objects/info/alternates` entries but reads no config, so the caller must have
checked that the object format is sha1; `repo.Repository.Objects` does it.

## Repository discovery: `repo`

Step 3 of [#23](https://github.com/go-vcs/gitproto/issues/23): find and open a
repository with no `git` binary and no environment read (`repo` never starts a
process and never calls `os.Getenv`; you pass what you want).

```go
// Quoted from repo/example_test.go, which is compiled and run by go test.
func serveFrom(ctx context.Context, dir, tenantDir string) (*gitproto.Server, error) {
	// Walk up from dir, as git does from its working directory. For a path
	// you trust to be a git directory: repo.Open("/srv/git/x.git", repo.Options{})
	r, err := repo.Discover(dir, repo.Options{Confine: tenantDir})
	if err != nil {
		var nf *repo.NotFoundError // Start, StoppedAt, Reason
		if errors.As(err, &nf) {
			return nil, fmt.Errorf("no repository above %s: %s", nf.Start, nf.Reason)
		}
		return nil, err
	}
	defer r.Close()

	gr := gitproto.NewGitRepo(r) // refs are read through r, not by path
	refs, err := gr.Refs(ctx)    // HEAD, loose and packed refs, linked worktrees too
	if err != nil {
		return nil, err
	}
	st, err := r.Objects(odb.Limits{}) // object store on the handle Open validated
	if err != nil {
		return nil, err
	}
	defer st.Close()
	_ = refs // a real server would log or cache them
	return &gitproto.Server{Repo: gr}, nil
}
```

`Open` validates one git directory, follows one gitfile and one `commondir`
hop, and checks the repository format. `Discover` walks up from `start`, trying
at each level `.git` (directory or file) and then the directory itself as a bare
repository; every candidate goes through the code of `Open`. A `Repository`
carries `GitDir`, `CommonDir`, `WorkTree`, `ObjectsDir`, `Bare`, `Linked` and
the format; `Path` is `git rev-parse --git-path`, and `ReadFile`, `ReadDir` and
`Lstat` read through the validated handles (open, fstat the handle, bounded
read), so a FIFO swapped in for a file is refused at once, never waited on.
A file replaced by another regular file between the check and the open, as git
does for every ref update, is read again from the start, at most three more
times, each with every check; the object store opens its files the same way.
That a FIFO never blocks holds wherever the open can pass `O_NONBLOCK` (every unix). On wasip1 Go's
open cannot ask for a non-blocking open, so the file reads of `Open` (the
config, `HEAD`, a gitfile, the alternates file) and of `ReadFile` stat the path
first and open it only when its WASI file type is a regular file (a FIFO is
reported as an unknown type there, with no mode bit). That is measured under
wazero only, in CI; another WASI runtime is not measured. A regular file swapped
for a FIFO between that stat and the open can still block, `ReadDir` opens a
directory without that stat, and the host's filesystem is trusted not to hold a
FIFO there (see
[Repo refs](https://go-vcs.github.io/docs/main/gitproto/#repo-refs)).
`OptionsFromEnv(os.LookupEnv)` maps `GIT_DIR`, `GIT_WORK_TREE`,
`GIT_COMMON_DIR`, `GIT_OBJECT_DIRECTORY`, `GIT_CEILING_DIRECTORIES` and
`GIT_DISCOVERY_ACROSS_FILESYSTEM` onto `Options`; `ParseCeilings` parses a
`GIT_CEILING_DIRECTORIES` value by itself.

Options that matter for a server hosting hostile repositories:

- `Confine`: a directory beneath which every resolved path must lie (an
  `os.Root`); a symlink, `..`, gitfile or `commondir` that leaves it is
  `ErrConfined`. Make it the tenant's directory, not a root shared by tenants.
  `Ceilings` and `AcrossFilesystems` fail open, as git's do: they are not a
  security boundary, `Confine` is.
- `NoHops`: refuse a gitfile and a `commondir` (`ErrUnsupported`), and a path
  that is or lies under a symlink; for a bare hosting server that needs none.
- `Bare`: `BareExplicit` (the zero value) is `safe.bareRepository=explicit`;
  `BareAll` accepts any bare repository a walk finds.
- Ownership (`safe.directory`): every directory is checked against the effective
  user; `SafeDirectories` (`*`, `<dir>`, `<dir>/*`), `TrustedUIDs`,
  `SkipOwnership`. A refusal is `ErrUnsafe` (`*UnsafeError`).
- `GitDir`, `WorkTree`, `CommonDir`, `ObjectsDir`: explicit overrides; with
  `GitDir` set `Discover` does not walk.

Bounds (`Options.Limits`, zero is the default), each refused with
`packfile.ErrLimit`: a small file (`HEAD`, gitfile, `commondir`) 8 KiB, a config
1 MiB, the config bytes read by all candidates of ONE `Discover`
(`MaxDiscoverConfigBytes`, default max(8 MiB, 2 x `MaxConfigBytes` + 64 KiB),
an explicit value used as given but never below 64 KiB; 64 KiB charged per
candidate opened), and the walk depth (`MaxWalkDepth`, 4096). Probing is by `lstat` and
`stat` only, so no FIFO blocks the walk. Every error satisfies `errors.Is` with
exactly one of `ErrNotFound`, `ErrNotRepository`, `ErrUnsafe`, `ErrBare`,
`ErrUnsupported`, `ErrConfined` (or `packfile.ErrLimit`); `*repo.Error` carries
the path for the operator's log, never for a remote client.

Deliberate deviations from git, each tested:

- `Discover` skips a `.git` directory that `Open` then rejects as not a
  repository (a missing `core.worktree`, say) and climbs, where git would stop.
  Every other failure is fatal, and a `.git` that is a FIFO, socket or device
  is an error, never a reason to climb.
- Unsupported, refused with `ErrUnsupported`: repository format above 1, an
  unknown extension, sha256, reftable, `include` in the repository config, a
  gitfile that names a gitfile, `GIT_ALTERNATE_OBJECT_DIRECTORIES`.
- `Ceilings` and the file-system rule are advisory (they fail open, like git's)
  and the start directory is never excluded by a ceiling.
- Only the repository's own `config` and `config.worktree` are read: no user or
  system config, so `safe.directory` comes from `Options`, not from a file.

`GitRepo` reads refs natively through `GitRepo.Repo` (HEAD and per-worktree refs
from `GitDir`, shared refs and `packed-refs` from `CommonDir`), so a linked
worktree is read without `git` and a ref swapped for a FIFO is refused at once
(#31). Open once with `NewGitRepo` and keep it; with `Repo` nil, each call
opens `Dir`. When a repository must fall back to `git` (reftable, an unparsed
config, see above), the short processes are bounded by `GitRepo.GitTimeout`
(`DefaultGitTimeout`, 30 s; negative means no bound; the process group is
killed on the deadline on unix); `pack-objects` is not, but `WritePack` checks
the alternates chain before spawning it, as git's `parse_alternates` reads it
(`odb/source-files.c`): it refuses an `info/alternates` that exists and is not
a regular file at any level (a symlink to a regular file is fine), one over
64 KiB, a read error, and a chain of more than 1024 object directories. Each
entry is realpath'd and unquoted like `unquote_c_style` and cut at the first
NUL; an entry that does not resolve to a directory, or an unopenable file, is
skipped; entries nested deeper than 5 levels are ignored.
`ConfigBeyondReader(err)`
tells a config the reader cannot take from any other `Open` failure.
`gitproto-upload-pack` opens the repository once and takes `--git-timeout`
(0: 30 s, negative: none).

With `Repo` nil, `GitRepo` still follows a linked worktree's `commondir` and
checks the alternates chain, the way git reads `GIT_DIR` (`setup.c`,
`get_common_dir_noenv` and `is_git_directory`): `Dir` must have a valid `HEAD`
and `objects/` and `refs/` in the common directory, or `WritePack` refuses it;
an empty, unreadable, oversized or non-regular `commondir` (a FIFO, which git
would block on) is refused; a relative `commondir` is taken against `Dir` and
resolved through symbolic links, as git's realpath does.

Before it starts any `git`, the package reads the repository's configuration
(`config` of the common directory, `config.worktree` of the git directory and
of the common directory) and refuses, with a `*ConfigError` matching
`ErrConfigRefused`, one that has `remote.<name>.vcs`, `remote.<name>.promisor`,
`remote.<name>.partialclonefilter` (git makes a promisor remote from this key
alone), `core.partialclonefilter`, or `extensions.partialclone` (section and
key case-insensitive, the subsection exact), an `include` or `includeIf`
directive (not followed), or a file it cannot read, parse or hold under
16 MiB. From v0.12.0, repositories that use include/includeIf, a promisor
remote or a partial clone are therefore refused with `ErrConfigRefused`. This
is the layer that holds on every git: before git 2.45 a config that names a
helper through `remote.<name>.vcs` makes git start that helper as a
sub-command, and nothing in the environment prevents it.

From v0.16.0 the same check refuses an `extensions.objectFormat` whose value is
not exactly `sha1`, because every object id here has 40 hex digits. Every such
entry must be `sha1`, in each of the files above and whatever
`core.repositoryFormatVersion` says. git is laxer: it keeps the last entry of
the common `config`, and ignores the key when no version is set.

The check reads the configuration before git does, so a repository changed
between the two reads is outside the guarantee; the window is inherent to
checking first. `GIT_NO_LAZY_FETCH` and `GIT_ALLOW_PROTOCOL`, below, remain as
defence in depth.

Every `git` the package starts also gets, as defence in depth,
`GIT_NO_LAZY_FETCH=1`, which git 2.45 and later honour (`git(1)`, Environment
Variables), and `GIT_ALLOW_PROTOCOL=-`. The second covers the `<scheme>::` URL
route only: git matches each allow-list entry against a transport name, so the
value is `-`, not `none` (`none::x` would run `git-remote-none`) and not empty
(`::x` selects the empty name). It does not constrain a helper that
`remote.<name>.vcs` names, which is why the configuration check comes first.

## Index and work-tree cleanliness: `index`, `CheckWorktree`

`index.Parse(b, index.Limits{})` reads a `.git/index` (DIRC versions 2, 3 and 4,
prefix-compressed paths included) into `[]index.Entry` (path, mode, id, stage,
assume-valid, skip-worktree, intent-to-add). Extensions are skipped, never
trusted (the cache tree is not read); `link` (split index) and an unknown
required extension are refused. Entries must be strictly ordered, the declared
count must fit the file, and the trailer must match, or be all zero
(`index.skipHash`). Fuzzed, corpus committed.

`gitproto.CheckWorktree(ctx, r, opt)` answers "is the work tree identical to
HEAD?" without running `git`, so no configuration (`core.fsmonitor`, a clean
filter, a promisor remote's `uploadpack`) can run code or answer for us. It
reads HEAD (loose ref, packed-refs, detached), the commit and its tree through
`odb` (every object is hashed on read), the index, and compares the three:

- index against the HEAD tree: a staged change is a difference;
- every tracked file is hashed (blob header + content, symlink target as git
  does); cached stat data is never trusted; the executable bit is compared
  (not on Windows);
- assume-unchanged and skip-worktree entries are reported (`DiffHidden`), since
  nothing vouches for them;
- a file not in the index is untracked: `.gitignore`, `info/exclude` and
  `core.excludesFile` are not read; `WorktreeOptions.IgnoreUntracked` is the
  caller's own allow-list;
- a submodule is compared at its recorded commit and recursed into (depth
  bound `MaxGitlinkDepth`);
- never followed: a symlinked parent directory (`DiffType`); a FIFO is not opened
  blocking;
- refused with an error: SHA-256 and `compatObjectFormat` (by `repo.Open`),
  alternates, a split index, paths that clash or collide when case-folded, a
  `.git` spelling (NTFS, HFS) in a path, a mode other than file, executable,
  symlink, gitlink or tree.

An error is no answer and must not be read as clean. Bounds: `MaxTracked`,
`MaxTreeWork` (bytes of distinct trees read, memoised by id: a tree bomb is
refused), `MaxIndexBytes`, `MaxFileBytes`, `MaxWalk`, `MaxDifferences`,
`MaxSubmodules`, and `MaxTotalBytes`, one budget for everything read: files,
index entries as held in memory (`index.Limits.MaxBytes`, a fixed cost per entry
plus its path), tree paths, the path tables, ref files and each submodule's
`packed-refs`. A path of more than 256 directories, in the tree or in the index,
is refused. A directory or a gitfile that is not what it was a moment ago (a
FIFO, a file over 4 KiB) is refused without being read. The `odb` limits
(inflate, delta depth and work, cycle detection) apply as well.

"Clean" means the bytes on disk equal HEAD. It is not the same as an empty
`git status`: a clean filter (or `core.autocrlf`) can make `git status` call a
file unchanged whose bytes differ, and this check reports that file.

A submodule is opened with the caller's `WorktreeOptions.Repo` (ownership,
`Confine`, `NoHops`, `Limits`), set to the submodule's work tree and confined to
the top work tree, at any nesting depth: git's layout of a submodule inside a
submodule (its git directory under the top `.git/modules`) is supported. Its
`.git` must be a directory or a gitdir file, never a symbolic link, naming a
git directory inside the top work tree or, when the top repository's git
directory lies outside its work tree (`--separate-git-dir`, a linked worktree),
inside that top git directory (its `modules/`, nested ones included); a git
directory anywhere else is refused with `ErrConfined`, and so is a directory
reached through a symbolic link. `MaxSubmodules` (default 4096) bounds the
submodules opened in one call, nested ones included.

`MaxTotalBytes` (default 4 GiB; 256 MiB on a 32-bit platform, where
`MaxIndexBytes` and `MaxTreeWork` default to 32 MiB and 64 MiB instead of 1 GiB
and 512 MiB) bounds the bytes hashed or read in one call,
shared by every submodule (the index bytes and their decoded size, the configs,
the pack indexes, the decoded trees, symlink targets and every commit
and tree read from an object store count too; a read larger than what is left
is refused from its size, before it is read); the per-file `MaxFileBytes`
alone does not bound the sum. A `ctx` deadline is
still recommended: hashing a large tree takes time. Directory nesting in the
untracked walk is capped at 256 levels (one open descriptor per level).
`IgnoreUntracked` always receives paths relative to the top work tree, a
submodule's included.

## Benchmark

See [BENCHMARK.md](BENCHMARK.md).

## Bibliography

Opened and used for the index and the clean check (`index/`, `worktree.go`):

- `gitformat-index` (https://git-scm.com/docs/index-format, read 2026-12-19) —
  header, entry layout v2/v3/v4, flags and extended flags, optional versus
  required extensions (`link`, `sdir`), trailer checksum. The all-zero trailer
  of `index.skipHash` is not on that page; it is taken from git's behaviour.

Opened and used (git v2.47.0, `Documentation/`):

- `gitprotocol-v2` — capability advertisement, command request, `ls-refs`,
  `fetch` sections, special packets 0000/0001/0002;
- `gitprotocol-common` — pkt-line format, the 65520 / 65516 bounds, flush-pkt
  versus empty pkt-line;
- `gitprotocol-pack` — side-band(-64k) framing of the packfile (lines 472–490);
- `gitprotocol-capabilities` — `side-band-64k` (lines 135–168);
- `CaseFolding.txt` 17.0.0 (`receivepack/testdata/ucd`), The Unicode Standard
  section 3.13 (D145, canonical caseless matching), UAX #15 (normalization
  forms) — the fold of `receivepack.FoldKey`.

Opened and used for reading refs without a process (`refs_files.go`):

- `gitrepository-layout(5)` (git 2.54.0 man page on the build machine) —
  `refs/`, `packed-refs` ("the same information ... in a more efficient way"),
  `HEAD` as a symref or a detached object id;
- `refs/packed-backend.c` (git/git, master, read 2026-11-25) — the
  "# pack-refs with:" header and its traits, `fully-peeled` meaning a ref
  with no `^` line is not peelable (`create_snapshot`, lines 697-761), the
  record and peel-line grammar (the record iterator, lines 935-1001);
- a reftable repository, observed with `git init --ref-format=reftable` in
  git 2.54.0: config `extensions.refstorage = reftable`, a stub
  `HEAD` (`ref: refs/heads/.invalid`), a `refs/heads` file, a `reftable/`
  directory. The git 2.54 `git-config(1)` man page on the build machine does
  not document `extensions.refStorage`, so that key is cited from the
  observation, not from a document I read.

Behaviour: only a repository whose config has no `extensions.refStorage`, or
exactly `files`, with no `commondir` and no `reftable/`, is read in Go. A
reftable or unknown backend, a linked worktree, a detached HEAD, a dangling or
cyclic symbolic ref, a packed-refs without `fully-peeled`, a malformed or
oddly named ref: all go to `git for-each-ref`, never guessed at. Loose refs
outside `refs/heads/` are peeled through `odb` (falling back to one `cat-file --batch-check` when `odb` refuses) (a loose
file does not say whether it names a tag); git refuses to write a non-commit
under `refs/heads/`, so those are taken as commits. Bounds, refused with an
error: packed-refs 256 MiB, 8 KiB per line or loose file, 64 directory levels
under `refs/`, a million (2^20) refs, loose and packed together, and a separate
budget of 2^20 for the whole loose-ref walk, spent by every entry that does not
become a ref (directory, lock file, FIFO, socket, device, symlink).
`FuzzParsePackedRefs` covers the parser.

Opened and used for the pack reader (git-scm.com, read 2026-11-28):
`gitformat-pack` — entry header, OFS/REF delta encodings, delta instructions
(copy size 0 means 0x10000, instruction 0 reserved), idx v2 layout, CRC32 of
the whole entry, trailer. `git-index-pack(1)` was not opened: only its
observable output is compared, with the git binary.

Push, opened and used (git-scm.com/docs, read 2026-11-28): `gitprotocol-pack`
(update-requests grammar, "packfile MUST NOT be sent if the only command is
delete", push-options after the flush, `report-status` and
`report-status-v2` grammars). The page does not say the report is wrapped in
side-band; that is git's observed behaviour (the real client accepts our
wrapped report in `TestRealGitPush`). `gitprotocol-capabilities` is the
capability list.

`gitprotocol-v2` also describes `shallow`, `filter`, `ref-in-want`,
`sideband-all`, `packfile-uris`, `wait-for-done`, `object-info`, `bundle-uri`
and `server-option`: read, not implemented, refused.

## License

BSD-3-Clause.
