# T15 — Release engineering

**Agent:** `docs-release` · **Milestone:** M4 · **Depends on:** T13, T14

**Owns:** `.github/**`, `CHANGELOG.md`

## CI (GitHub Actions)

T13 establishes and records the fuzz/hardening checks locally. T15 owns their
CI automation after T13 completes, avoiding a dependency from T13 on files that
only T15 may change.

| Job | Runs |
|---|---|
| `test` | `go test -race ./...` on the `go.mod` floor and the current Go release, linux (and macOS until 2026-12-28) |
| `vet` | `go vet`, `staticcheck`, `gofmt -l` — **and `go vet -tags=interop`**, plus `-tags='interop interop_emulated'` |
| `interop` | Run `go test -count=1 -race -tags=interop ./imapclient`, then separately `go test -count=1 -race -tags=interop ./interop/...` — native profiles, on push to main and nightly; separate lifecycles prevent container-name collisions |
| `interop-emulated` | Run `go test -count=1 -race -tags='interop interop_emulated' ./imapclient`, then separately `go test -count=1 -race -tags='interop interop_emulated' ./interop/...` — Apache James (amd64), nightly only |
| `fuzz-smoke` | 60 s per fuzz target on every PR |
| `fuzz-long` | 10 min per target, nightly (human-approved 2026-08-03) |
| `apidiff` | Compare exported API against the previous tag |

The `test` matrix is floor-and-ceiling, not "the newest two". The lower entry
must equal the `go` directive in `go.mod`: testing only above the floor leaves
the version the module advertises unverified, so a user on it finds the
breakage before CI does. The upper entry is the current release. When the floor
moves, the matrix moves in the same commit.

Every tool the workflows install is pinned to an exact version — `staticcheck`
and `apidiff` today. `@latest` lets an upstream release turn `main` red with no
commit here, and for `apidiff` it is worse than noise: a compatibility gate
whose verdict is not reproducible is not a gate. The pins are kept identical to
the sibling `go-smtp` repository, and bumping one is a commit, which is the
point.

The `vet` job must run the tagged variants, not just the default build. Interop
test files are excluded from an untagged `go vet ./...`, so a vet job that omits
the tags reports clean while the tagged build has findings — which is exactly how
a `testing.Output requires go1.25` violation survived unnoticed. The tagged vet
needs no container runtime; it only type-checks.

Note the interop job needs a container runtime; GitHub runners have Docker, the
dev host has podman. The harness must work with either — abstract the binary name
rather than hardcoding `podman`, and record which was used in the test output.

The `test` job's "two most recent Go majors" must stay consistent with the `go`
directive in `go.mod`: the older of the two is the floor, so testing a release
below it is meaningless and testing only above it leaves the floor unverified.

## The apidiff gate

`golang.org/x/exp/cmd/apidiff` against the previous tag on every PR.

- **Pre-v1.0:** post the diff as a PR comment. Breaks are allowed, but must be
  deliberate rather than discovered later.
- **Post-v1.0:** an incompatible change fails the build. Overriding it requires an
  explicit human decision recorded in the PR.

Wire this up *before* v1.0, not at the tag. Its value comes from having run long
enough to be trusted.

## CHANGELOG.md

Keep a Changelog format. Every entry touching an exported symbol says so
explicitly. This is what makes the apidiff output reviewable rather than noise.

## Release checklist

1. `go test ./...` and the full interop matrix green
2. `go vet`, `staticcheck`, `gofmt` clean
3. `apidiff` reviewed against the previous tag
4. `docs/RFC-COVERAGE.md` statuses match reality — spot-check three rows against
   the code rather than trusting the table
5. CHANGELOG updated; examples compile
6. Tag; from a clean temporary consumer module, run `go mod init`,
   `go get github.com/kiliant/go-imap@<tag>`, then compile and test a small
   import of the library
7. Verify the pkg.go.dev entry renders

## Supply chain

`go.mod` must stay dependency-free. A CI check asserts `go.sum` is absent or
empty — that assertion *is* the zero-dependency policy, and without it the policy
erodes on the first convenient import.

## Hand-over to T30

[T30](T30-unsolicited-events.md) owns its root-module event-delivery entries
in `CHANGELOG.md`. Release automation and unrelated release notes remain with
T15; the handover does not authorize changes to existing release history.

## Hand-over to T31

[T31](T31-uidbatches.md) owns its UIDBATCHES entries in `CHANGELOG.md`, for
both the root and the server module. Release automation and unrelated release
notes remain with T15.

## Hand-over to T32 and T33

[T32](T32-maildir-backend.md) and [T33](T33-imapserver-v1.md) own their
server-module entries in `CHANGELOG.md`. T32 also owns only the server-stage
timeout in `.github/scripts/run-interop.sh` if measured runtime for both
backends exceeds the current 75-minute budget; record the measurement and
reason. Other release automation and unrelated release notes remain with T15.

## Done when

All jobs green on main, the apidiff gate has run on at least one PR, and a
release-candidate tag has been cut and verified end to end.
