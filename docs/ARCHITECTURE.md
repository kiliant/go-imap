# Architecture

## Layering

```
github.com/kiliant/go-imap          package imap
    core vocabulary: flags, mailbox attributes, envelope, body structure,
    search criteria, fetch items, status items, response codes, *Error.
    NO I/O. NO imports of sibling packages.

    ├── internal/imapwire    lexer/decoder/encoder for the IMAP wire grammar
    ├── internal/imapcodec   semantic codec for the imap types, BOTH directions
    ├── internal/imapmessage envelope/bodystructure generation, SEARCH evaluation
    ├── internal/imapsasl    SASL mechanisms
    ├── internal/saslprep    SASLprep (RFC 4013) credential preparation
    ├── internal/unicodenorm NFC/NFKC normalisation, generated tables
    ├── imapclient           package imapclient — the client
    └── imapserver           package imapserver — the server framework
        ├── memory           supported in-memory reference backend
        └── backendtest      reusable backend conformance suite
```

`internal/unicodenorm` sits below `internal/saslprep` and imports nothing outside
the standard library, so the normalisation tables stay reusable by anything else
that needs them (`UTF8=ACCEPT` comparison, a future server framework) without
either package growing a dependency on the client.

Dependencies point downward only. The reason `package imap` holds the vocabulary
and does no I/O is forward-looking: the server framework (milestone M6) reuses
exactly these types. If envelope/body-structure types lived in `imapclient`, the
server would either import a client package or duplicate them — and fixing that
later is a breaking change. The split costs nothing now and buys the option.

## Decision: the codec must become bidirectional; the vocabulary already is

**Status: settled by approval of `docs/SERVER-DESIGN.md` on 2026-08-05.**

The layering above delivered what it promised for *types*: `package imap` is
usable from a server unchanged. It did not deliver it for *codecs*, and the
distinction was invisible until the server was scoped.

Three tiers were identified; T18 and T21 completed the middle and final tiers
on 2026-08-12:

- **Direction-agnostic, reusable as-is.** `package imap` itself; the
  `internal/imapwire` grammar primitives (`Atom`, `Astring`, `Number`, `List`,
  `Literal`, `Mailbox`, `Flag`, UTF-7, limits, deadlines); `internal/imapsasl`,
  `internal/saslprep`, `internal/unicodenorm`.
- **Previously one-directional; now mirrored by `internal/imapcodec`.** Command
  framing and response encoding now complement response decoding. SEARCH,
  FETCH, STATUS, ENVELOPE and BODYSTRUCTURE have both directions, and
  `imapclient/{fetch,search,structure}.go` delegates to the shared codec.
- **Previously absent; now implemented by `internal/imapmessage`.** Stored RFC
  5322 bytes can generate ENVELOPE/BODYSTRUCTURE and streaming body sections;
  `imap.SearchCriteria` can be evaluated against a message plus mailbox
  metadata.

The mirrors could not live in `imapclient` — `imapserver` importing the client
would invert this graph — and could not live in `package imap`, which performs
no I/O. They therefore live in `imapcodec` and `imapmessage`, and `imapclient`
uses `imapcodec` rather than keeping a private copy. Two BODYSTRUCTURE
implementations that must agree byte-for-byte would be a bug generator.

Full analysis in `docs/SERVER-DESIGN.md` §0 and §5; work in T18 and T21.

## Decision: IMAP4rev1 wire compatibility, IMAP4rev2 behaviour when enabled

**Status: settled. Do not revisit without human approval.**

RFC 9051 (IMAP4rev2) is the current standard, but the deployed server population
is overwhelmingly RFC 3501 (IMAP4rev1). A rev2-only client cannot be tested
against most of the interop matrix, and cannot be used against most real
mailboxes.

Therefore:

- The parser accepts the union of the rev1 and rev2 wire forms as its baseline —
  neither grammar is a subset of the other. Deliberate decoding deviations (8-bit
  atoms where servers send UTF-8, 63-bit `number64`) are documented in
  `internal/imapwire`.
- rev2-specific behaviour activates via `ENABLE IMAP4rev2` (RFC 5161) when the
  server advertises `IMAP4REV2`.
- Differences the client must absorb rather than expose: rev2 folds `ESEARCH`
  response syntax into base `SEARCH`; makes `UIDPLUS`, `MOVE`, `LIST-EXTENDED`,
  `SPECIAL-USE`, `ENABLE`, `IDLE`, `NAMESPACE`, `SASL-IR`, and `BINARY`
  mandatory; removes `LSUB` and `RECENT`; deprecates `CHECK`; and changes
  `STATUS` size semantics. The public API presents the rev2 shape and emulates
  it on rev1 servers where possible.

The cost of retrofitting rev1 support onto a rev2-only client is a breaking
change to response handling, so this belongs in the foundation.

## Decision: no external dependencies

Standard library only, including test code. Rationale: a v1.0 stability promise
cannot be stronger than the weakest dependency's. Everything needed is reachable
with stdlib — `crypto/tls`, `compress/flate` (COMPRESS=DEFLATE), `crypto/hmac`
+ `crypto/sha256` + `golang.org/x/crypto/pbkdf2`-equivalent (SCRAM, implementable
on stdlib), `mime` and `encoding/base64`.

The one case where the stdlib genuinely lacks the primitive is Unicode
normalisation, which SASLprep (RFC 4013) requires and which normally means
`golang.org/x/text`. Resolved by generating the NFC/NFKC tables into
`internal/unicodenorm` as Go source: generated code committed to the tree is not
a dependency, so the rule holds without an exception. The generators live in
`internal/{unicodenorm,saslprep}/gen/` and are run by hand, not at build time —
`go generate` reaching the network during a build would reintroduce exactly the
fragility the rule exists to prevent.

The table versions differ on purpose: normalisation uses a current Unicode
version (17.0.0), at least as new as `unicode.Version` of every toolchain CI
tests, while the RFC 3454 tables stay frozen at Unicode 3.2 as that RFC requires. RFC 3454 §7's assigned/unassigned split exists precisely so
a stringprep profile need not follow new Unicode releases.

The interop harness shells out to `podman` rather than using a container SDK.

## Connection model

One goroutine reads the connection and demultiplexes; commands are pipelined.
IMAP interleaves tagged completions with unsolicited untagged data, so a
request/response lock-step model is wrong and cannot be fixed later without an
API break.

- **Reader goroutine** owns the decoder. It routes tagged responses to the
  pending-command map and untagged responses to either the in-flight command's
  collector or the connection-level `UnilateralDataHandler`.
- **Command handles** may be returned after synchronously writing a bounded
  command prelude; initiation never waits for the server response. `Wait(ctx)`
  blocks for completion. This makes pipelining expressible without a second API.
- **State machine**: not-authenticated → authenticated → selected → logout, with
  the state guarded so invalid commands fail locally rather than on the wire.
- **Continuation requests** (`+`) are handled by the writer for literals,
  `AUTHENTICATE` and `IDLE`. Literal handling must support `LITERAL+`/`LITERAL-`
  (RFC 7888) non-synchronising literals when advertised.

Cancellation: IMAP has no general command-abort. Cancelling an in-flight command
therefore poisons the connection rather than desynchronising the stream; the
client closes it and reports `context.Canceled`. `IDLE` cancels cleanly with
`DONE` only after the server continuation accepts it. Before that continuation,
normal connection-poisoning cancellation applies; cancelling `WaitReady` alone
leaves the IDLE command active. This is documented centrally in
`API-STABILITY.md` §2 and on `IdleCommand`.

## Parser

Hand-written recursive-descent over a byte-level lexer. Not a generated parser:
the IMAP grammar has context-sensitive productions (literals carry a byte count
that must be consumed exactly, `astring` vs `string` differs by position), and
error messages from generated parsers are poor.

Requirements:
- Streaming. `FETCH BODY[]` of a 200 MiB message must not buffer in memory; body
  sections are exposed as `io.Reader` and the client enforces that a section is
  drained before the next response is parsed.
- Total. Any byte sequence a hostile server can send returns an error without a
  panic; the public client boundary surfaces protocol failures as `*imap.Error`.
  Enforced by fuzzing (task T13).
- Zero-copy where cheap, but correctness first.

## Charset and encoding

- Header decoding (RFC 2047) and parameter continuations (RFC 2231) in the
  envelope/body-structure layer.
- `UTF8=ACCEPT` (RFC 9755) changes literal encoding rules on the wire; handled in
  the codec, not by callers.
- Non-UTF-8 charsets in SEARCH are advertised via `SEARCH CHARSET`; the client
  reports what the server supports rather than transcoding silently.

## Milestones

| Milestone | Content | Exit criterion |
|---|---|---|
| M0 | wire codec, core types, number sets | fuzz targets green, no network/session layer |
| M1 | connection, auth, mailbox + message commands, interop harness | Dovecot interop green |
| M2 | IDLE, ENABLE, capability negotiation, extension groups A+B | M2 acceptance matrix green — **met 2026-08-01** |
| M3 | extension groups C+D+E — full IANA coverage | T10/T11 merged 2026-08-01; orphan `ID` (RFC 2971) implemented |
| M4 | fuzzing, API review, docs, examples, bidirectional vocabulary audit (T17) | apidiff gate active; `package imap` reviewed from the server direction |
| M5 | server *design* (T16) — runs before the tag | `docs/SERVER-DESIGN.md` approved |
| **v1.0** | **API freeze** | |
| M6 | server framework implementation (T18–T25) | reference server passes `imaptest` and joins the interop matrix |
