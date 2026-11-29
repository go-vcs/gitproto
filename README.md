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
[browser playground](https://go-vcs.github.io/playground/).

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
`symbolic-ref`, `rev-parse`, `cat-file --batch-check` otherwise (see the
bibliography); packs come from `pack-objects --revs --stdout`. Every command line is fixed in
`gitrepo.go`; no wire input reaches argv (object ids are validated as 40
lowercase hex digits and written to stdin), no shell is involved, and git runs
with a minimal environment (`GIT_DIR`, no user or system config, no replace
objects). A pure-Go object store is a later decision, to be taken from
measurements; it only has to implement `Repository`.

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

## Benchmark

See [BENCHMARK.md](BENCHMARK.md).

## Bibliography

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
outside `refs/heads/` are peeled with one `cat-file --batch-check` (a loose
file does not say whether it names a tag); git refuses to write a non-commit
under `refs/heads/`, so those are taken as commits. Bounds, refused with an
error: packed-refs 256 MiB, 8 KiB per line or loose file, a million refs, 64
directory levels under `refs/`. `FuzzParsePackedRefs` covers the parser.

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
