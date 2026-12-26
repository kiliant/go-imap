# API stability rules

This document is the contract that makes v1.0 possible. It exists because the
failure mode we are avoiding is specific and well-documented: a library that
works, but whose public API must break every time a new RFC is implemented, and
therefore can never leave beta.

Each rule below states the extension pressure it absorbs. If you cannot name the
future RFC a design accommodates, the design is not finished.

## 1. The three sets that always grow

FETCH items, SEARCH criteria and STATUS items are extended by nearly every IMAP
RFC. They are the classic v1.0 blockers. History: `BODYSTRUCTURE` (3501),
`BINARY` (3516), `MODSEQ` (7162), `EMAILID`/`THREADID` (8474), `SAVEDATE` (8514),
`PREVIEW` (8970) all added FETCH items. `SIZE` (8438), `MAILBOXID` (8474),
`DELETED`/`DELETED-STORAGE` (9208) all added STATUS items.

**Rule.** Model each as an open type, not a closed enum:

```go
// Good — a new RFC adds a constant; no existing code breaks.
type FetchItem interface{ fetchItem() }

type FetchItemBodySection struct { /* ... */ }
func (*FetchItemBodySection) fetchItem() {}
```

The unexported marker method keeps the set closed to *external* implementers
(so we can add methods later without breaking anyone) while leaving it open to
*us*. This is the only sanctioned use of an exported interface.

**Anti-pattern — do not do this:**

```go
type FetchOptions struct {
    Envelope bool
    Flags    bool
    // ...adding ModSeq bool here is fine, but callers cannot express
    // BODY[HEADER.FIELDS (From To)] at all, so this shape dead-ends.
}
```

Returned FETCH data must likewise be keyed, not a fixed struct: a server may send
items we do not model yet, and dropping them silently is data loss. Unrecognised
items are preserved in raw form.

**A raw-preservation field keeps an item when a later release starts decoding
it** — added by T29, 2026-10-14. The callers who read an item raw are exactly
those using one the library does not decode yet. If decoding it moved it out of
the raw field, they would break with no compile error. So where a type keeps a
raw field apart from its decoded fields, the raw field holds every item
received, and a decoded field is an additional view of one of them. Precedents:
`imap.ESearchData.Values` ("modelled items appear here too") and
`imap.ListData.Extended`, which keeps OLDNAME and CHILDINFO beside `OldName` and
`ChildInfo`.

FETCH predates this and is the exception. `FetchMessageData.Items` holds one
value per item received, and `FetchData` documents that a value is
`*FetchDataRaw` only while the library does not yet model its item. When a later
release models one, that key's value changes type. RFC 5257's ANNOTATION, named
under "The next one" below, is the candidate. That is documented v1 behaviour
and stays. Do not bring FETCH into line by appending a raw duplicate beside the
typed value: that would misreport what the server sent. The rule above applies
to a raw field kept apart from its decoded views.

## 2. context.Context from commit one

Every operation that waits for a server response or transfers caller-sized data
exposes a `context.Context`. Synchronous methods take `ctx context.Context` as
their first parameter. The asynchronous command-handle API is the deliberate
exception: its initiating method may write a bounded command prelude and return
a handle without waiting for the response; each blocking `Wait` or `Next`
method takes the context. Operations that stream caller data, such as APPEND,
take a context on the initiating method as well.

Adding the context at a blocking boundary later is a breaking change — it is
the most expensive retrofit in Go and a frequent cause of permanent v0. New
commands must therefore follow one of the two established shapes rather than
inventing an uninterruptible blocking call.

Cancellation semantics are documented once, centrally: cancelling a command
that is already on the wire invalidates the connection (IMAP has no command
abort except for `IDLE`), so the client marks the connection unusable rather
than desynchronising the stream. `IDLE` cancels cleanly with `DONE` after the
server has accepted it; cancellation before the continuation follows the
general command rule.

## 3. Options structs, never positional parameters

```go
// Good — LIST is a command handle, so the context arrives with Collect/Next.
func (c *Client) List(ref, pattern string, opts *ListOptions) *ListCommand
// Bad — LIST-EXTENDED (5258), LIST-STATUS (5819), LIST-MYRIGHTS (8440),
// LIST-METADATA (9590) each want another parameter.
func (c *Client) List(ref, pattern string, selectOpts, returnOpts int) *ListCommand
```

A `nil` options pointer must always be valid and mean "defaults". That is what
lets us add *fields to an existing options struct* without breaking callers.

It does **not** rescue a method that shipped without an options parameter.
Adding a parameter to a Go signature breaks every call site regardless of
whether `nil` is an accepted value for it, so the options struct has to be
there from the first commit — even when it is empty. Every command entry point
therefore takes one, and dozens are empty structs today purely to keep that door
open. An earlier revision of this document claimed the opposite; three methods
shipped without options on the strength of it, and were only caught at the v1.0
freeze review.

This rule is enforced mechanically by `TestAPISurfaceOptionsStruct` in
`api_surface_test.go`, which walks every exported `Client` command entry point
and fails when one has no `*...Options` parameter.

There are **two** ways a method escapes that gate, and both need justification:

1. `optionsExemptClientMethods` — command entry points deliberately shipped
   without options. Each entry needs a written exception in this section. The
   map is empty today.
2. `nonBlockingClientMethods` — accessors that are not command entry points at
   all, shared with the context-first gate. A method belongs here only if it
   neither writes to the wire nor waits for a response: capability and session
   accessors reading cached state, plus `Close`, which matches `io.Closer` and
   so can never take an options parameter.

The second list is the looser one and therefore the easier to abuse: adding a
wire-writing method to it silences the rule-3 gate *and* the context-first gate
at once. Adding an entry there is an API decision, not a test fix — it needs the
same scrutiny as an entry in the first list.

**Exception — PARTIAL options (RFC 9394, approved at T10 / v1.0 freeze).**
`*PartialFetchOptions` and `*PartialSearchOptions` require a non-nil pointer
with `Range` set: the PARTIAL modifier has no sensible default range, so a nil
options pointer is invalid and is rejected locally. Optional companion fields
(`ReturnOptions`, future PARTIAL modifiers) remain on those structs once the
pointer is non-nil. Callers must pass `&PartialFetchOptions{Range: ...}` or
`&PartialSearchOptions{Range: ...}`; do not "fix" this by making nil mean a
magic default range.

**A test-support package inside a v1 module is still public API — T24,
2026-08-14.** `interop/definition` is scaffolding: nobody outside this repository
has a reason to import it, and `.github/scripts/apidiff.sh` excludes `/interop`
from the compatibility gate. Neither fact changes the rule. `Profile.Native`
shipped as `func(context.Context) (*NativeServer, error)`, and the pressure was
already recorded in the file that assigns it — a native profile cannot exercise
STARTTLS without a `TLSConfig` it has nowhere to put. It now takes a
`*NativeOptions`, empty today, exactly as the paragraph above prescribes. The
apidiff scope is a gate on us; it changes nothing a user of a module tagged v1
sees, and the versioning policy below already rules that an exclusion is not a
licence.

Separate options types when commands already have different policy. The server's
`GetMetadataOptions` carries depth and size limits; `SetMetadataOptions` is
independent and empty. `ACLOptions`, `QuotaOptions`, `LanguageOptions` and
`ComparatorOptions` remain shared, deliberately documented on each type: a
future command-specific field must name its command and be ignored by the
other methods. URLAUTH similarly has separate `GenURLAuthOptions`,
`URLFetchOptions` and `ResetURLAuthKeyOptions` after its pre-v1 correction.

Stored-message helpers follow the same rule. In particular
`message.Message.OpenBodySection` takes `*message.SectionOptions` for helper
policy. Its shared `imap.FetchItemBodySection` describes a wire request and
cannot carry server-only transformation policy. This replaces the T32 helper
exemption before the server freeze; its reader, size and error results remain.

## 4. Exported interfaces are a liability

Adding a method to an exported interface breaks every external implementer.
Permitted exported interfaces are exactly:

- marker interfaces with an unexported method (rule 1), which external code
  cannot implement, so they are safe to extend;
- interfaces the standard library already defines (`io.Reader`, etc.).

Everything else — notably "backend" and "handler" abstractions — is expressed as
a struct of function fields:

```go
type UnilateralDataHandler struct {
    Exists   func(numMessages uint32)
    Expunge  func(seqNum uint32)
    Recent   func(numRecent uint32)
    Fetch    func(data *imap.FetchMessageData)
    Vanished func(data VanishedData) // QRESYNC; additive, not a break
    // A new unsolicited-response RFC adds a field here. Not a break.
}
```

Server diagnostics follow the same rule: `imapserver.Options.OnError` is a
function field receiving a guarded `ServerEvent`, with an open string
`ServerEventKind`. New diagnostic kinds and event fields are additive. The
callback runs serially outside connection loops and locks; delivery is bounded
and best effort, with overflow counts on subsequent events. Server shutdown
does not wait for callbacks, so callback code may initiate shutdown. This is an
application of rules 1, 4 and 7, with no new interface or error type. (#139)

### The hard case: a server backend — approved by the human, 2026-08-05

The server framework's backend is the worst instance of this rule in the
library, and `docs/SERVER-DESIGN.md` §2 answers it with something that is *not*
a function struct. Summarised here because it is an approved amendment to this
rule rather than a plain application of it:

- **A function struct is the wrong shape** for the primary abstraction. IMAP
  backends are stateful and hierarchical (`Backend` → `Session` → `SelectedMailbox`), so
  a flat struct forces every backend to reimplement session plumbing by closure;
  there is no compile-time completeness check; and the nine extensions that
  already want method groups take it to ~60 nilable fields.
- **The proposal is a small mandatory interface set plus optional capability
  interfaces discovered by type assertion.** This does not violate the rule's
  *reason*: a new RFC never adds a method to an existing interface, it adds a new
  single-purpose one. External implementers keep compiling.
- **It needs a gate, not a promise.** The proposed rule is *"a new extension may
  add a new optional interface; it may never add a method to an existing one"*,
  enforced by a golden test over `imapserver`'s interface method sets — the same
  mechanism rules 2, 3, 6 and 7 already have. §3 of this document is the standing
  reminder of what happens when a rule has no gate.
- **Backend→client updates stay a function struct**, exactly like
  `UnilateralDataHandler`, because that direction has the same growth pressure
  and the rule as written is right for it.

`SERVER-DESIGN.md` was approved by the human on 2026-08-05. v1.0 was tagged on
2026-08-06 after T17 completed, so `imapserver` implementation tasks T18–T25
may proceed — see `docs/tasks/BOARD.md`.

## 5. A single error type

```go
type Error struct {
    Type     ErrorType    // NO, BAD, BYE, protocol violation, ...
    Code     ResponseCode // e.g. "AUTHENTICATIONFAILED", "OVERQUOTA", "TRYCREATE"
    CodeArgs string       // raw response-code arguments
    Text     string
    Tag      string
    Err      error        // optional underlying protocol/parser cause
}
```

`ResponseCode` is a `string`-backed named type, **not** an enum — RFC 5530 alone
added ~20 codes and more arrive continuously. Named constants are provided for
known codes; unknown codes pass through as-is rather than being flattened to
"unknown", which would be data loss.

Callers match with `errors.As` and compare `Code`. No per-extension error types.

### Client-local response codes

`imapclient.CodeNoCompatibleAuthMechanism` is a synthetic local code, carried
by the existing `*imap.Error` with `ErrorTypeProtocol` when automatic SASL
selection exhausts the advertised compatible mechanisms before writing. Its
constant belongs to the client because it describes a client observation,
not shared wire vocabulary. Callers match both Type and Code; a remote NO/BAD
with the same token must not authorize a fallback. Future SASL mechanisms can
then be added without copying their registry into each caller. This adds no
error type or closed set, and does not relax transport or credential checks.

## 6. internal/ never leaks

The wire codec must not appear in any exported signature — not as a parameter,
return value, embedded field, or opaque handle. The moment it does, the parser is
frozen forever. This is enforced by a test that reflects over the public API
(`api_surface_test.go`, task T14).

## 7. Struct literal safety

Public structs that callers construct are documented as keyed-literal-only, and
the API-surface test rejects adding a field to a struct that lacks that doc
comment. Public structs that only *we* construct are safe.

An unexported `_ struct{}` field enforces mechanically what the doc comment only
asks for: it makes an unkeyed literal fail to compile. Adding one is itself a
breaking change — it invalidates any unkeyed literal already written — so it can
only be done before v1.0. After the tag, the doc comment is all we have.

Comparability is also part of the compatibility promise. An exported struct
that is comparable today must remain usable as a map key and with `==`.
Do not add a slice, map or function field directly to it. A pointer to a richer
policy or result value can carry those fields while preserving comparability.
The struct-literal guard does not protect this property; apidiff checks it.

**Rule.** Every exported struct in `package imap` carries the `_ struct{}`
guard. Exceptions are listed here, each with a reason.

Stating it as a rule rather than as a list of structs is deliberate. T17 first
guarded a hand-picked seven and got the selection backwards on every axis that
matters: it guarded `FetchDataRaw`, which callers only ever receive, and left
unguarded the thirteen `Search*` criteria structs — the smallest and most
caller-constructed types in the library, where `imap.SearchString{imap.SearchKeyFrom, "x"}`
is the literal someone actually writes — along with the five `FetchItem*`
request structs, one of which had already grown a field from RFC 8970's `LAZY`
modifier, and the five `BodyStructure` concrete types that the message-analysis
generator constructs. A judgement call per struct is a judgement call that will
be got wrong; the rule is not.

**Exceptions.**

- `NumRange[N]` — a range is exactly a start and a stop. A third field would
  change what "range" means rather than extend it, so the growth this rule
  guards against cannot occur, and `NumRange[SeqNum]{1, 5}` stays idiomatic.
  Its doc comment records the exception at the declaration.

`SectionPartial` was considered as a second exception, on the argument that
RFC 3501 §6.4.5 fixes its `Offset`/`Size` shape, and rejected: its own doc
comment already promised that fields may be added, which is incompatible with
inviting unkeyed literals.

## 8. Presence is data, not an inference

**Rule.** When the absence of a value is a legal protocol state, the type
carries an explicit exported presence field. Presence is not inferred from a
zero value, and is not exposed only through a derived accessor.

The reason is directional. A *decoder* may soundly infer absence from a zero,
because it knows what the wire cannot carry: UIDVALIDITY is never zero, a
message number is an `nz-number`. A *producer* holding a value it did not decode
has no such knowledge, and cannot distinguish "this item is absent", which is
frequently a legal and meaningful answer, from "I have not filled this in yet".
A vocabulary type shared by both directions must therefore state presence rather
than encode it in a sentinel.

A derived accessor — `func (d *T) Received() bool { return d.UIDValidity != 0 }`
— is the worse form of the same defect, because it makes the state readable by
anyone and settable only by the declaring package. It also constrains where the
type can live: Go forbids declaring a method on a non-local type, so when a type
moves to `package imap` and leaves an alias behind, the accessor must move with
it. It cannot stay in the package the callers are in. That is fine for a
genuinely shared predicate and wrong for one that hides state, which is why the
field is the answer and the accessor is not.

Precedents: `imap.AppendData.HasUID` and `imap.CopyData.HasUIDs` (T17, replacing
a `Received()` accessor), `imap.MultiAppendData.HasUIDs`,
`imap.FetchDataBodySection.HasOrigin`, `imap.ESearchData.HasMin` /
`HasMax` / `HasCount` / `HasAll` / `HasModSeq`,
`imap.MessageLimitPartial.HasLowestUID`, `imap.InProgressData.HasProgress` /
`HasGoal`.

**Scope, stated precisely.** The rule is about states the protocol distinguishes
from a present zero, not about every numeric field. Where the wire itself cannot
carry the zero, a zero *is* the absence marker and no companion field is needed:
`MailboxStatus.UIDNext`, `MailboxStatus.Unseen`,
`MailboxStatus.HighestModSeq`, `ListData.Delimiter` and
`NamespaceDescriptor.Delimiter` are all correct as they stand, and each says so
in its doc comment. The test is whether a *producer* could ever need to mean
"present, and zero".

## 9. A field one direction cannot fill belongs to that direction

**Rule.** A field that only the client, or only the server, can meaningfully
produce does not belong on a type in `package imap`. Put the shared state in the
`imap` type and let the one-sided observation live on the consumer's own type,
which embeds it.

`package imap` is the vocabulary both directions speak. A field one of the two
can never fill is not vocabulary; it is evidence that the type has the wrong
semantic boundary. Documenting it as "the server always leaves this false" is
not a fix, because the field is then permanent: after v1.0 the only remedy is a
second type carried alongside the first for ever.

The shape is an embedded struct, which keeps every field read and method call
working through promotion and costs only the spelling of a keyed literal:

```go
// package imap — what both directions can express
type MailboxStatus struct { Mailbox string; UIDValidity uint32; /* ... */ }

// imapclient — plus what only a decoder can observe
type MailboxStatus struct {
    imap.MailboxStatus
    UIDValidityChanged bool // derived by comparing against this client's cache
    _                  struct{}
}
```

Applied four times by T17: `MailboxStatus.UIDValidityChanged`,
`SortData.Emulated`, `IDData.Received` and `ESearchData.Emulated`. The last was
initially argued to be exempt because "no server-facing contract names it"; that
was wrong on inspection, since `imap.MultiSearchResult.Data` holds an
`ESearchData` by value. **Reachability is transitive** — check what embeds the
type, not only what names it directly.

Where such a split would strand an exported helper that takes the type, move the
helper onto the `imap` type as a **value-receiver method** rather than choosing
between the two spellings: promotion then reaches it from the wrapper, and a
value receiver reaches it from a non-addressable field. That is how
`imapclient.ParsePartialSearchData` became `imap.ESearchData.Partial`.

**Scope: wire data the framework declines to write is still vocabulary** —
recorded by T29, 2026-10-14. Rule 9 is about observations with no wire form:
comparisons against a cache, emulation, receipt markers. A field for wire data
that a correct server could send belongs in `package imap`, even when the
`imapserver` framework declines to write it from backend results. That refusal
is framework policy and can change without touching the root type. Precedents:

- `FetchDataRaw`, refused because it cannot be bounded;
- `ListData.OldName`, written only where what was negotiated gives it meaning;
- `ListData.Extended`, never written, because unknown items cannot be gated on
  what the client asked for.

The test is whether a correct server, given the data, could put it on the wire.

## Versioning policy

- **v0.x** until every task in the board's M0–M4 milestones is complete and the
  required native interoperability acceptance matrices are green. Harness tiers
  describe execution expense, not release priority. Breaking changes allowed,
  documented in `CHANGELOG.md`.
- **v1.0** freezes the exported API. After it: additive changes only.
- **Documented behaviour is frozen too** — recorded by T29, 2026-10-14.
  `apidiff` sees signatures, not behaviour, and a default documented in v1 is
  part of the promise. If one is judged wrong after v1.0, it gets an additive
  opt-in on the existing options struct, and the flip is recorded under "v2
  candidates" in `docs/ROADMAP.md`. The server resource-limit exception below
  is deliberately narrower than this general rule. First exercised by
  `imapclient.AuthenticateOptions.CredentialKind`: unset, `Authenticate` can
  still send a password as a bearer token, as v1 documents.
- Removal requires a deprecation notice for at least two minor releases, and
  never lands before v2.
- CI runs `golang.org/x/exp/cmd/apidiff` against the previous tag on every PR,
  per module. Against a v1 baseline a detected incompatible change fails the
  build; against a v0 baseline it posts the diff as a comment so the break is
  deliberate rather than accidental. T15 wired the gate up as an exit criterion
  of M4; the review in the next section still applies to what it cannot see.

  **`apidiff` cannot see type-alias identity.** It identifies a named type by
  its defining package, so relocating a type to another package and leaving
  `type T = other.T` behind — which is source-compatible, and is the technique
  the standard library used for `context.Context` — is reported as
  `T: changed from T to other.T`, with both sides of the line naming the same
  type. A minimal two-package control reproduces it exactly. When the gate flags
  a move of that shape, discharge it by compiling a consumer written against the
  old spelling; do not trust the tool, and do not silently override it. T17 moved
  ~50 symbols this way and every one of them was reported.

  The alias is permanent. Deleting `type T = other.T` breaks every caller still
  holding the old spelling, and the removal policy above applies to an alias
  exactly as it applies to any other exported symbol — a deprecation notice for
  at least two minor releases, never before v2.
- Go version floor: the two most recent major Go releases.

### Exception: `imapserver` outside the v1 promise — CLOSED

**Status: closed on 2026-10-23 with `imapserver/v1.3.1`.** All three exit
criteria below were met, with the evidence on #54. The server module is now
under the v1 promise above, like the root module, and both share one version
number (`RELEASING.md`). The text below records the exception as it was
approved.

**Approved by the human on 2026-08-05, as part of approving
`docs/SERVER-DESIGN.md` §9. The v1.0 prerequisite was satisfied on 2026-08-06;
execution of the nested-module release model remained T25's.**

The policy above says "v1.0 freezes the exported API" without qualifying by
package. Taken literally, `imapserver` inherits the freeze the moment it lands —
which would freeze the backend abstraction, the hardest API in this library, on
its first commit, before a single third-party backend has been written against
it. That is the failure this project exists to avoid, relocated one layer up.

**The proposal is a nested module:** `imapserver` gets its own `go.mod` and is
versioned v0.x independently while the root module is v1.x.

An earlier revision proposed the opposite — keeping `imapserver` in this module
with a carve-out enforced by scoping the `apidiff` gate — and that was wrong.
An `apidiff` scope is a gate on *us*; it changes nothing a user sees. Someone
importing a package from a module tagged v1 reasonably expects it not to break,
and Go's compatibility guidance is built on that expectation. No CI
configuration resets it, and a doc comment claiming the package is exempt is a
promise, which is the mechanism this document distrusts everywhere else.

The nested module's costs are real but operational: two tags per release,
explicit version coordination, and a deliberate bump of the root-module
dependency. Two objections raised against it do not survive contact:

- *Development ergonomics.* Go workspaces (`go.work`) exist to develop
  interdependent modules in one repository without committing `replace`
  directives.
- *The `go.sum` entry.* The zero-dependency rule exists because a `go.sum` entry
  is a stability liability **we do not control**. A self-referential entry on our
  own module is one we control entirely, so this is a narrow, well-founded
  exception rather than a hole in the policy.

Fallback, if the nested module proves unworkable in practice: same-module with a
documented stability exception — needing its own separate approval.

Per `CLAUDE.md`, this needed explicit written approval from the human before it
became real, and it has that approval now. `imapserver/go.mod` and the root
`go.work` are T25's to create, at v1.0.

#### When the exception ends — APPROVED, MET

**Status: approved by the human on 2026-10-15** as milestone M7
(`docs/ROADMAP.md`). **Met on 2026-10-23:** Maildir is the second backend,
`imapserver/v0.5.0` and `v0.6.0` are the two quiet releases, and the two full
reviews were recorded on #54. T33's final check before the tag found no break.

`imapserver` may be tagged v1, and so come under the v1 promise, only when
all three of these hold:

1. **A second backend.** T32's persistent Maildir backend, built only from
   the exported API and its documentation, passes `backendtest` and server
   interop.
2. **Two quiet releases.** Two consecutive `imapserver` minor releases, the
   first at or after the one containing T32 and the fixes approved by the
   second full review. Every release from the first through the second minor,
   patches included, has no incompatible change in `apidiff` and no BREAKING entry
   in `CHANGELOG.md`, including behaviour changes. Each counted minor must
   contain a server-module change beyond a root dependency bump; a release
   cut only to advance the count does not count. Any break restarts the
   window.
3. **Full reviews.** An `api-guardian` review of the whole server surface,
   with its findings resolved, followed by a second full review of the
   integrated corrections before the release window: T33. The human
   explicitly requested this second pass on 2026-10-19. It covers every
   exported symbol and documented behavioural contract in all five public
   server packages on one candidate commit, including unchanged API. Record
   that commit, coverage, evidence and verdict on #54; a diff review alone
   does not satisfy this gate.

Feature completeness is deliberately not a criterion. The server was
feature-complete at M6 and still broke compatibility twice afterwards. The
exception waits for evidence that the contract holds for a persistent
backend built only from the exported API and its documentation. T32 first
adds public message helpers, then uses them alongside the memory backend;
T33 reviews both new packages before the release window.

#### Why the whole server API was reviewed, and more than once

**The rationale behind criterion 3** (#212). What was reviewed is in
`tasks/T33-imapserver-v1.md`, and the evidence is on #54.

**A backend author implements this API; a client user only calls it.** Under
v1 an existing interface can neither gain nor lose a method, and a documented
obligation cannot become stricter. A released backend would otherwise stop
compiling, or start failing without a compile error. The signature is the
smaller half of that promise. What a method must do, when it is called, what a
default is and what an advertised capability claims all freeze with it.

**No automatic gate sees that half.** `apidiff` compares signatures. The tests
in section 10 check that extensions attach in the right shape. `backendtest`
checks backends against the contract as written. None of them can tell that the
contract itself is wrong. Two findings show it, both compiling and passing
every gate:

- `SelectedMailbox.Status` was a mandatory method that the framework never
  called (#119). Within v1 it could not have been removed.
- `MessageLimitSession` described mailbox size and retention, while RFC 9738
  limits the messages one command processes. The name matched the RFC and the
  meaning did not. It was removed before v1, and #194 tracks the real feature.

**The unit of review is the whole surface, not a diff.** A diff review asks
whether a change is right, not whether what was already there may be frozen.
`SelectedMailbox.Status` was such a case: nothing was changing it.

**Corrections get the same full scope,** because a correction can break
something it does not touch. Each round found defects of a kind only v0.x could
still fix:

| Full review | Candidate | Example of a blocking finding |
|---|---|---|
| First, 2026-10-18 | `4d1c270` | MULTIAPPEND was advertised for every backend, without the all-or-nothing behaviour RFC 3502 requires (#121) |
| Second, 2026-10-20 | `2530168` | IMAP4rev2 was advertised without asking the backend for STATUS DELETED (#176) |
| Third, 2026-10-20 | `882e393` | The correction for QUOTA (#177) obliged backends to report DELETED-STORAGE in kibibytes, while RFC 9208's fallback for it counts octets |

The third row is the argument for repeating the review: the defect came in with
a correction. The independent review that followed found the
`MessageLimitSession` case above.

**What this does not claim.** The reviews lower the chance of freezing a
mistake; they do not prove there is none. That is why criteria 1 and 2 stand
beside this one: a second backend built only from the public API, and two
releases in which nothing had to break.

**What carries over to v1.** `apidiff` now blocks incompatible signatures in
both modules. It still does not see behaviour, so a change to what an exported
symbol documents needs an `api-guardian` review even when `apidiff` is clean.

## 10. The `imapserver` enforcement gates — added by T23, 2026-08-13

Three mechanical gates in `imapserver/capability_test.go` enforce the rules above
for the server framework. They are recorded here because a gate that lives only
in a test file is a gate the next task deletes as a test failure rather than
recognising as an API decision — which is exactly the history section 3 records
about the options-struct rule.

**The interface method-set gate.** `TestBackendInterfaceMethodSets` compares a
hand-written map of every exported interface against an AST scan of the package.
Adding a method to an existing interface, adding an interface, or removing one
all fail it. The map is meant to be edited deliberately: the diff to that literal
is the record of what the API grew.

**The struct guard.** `TestGrowableConfigurationStructsAreGuarded` requires
`_ struct{}` on every exported struct in `imapserver`, walking the package rather
than iterating a list — section 7's point is that the rule is not a judgement
call, and a list makes it one again. Framework-constructed types are exempt
through `unguardedByDesign`, which carries a one-line reason each and is checked
in both directions so a stale exemption fails too.

**The feature-binding gate.** Every field on an `imapserver` options struct that
is not part of the rev1 baseline carries an `imapfeature:"<id>"` tag naming the
feature that activates it, and `TestExtensionOptionFieldsHaveFeatureBinding`
fails on a missing or unknown binding. The framework populates such a field only
when its feature is active for the session, so the pairing between "capability
advertised" and "option field set" is executed rather than remembered. Without
it, a field added for a new RFC is silently ignored by an older backend and the
server claims a capability it does not honour.

### Capability witnesses

A capability whose behaviour the backend must implement is advertised only when
the backend witnesses it. `imapserver` has two witness styles and the choice
between them is not stylistic:

- **`CapabilitySupport`** — `SupportsCapability(ctx, name, options) bool`, keyed
  by the wire token. Use it where support is spread across data the backend
  returns and no type can see it: CHILDREN, SAVEDATE, WITHIN, CONDSTORE. A
  future RFC is then a new *token*, which is a data change rather than a type
  change — rule 1 applied to the witness layer. The context is the connection
  or command lifetime; nil options select the defaults.
- **A structural check** that the session or selected mailbox implements the
  optional interface. Use it where the interface *is* the whole of the support:
  QUOTA, ACL, METADATA. A forwarding wrapper or a partial implementation
  must additionally withdraw any unsupported tokens through the opt-in filter
  below.

Every extension command handler calls `requireCapability` before doing any work,
whichever witness its capability uses. Holding an optional interface is not
consent to advertise it.

### Resolved content carries size and ownership — added 2026-10-19

`URLAuthSession.FetchURLAuth` returns guarded `URLFetchResult`, so later URLFETCH
metadata can grow without replacing its return signature. A nil result means
unresolved. A non-nil result supplies an owned Body that the framework closes
exactly once, including when returned with an error. Size is exact when HasSize
is set, including a known empty body; otherwise bounded disk staging measures
it. A known-size stream failure after literal framing invalidates the connection
rather than attempting to continue with a mismatched byte count.

`Limits.MaxLiteralBytes` bounds individual input literals and aggregate APPEND
and URLFETCH payloads per command. CATENATE stages parts on disk with this bound;
URLFETCH streams known sizes and bounds staging of unknown ones. Refusal drains
remaining client literals without resolving more URLs. These pre-v1 changes
correct the previous unbounded buffering and are recorded as breaking behaviour.
The owner-approved limits policy (#124) permits a minor release to retune
`imapserver.Limits` default values. Every such change must be called out in the
changelog. An application needing stable limits must set positive values
explicitly. This exception covers resource-limit defaults only: the meaning of
explicit values and sentinel values, other options defaults, and backend
obligations remain under the general documented-behaviour promise.
`MaxLiteralBytes` defaults to 32 MiB; non-positive `MaxCommands` means unlimited.
`MaxConnections` and `MaxConnectionsPerIP` use zero for the documented default
and negative values for unlimited. All remaining non-positive fields select
their documented defaults; retained queues, sizes and timeouts remain bounded.

### Maildir format compatibility — approved 2026-10-20 (#180)

A v1 minor release may introduce a forward-only Maildir format migration.
Migration must preserve mailbox/message identities and unknown fields at the
supported record boundaries, recover prepared older journals, and retain
refusal of unsupported newer versions rather than risk stale or corrupt data.
Every format bump must identify the new version and migration/rollback effects
in the changelog. These documented migrations are compatible for the stability
window; downgrade compatibility is not promised. To roll back to an older
reader, restore a complete backup made before migration with the backend closed.
This exception does not permit identity resets, data loss or silently dropping
unknown fields.

### Atomic batches require an explicit backend contract — added 2026-10-19

`MultiAppendSession.MultiAppend` receives the whole command's messages through
borrowed readers and returns the shared `imap.MultiAppendData`. Each guarded
`AppendMessage` carries per-message flags, date and declared-size presence;
`MultiAppendOptions` carries command-wide mutation origin and future settings.
The optional interface promises all-or-nothing storage and one atomic update
batch. Its absence withdraws MULTIAPPEND; the framework never simulates the
operation with repeated `Session.Append` calls. This corrects the pre-v1
advertisement, deliberately recorded as breaking behaviour in CHANGELOG.md.

The framework stages a complete APPEND command to a temporary file before any
backend call, even for one message: the command's shape and later failures are
not known until every literal and its terminator are consumed. Backends still
read streams, but are called after staging rather than while the client sends.
Cancellation and parse/zero-length failures discard staged data. Memory
implements the atomic contract. Maildir's existing journal recovers by rolling
forward after a prepared commit failure; it does not implement this stricter
rollback contract and therefore does not advertise MULTIAPPEND. This interface
adds no obligations to the mandatory Session method set.

### Capability withdrawal is a separate opt-in policy — added 2026-10-19

`CapabilityFilter.AllowCapability(ctx, name, options)` can withdraw a
backend-backed capability after its ordinary witnesses succeed; true never
grants support. The Session's filter answers alone when present, otherwise the
Backend's filter is used. Without either, the existing witness rules are
unchanged. The name is the upper-case descriptor token before a dynamic value
is appended, such as `APPENDLIMIT`; nil options select the defaults. A filter
that only suppresses specific tokens should return true for all other names.

Do not reinterpret false from `CapabilitySupport` as a veto of structural
support: existing implementations correctly return false for unfamiliar names,
including structural tokens. The new interface is what makes withdrawal an
explicit, additive opt-in. In particular a server-only metadata backend can
withdraw `METADATA`, retain `METADATA-SERVER`, and avoid promising mailbox
annotations or `LIST-METADATA`. Command gates enforce the remaining scope.

Withdrawal prunes dependent capabilities transitively. IMAP4REV2 also consults
the filter for its backend-backed incorporated members, even when a member is
not individually advertised in the current connection state. Framework-only
capabilities, including the routing token LIST-EXTENDED, are not filterable.
The filter does not change who evaluates a routing witness. Backend conformance
skips explicitly withdrawn optional behaviours, and still checks retained
server-scope metadata. Implementing a filter never changes the mandatory rev1
backend contract.

### A routing witness chooses who evaluates, not whether to advertise — added 2026-10-15

Some behaviour can neither be refused nor left to an unwitnessed backend. The
first case is RECURSIVEMATCH (RFC 5258 section 3.1). LIST-EXTENDED enables it,
RFC 5258 section 3 allows BAD only for options the server does not recognise,
and IMAP4rev2's LIST incorporates it. A server advertising either therefore
cannot answer it BAD. Before this rule, the framework handed it to every
backend, so one that ignored it answered wrongly.

**The rule: a token may *route* instead of gate. A routing token's true says
the backend evaluates a behaviour itself. Without it, the framework evaluates
the behaviour and the backend never sees the option.** It applies only where
all of these hold:

- The capability's advertisement is already decided by the framework alone.
  A routing token therefore never appears in `rev2Incorporated` or in any
  `RequiresBackend` witness. `TestRoutingTokensGateNothing` checks the
  token's own descriptor and `rev2Incorporated`. A gate on the token in some
  other descriptor is a closure the test cannot see, so review has to catch it.
- The behaviour cannot be refused once the capability is advertised.
- The framework's evaluation includes everything the backend itself returns
  for the same command without the option, and only adds to it. That
  condition, not "the framework could work it out", is what makes a backend
  without the witness correct rather than wrong. Where the evaluation has to
  decide something the backend would decide differently, such as how the
  reference is read, it says so, and only for what it adds.

**Whether a token gates or routes is fixed when the token is first released
and never changes.** Flipping it changes what false means for every released
backend, which is the silent break "Witness tokens are API" below describes.
CHILDREN, for instance, could be worked out from `List "*"`, but it has gated
since v0.1.0 and stays a gate.

For RECURSIVEMATCH the token is `"LIST-EXTENDED"`, the capability that enables
it. A backend witnessing it receives `ListOptions.SelectRecursiveMatch`. For
any other backend, `imapserver/ext_a_list_recursive.go` starts from the
backend's answer to the command without the option, then adds the parents of
the descendants that meet the base options. A base selection option the
evaluation does not handle is refused for such a backend, never passed on.
`TestListRecursiveMatchCoversBaseOptions` keeps the two lists level when RFC
5258 section 9.3 registers a new one. `backendtest` holds a backend that
claims the witness to the native semantics, and skips the case for one that
does not.

### An umbrella capability is witnessed by its members — added by T24, 2026-08-14

`IMAP4REV2` is not a capability a backend implements. It is a claim that every
behaviour RFC 9051 §1 folds in is implemented, which `SERVER-DESIGN.md` §1 calls
"a lie the client cannot detect" when it is not true — the client has no way to
ask which half it got.

T24 shipped it gated on atomic MOVE alone. A backend witnessing MOVE and nothing
else therefore advertised rev2 and was then held to `UID EXPUNGE`, `APPENDUID`,
`COPYUID`, `NAMESPACE` and an untagged `LIST` on `SELECT` it had never agreed to
produce. The api-guardian review of PR #7 demonstrated it against a backend built
to model a T23 third party, and it is the reason this section exists.

**The rule: an umbrella capability's witness is the conjunction of its members'
own witnesses, and the membership is a list, not a predicate.** `rev2Incorporated`
in `imapserver/capability.go` names the members; `witnessesRev2` asks each one's
own descriptor witness rather than repeating it, so a capability cannot be
witnessed one way for its own token and another way for the umbrella.

The list is what makes this survive rule 1. A future revision that incorporates
more extensions adds a token to a slice — a data change. A hand-written
conjunction would make it a code change, and the one thing we know about the next
revision is that nobody will remember to edit it. `TestRev2IncorporatedNamesResolve`
gates the list against the descriptor table, because an unresolvable name reads as
"needs no backend support" and so fails in the direction that advertises *more*.

**There is no pre-authentication special case, and adding one would undo this.**
The first version of the fix had one: it checked atomic MOVE alone before a
session existed, on the reasoning that a structural witness has nothing to assert
against yet. That reinstated the hand-written conjunction one path down, naming
exactly one member — so adding a token to `rev2Incorporated` would have changed
the greeting not at all, silently, which is the failure this section exists to
prevent.

Instead each witness decides for itself what it can say. The spoken ones answer
from the backend, which they can do in any state; the structural ones abstain,
matching `selectedImplements` and `supportsAtomicMove`, which already abstain
before a mailbox is selected for the same reason. So the greeting reflects every
witness that can answer, and the remainder is deferred rather than assumed. That
the deferral is safe rests on `ENABLE` consulting the derived set too: a backend
that loses `IMAP4REV2` on authentication can never have rev2 enabled against it,
which is the only place the advertisement has consequences.

The general rule: **a witness that cannot answer yet abstains; it does not answer
no.** A witness that answers no is believed in every state.

### Search keys and fetch items are gated too — added by T25, 2026-08-14

§10 says every extension *command* handler calls `requireCapability` before
doing any work. That is true, and it does not cover the two lists this document
spends the most words on. **A search key is not a command and a fetch item is
not a command**, so both classes reached the backend with no gate at all: a
backend witnessing nothing still received `FUZZY` and `MODSEQ`, from a server
that advertised neither `SEARCH=FUZZY` nor `CONDSTORE`.

While this repository owned both halves that was invisible and harmless. It
stops being either the moment `imapserver/v0.1.0` exists, because then there is
a population of backends compiled against a fixed set of criteria and items.
Branch (b) of the rule above explicitly does not apply to `imap.SearchCriteria`
or `imap.FetchItem`, so branch (a) is the only justification available — and
branch (a) requires the framework to *guarantee* a new member never reaches a
consumer that predates it, with a test enforcing it. No such mechanism existed;
the framework had no notion of which capability a criterion belonged to.

**The rule: the framework classifies every criterion and every fetch item, and
refuses what it cannot classify.** The tables live in
`imapserver/capability_keys.go` and are data, so RFC N+1 is a new row.
`TestEverySearchKeyAndFetchItemIsClassified` reads the marker-method
declarations in `package imap` and fails when one is missing from them, because
forgetting fails *open* — an unclassified key that nobody notices is one the
framework would hand to a backend ungated, which is the state this rule ends.

Classification is by value, not only by type. `imap.SearchDateKey` and the
other key types inside a criterion are open string sets: RFC 8514 added
SAVEDBEFORE, SAVEDON and SAVEDSINCE to `imap.SearchDate` without a new type.
Classifying `SearchDate` wholesale as baseline let those keys reach backends
that never witnessed SAVEDATE (third T33 review, B1). Every key constant is
therefore a row, unknown values are refused, and the same test discovers the
key types used by criterion fields and fails on any constant without a gate.
MVS makes this matter even without a server release: a newer root module can
add a key under a pinned `imapserver`.

Refusing rather than forwarding is the deliberate half. A key the framework
cannot name is one it cannot gate, and RFC 5257's `ANNOTATION` — the candidate
§10 nominates — is exactly the case: when `package imap` learns it, backends
compiled today start receiving it having witnessed nothing, and the realistic
failure is a permissive `default:` branch returning a silently empty result
rather than anything anyone would notice.

This also closed an advertisement gap of the T24 kind: `imapserver/memory`
evaluated `FUZZY` through the shared evaluator but never witnessed
`SEARCH=FUZZY`, so the key parsed, evaluated and returned results from a server
that never offered it.

### Witness tokens are API — the THREAD rename, recorded 2026-08-14

§10's witness rule makes the *token string* part of `CapabilitySupport`'s
contract: a backend witnesses `"CHILDREN"`, and the framework advertises
CHILDREN. Changing which token the framework asks for is therefore a breaking
change to every backend that spells the old one, and it breaks silently — the
capability simply stops being advertised.

T24 made one: THREAD moved from a bare `"THREAD"` witness to per-algorithm
`"THREAD=ORDEREDSUBJECT"` and `"THREAD=REFERENCES"`. **The change is correct** —
RFC 5256 defines no bare `THREAD` token, and per-algorithm witnesses are what let
a backend implement one algorithm and refuse the other rather than being forced to
claim both. It is recorded here because it is a token *removal*, which is the
breaking direction, and because the window in which it is free is exactly now:
`imapserver` has never been tagged, so the affected population is zero.

After the first `imapserver` v1 tag a rename of this kind needs the old token to
keep working alongside the new one. Before it, they are free and should be made deliberately.

### Resolved: `CapabilitySupport` context/options and MOVE witness — 2026-08-21

The two pre-v1 decisions recorded here were made immediately after v0.1.0,
while the compatibility window remained open:

- `SupportsCapability(name string) bool` became
  `SupportsCapability(ctx context.Context, name string, options
  *CapabilitySupportOptions) bool`. Capability derivation now threads the
  connection or command context through greetings, CAPABILITY, ENABLE,
  feature gates and extension-command gates. The empty guarded options struct
  gives future RFCs room to extend the query without another method break.
- `MoveSupport` was removed. `CapabilitySupport("MOVE")` is now the sole spoken
  witness for atomic MOVE, while `MoveMailbox` remains the structural witness
  once a mailbox is selected. `witnessesRev2` still consults MOVE's own
  descriptor, so the umbrella and standalone capability cannot drift.

Both changes are deliberately breaking in the `imapserver` v0.x module and are
named in `CHANGELOG.md`. A backend migrating from v0.1.0 adds the context and
options parameters to its capability witness, moves its `SupportsMove` answer
to the `"MOVE"` token, and retains `MoveMailbox` on selected handles.

### Additive root-package growth after v1.0 — exercised 2026-08-13

`imap.SearchFilter` was added to the frozen root package by T23, and it is worth
recording as the first exercise of the rule rather than leaving the next person
to wonder whether it was allowed.

**Adding a type to `package imap` is source-compatible and always permitted.
That is not the same as being safe, and the first draft of this section confused
the two.** Reshaping an existing type is breaking and still needs approval; that
half was never in doubt.

The half that was wrong: the original text argued a new `SearchCriteria`
implementation "adds a case that consumers may ignore — the interface is closed
by an unexported method, so no external type asserts exhaustively over it." The
premise is false. The interface being closed to *implementers* says nothing about
*consumers*, and this library has consumers that must switch over it
exhaustively: every `imapserver` backend receives an `imap.SearchCriteria` and
its only possible implementation is a type switch. A backend compiled before the
new type exists does not fail to compile. It falls to `default` and returns a
wrong answer — for SEARCH, a silently empty result indistinguishable from a
correct search that matched nothing.

That was not hypothetical. FILTER substitution was wired into SEARCH alone while
SORT, THREAD and ESEARCH passed the raw tree through, so the guarantee this
section rested on was already untrue when it was written.

#### The rule, restated

A new implementation of an open marker interface in `package imap` is permitted
when **either**:

- **(a) the framework guarantees it never reaches a consumer that predates it** —
  and the guarantee is written on the consumer-facing declaration, not only in
  the code that upholds it, *and* a test enforces it for every path that reaches
  a consumer; **or**
- **(b) no consumer switches exhaustively over the interface**, and the interface
  documents what a consumer does with an unrecognised case.

Adding an ordinary named type — a string-backed vocabulary, a struct nothing
type-switches over — is unconditionally additive. The condition applies to
implementations of open marker interfaces, which are the ones consumers discover
by type assertion.

**Branch (b) does not apply to `imap.SearchCriteria`, `imap.FetchItem`, or
STATUS items.** Each has exhaustive in-repo consumers — every `imapserver`
backend, and for search keys `internal/imapmessage` too — so a new
implementation of one may only be justified under (a). `SearchCriteria` is the
one the framework narrows: no `SearchFilter` and no `SearchSeqNum` reaches a
backend, at any nesting depth, on any command. `FetchItem` gets no such
narrowing, because a fetch item requests data only the backend holds; its
`# Consumers` paragraph therefore carries the whole contract, and an
unrecognised item must be an error rather than a silently omitted field.

This is stated by name because (b) is otherwise self-satisfying: the
`# Consumers` paragraph on `SearchCriteria` already documents the unrecognised
case, so an agent could cite (b), write no framework code and no test, and pass
the rule that was written to stop exactly that.

RFC 5257 (ANNOTATE) is the live test of this: it adds an `ANNOTATION` search key
*and* an `ANNOTATION` fetch item, so it stresses both lists at once.

Where (b) does apply, the documented fallback must have shipped in the release
the consumer surface froze in. A fallback documented after the fact protects
nobody already compiled — which is the population the rule exists for — so
retroactive documentation does not satisfy it.

Branch (a) names a test. Branch (b) cannot, which is a reason to prefer (a)
wherever both are available.

#### How `imap.SearchFilter` satisfies (a)

- The framework substitutes every `SearchFilter` for the criteria it names before
  any backend sees the tree, and refuses an undefined name with
  `UNDEFINED-FILTER` rather than matching nothing.
- The guarantee is stated on `SearchQuery.Criteria`, on
  `MultiSearchSession.MultiSearch` — the two places a backend receives criteria —
  and on `imap.SearchCriteria` itself, where a consumer of the shared vocabulary
  would look first. All three say the same thing, including where the
  `SearchSeqNum` half does *not* hold: MULTISEARCH searches several mailboxes, so
  there is no single selection to resolve sequence numbers against.
- `TestSearchQueryNormalisationGuarantee` drives SEARCH, SORT, THREAD and ESEARCH
  with a FILTER key, at the top level and nested under `FUZZY`, `NOT` and `OR`,
  and asserts the substituted answer. It was verified to fail before each fix,
  not merely to pass after it.
- `TestSearchCriteriaContainersAreTraversed` reads the type declarations in
  `package imap` and fails if a search key that holds other search keys is not
  handled by the framework's single traversal helper.

That last gate exists because the first version of this section was wrong in
practice as well as in theory. Substitution was a hand-maintained list of
container node types that omitted `imap.SearchFuzzy` — a container this library
already shipped, parsed and advertised — so `SEARCH FUZZY FILTER "x"` delivered
an unsubstituted `SearchFilter` to the backend and skipped the FILTERS
capability check with it. A second, separate traversal for UID normalisation did
handle it, and nothing compared the two. **A guarantee maintained by hand in two
places is not a guarantee**; branch (a) is only worth anything when a test reads
the declarations rather than trusting a list.

Also true, and still worth recording: it is a new type rather than a change to
one; it satisfies an existing interface, so no signature moved; it closed a gap
the client's FILTERS work had already escalated; and `internal/imapmessage`'s
criterion-coverage gate was extended to express "this criterion must fail to
evaluate" rather than exempted.

#### How `imap.SearchUIDBound` satisfies (a) — 2026-12-26 (#194)

UIDAFTER and UIDBEFORE (RFC 9738 section 3.2) name a UID range, so the
framework rewrites them as `SearchUID` before any backend sees the tree. The
guarantee is stated in the same three places as for `SearchFilter`.
`TestUIDBoundKeysNeverReachTheBackend` drives SEARCH, SORT, THREAD, ESEARCH on
the selection and ESEARCH on named mailboxes. It gives each of them both keys,
at the top level, under `NOT`, `OR` and `FUZZY`, and inside a filter the backend
returns. `NewSearchQuery` performs the same rewrite.
`TestEveryUIDBoundKeyIsRewritten` fails if a key is accepted without a rewrite.

#### The next one

RFC 5257 (ANNOTATE) adds an `ANNOTATION` search key — the identical shape, on the
deferred rows of `docs/RFC-COVERAGE.md`. It will arrive with the same reasoning
available to it, so the conditions above are what it must be held to, not the
precedent that "T23 added one, so this is fine."

A future extension needing a root-package *reshape* remains a different question
and still needs the human's approval.

### Shared client/server vocabulary belongs in `package imap` — decided 2026-08-13

T23 gave `imapserver` its own NOTIFY event and specifier vocabulary while
`imapclient` already had one. The two disagreed: the client canonicalised events
as `MessageNew`, the server upper-cased them to `MESSAGENEW`, and both declared a
`NotifyMailboxSpecifier` with the same seven constants. `imapclient.NotifyMailboxes`
was the MAILBOXES *constant*; `imapserver.NotifyMailboxes` was a watch-group
*struct*.

Nothing failed. Both packages compiled, both test suites were green, and a backend
author comparing an event against the constant from the wrong package would simply
have matched nothing — a NOTIFY registration that silently never fires, which the
client reads as "nothing has changed".

**The vocabulary moved to `package imap`** (`notify.go`) and the server dropped
its copies. This is the layering rule in CLAUDE.md applied rather than restated:
the root package is "the shared vocabulary, which is what lets the future server
framework reuse it without an API break."

The spelling adopted is the client's, because `imapclient` is frozen at v1.0 and
its constant values can never move, while `imapserver` is pre-1.0 and its still
can. Deferring would have meant changing released values later or keeping both
spellings permanently.

#### Values were unified; type identity was not

The obvious move — alias `imapclient.NotifyEventName` to `imap.NotifyEventName` —
was tried and backed out. It is invisible to realistic callers: an alias is the
same type, so assignment, constant comparison, `NotifyFilter` construction and
dynamic type assertion through an interface all behave identically, verified
against a consumer written to the v1.0 surface. But it changes type identity, and
`apidiff` correctly reports sixteen symbols as incompatible.

Overriding the gate was available — the policy allows it with a human decision
and a CHANGELOG entry — and was declined. **The gate's value is that it is not
argued with.** This would have been the first post-v1.0 enforcement, and
establishing at the first opportunity that a sufficiently good argument moves it
would have cost more than the duplication saves.

Instead `imapclient` keeps its own defined types and derives their constant
*values* from the root constants by constant conversion:

```go
const NotifyEventMessageNew NotifyEventName = NotifyEventName(imap.NotifyEventMessageNew)
```

This is a compile-time constant, so the two definitions cannot drift in *value*.
`TestNotifyVocabularyMirrorsRootPackage` covers the other axis — a later RFC
registering an event would otherwise add a constant to `package imap` and leave
`imapclient` silently without one, with a green build. And
`apidiff` reports no change to `imapclient` at all. The divergence that caused the bug is gone; only the redundant type identity
remains.

An earlier draft justified that by claiming a value never crosses from one
package's type to the other's in a single program. That is false, and worth
correcting rather than quietly deleting: a proxy or a migration tool built on
both halves of this module — a shape the nested-module design invites — parses a
client's NOTIFY with `imapserver` and reissues it upstream with `imapclient`,
crossing the two types in one call chain. The real justification is smaller and
holds: both are string-backed, so the crossing costs one conversion and loses
nothing.

Collapsing the identities is an `imapclient` v2 change. It is not urgent, because
the values can no longer diverge.

#### Registry accessors — a precedent, with a limit

`imap.NotifyEventNames()` and `imap.NotifyMailboxSpecifiers()` were added
alongside the vocabulary. They are the first package-level "known values"
accessors in the root package, and the first new *functions* added to it after
v1.0, so the precedent needs stating rather than inferring.

They earn their place: three consumers each kept a hand-written copy of the same
list, which is how the two vocabularies drifted apart to begin with. A later RFC
registering an event adds it once.

**The limit is that a registry is not a validity test.** These sets are open by
declaration, so absence from the list means "not known to this release", never
"invalid". A consumer that rejects a name for being absent starts *accepting* it
the day the library is upgraded, before anything implements it — which for NOTIFY
is a watch that never fires and reads to the client as a quiet mailbox. Reject a
name because you cannot serve it, which is a statement about your own code.
`imapserver/memory` shows the split: it consults the registry to decide whether a
specifier is in the grammar at all (a syntax error if not) and its own list to
decide whether it serves it (`NO [BADEVENT]` if not).

An accessor is therefore justified only where a *shared spelling* is the thing
being protected. It is not a licence for `imap.FetchItems()` or
`imap.CapabilityNames()`: those sets are open precisely so that callers may name
what this library does not model, and a list of them invites the membership test
that rule 1 exists to prevent.

The general rule: **a string-backed name set that both the client and the server
must spell identically goes in `package imap` from the start**, not in whichever
package implements it first. Retrofitting the values is cheap; retrofitting the
identity is not.

## Reviewing against this document

The `api-guardian` agent (`.claude/agents/api-guardian.md`) reviews every diff
that touches an exported symbol. Its single question is the one from CLAUDE.md:
*can the next RFC be added without breaking this?* It has authority to reject a
functionally correct change.

### BINARY fetch is an independent backend witness — added 2026-10-19

`CapabilitySupport` recognises the backend-only token `BINARY-FETCH`. It is
never advertised on the wire and is separate from full `BINARY`, which also
claims literal8 APPEND. IMAP4REV2 requires the fetch-only witness alongside its
other incorporated behaviours. The same session-over-backend precedence applies.
`CapabilityFilter` filters wire capabilities, not this backend-only witness;
withdrawing full BINARY therefore does not withdraw the incorporated fetch half.

`message.Message.OpenBinarySection` and guarded `message.BinarySectionOptions`
provide a shared, context-bound decoder for both reference backends. Exact
length measurement scans the body before opening the returned stream, using
bounded buffers. Partial ranges apply after CTE decoding and text CRLF
conversion; an empty section retains the message headers. Containers are
rejected, unknown or malformed CTEs return UNKNOWN-CTE, and source I/O errors
retain their identity. Source ownership and lifetime match OpenBodySection.
The helper adds no backend interface requirement. (#126)

### STATUS and quota witnesses — added 2026-10-20 (#176–#179)

`STATUS-DELETED` is a backend-only witness required by IMAP4REV2, like
`BINARY-FETCH`: it promises STATUS DELETED for selected and unselected mailboxes
and is never advertised or passed to CapabilityFilter. RFC 9051 Appendix E
items 2–3 are covered by the incorporated witnesses plus framework handling;
SIZE and DELETED each have an explicit backend witness.

STATUS and LIST-STATUS requests are classified before reaching a backend.
Unknown items and items outside the enabled revision's baseline and advertised
capabilities receive BAD, including RECENT in rev2. NOTIFY has no client STATUS-item list; its outgoing
STATUS data is projected onto the same negotiated item set.

Registered `QUOTA=RES-*` resources use the existing spoken CapabilitySupport
mechanism, with one descriptor row per resource. New registrations add rows;
no session interface changes. CapabilityFilter applies to each wire token.
Bare QUOTA remains RFC 2087 for a QuotaSession declaring no resources.
QUOTASET additionally requires at least one unfiltered resource token.
RES-STORAGE promises STATUS DELETED-STORAGE; RES-MESSAGE promises DELETED.
GetMetadataOptions carries only depth: the framework always applies MAXSIZE
and computes LONGENTRIES from unfiltered values returned by the backend.

### RECENT selection ownership and source-route preservation (#160, #165)

`UpdateRecent{NumRecent}` extends the existing closed-to-external-types update
vocabulary without adding a method to any exported interface. Its absolute count
belongs to the receiving selection and follows additions/removals in the same
revision batch. Reference backends persist pending state until a read-write
selection claims it; EXAMINE does not consume it. A backend must tailor FETCH,
STORE and update flags to each selection, and must not store `\Recent` as a
client-controlled permanent flag. The framework suppresses RECENT counts and
flags in rev2. Pending claims in old Maildir records without explicit recent
state are conservatively treated as recent on first read.

`imap.Address.SourceRoute` is an additive field on an already guarded root
struct, preserving the fourth ENVELOPE address component. The root module must
be released before a standalone server release consumes these codec/helper
corrections, following the existing root-before-server release gate. No root
signature or existing backend interface changes.

For `message.Metadata`, nil private and shared per-entry clock maps select
RFC 7162's single-clock model for `/flags/` MODSEQ queries. Non-nil maps preserve
entry-specific behavior, including zero for an absent entry.

### T33 publication and resource contracts — 2026-10-21 (#54, #196)

Before the release window, `UpdateBatch` and `Updater.Push` explicitly require
synchronous publication to every attached updater before a mutation returns,
including commits followed by errors. STATUS/SELECT visibility is fenced behind
publication, including external commits. This is a **BREAKING pre-v1 backend
duty**, previously relied on by the framework but absent from its written
contract. A backend using a late change feed must add a publication fence.
`backendtest.Run` checks the call boundary for APPEND, COPY, STORE, EXPUNGE and MOVE
against both the mutating selection and a bystander. Both reference backends
already serialize publication with commit visibility. `WriteExpunge` reports a
UID; the ordered update batch supplies its later wire response.

`Limits.MaxQueuedUpdateBytes` bounds undrained backlog and permits the budget
plus one atomic commit. `MaxQueuedUpdates` bounds undrained batches. Applied,
protocol-deferred removals are compact UIDs bounded by the selected client view
(`MaxSelectedMessages`), separately from backlog. These are pre-v1 changes to
the bounds' meanings. `Limits.MaxStoreResponseBytes` is an additive guarded
field, defaulting to 32 MiB, charging encoded bytes plus 1 KiB per retained STORE
response. Exhaustion switches to a streaming FLAGS/MODSEQ refetch after mutation
completion, preserving OK and MODIFIED. A failed post-commit stream sends BYE.

FETCH item keys are case-insensitive in both framework and conformance suite;
no canonical-spelling duty is imposed. RENAME INBOX requires strict removal-clock
advancement only with QRESYNC, retaining CONDSTORE's monotonic-clock contract.
UNAUTHENTICATE errors send BYE and close, as RFC 8437 requires; success removes
COMPRESS after the OK's CRLF and gives Session.Close a fresh cleanup deadline.
URLAUTH returns nil/nil for an unresolved URL; errors fail URLFETCH through its
ordinary error mapping after completing the untagged response framing.

The publication fence is also stated directly on `Session.Status` and
`Session.Select`. Conformance exercises concurrent STATUS/SELECT reads while
publication is held open, including writes without a framework origin. Truly
external delivery and durable-commit error paths still need backend-specific
tests; the generic suite does not manufacture storage events or failures.

SORT keys join the explicit capability classification: unknown keys and repeated
REVERSE are BAD, DISPLAYFROM/DISPLAYTO require SORT=DISPLAY, and RELEVANCY requires
SEARCH=FUZZY and a FUZZY criterion after filter expansion. This tightening is
marked BREAKING behaviour before the window. FILTERS and URL-PARTIAL withdrawals
are enforced before backend calls. Duplicate case variants cannot bypass
FetchWriter's existing exactly-one-UID rule.

The URL-PARTIAL gate includes CATENATE: range URLs receive NO [BADURL] before
resolution when the token is absent or filtered out. Later parts are drained
without further resolution or a commit. This tightening is marked BREAKING
behaviour before the release window. URLFETCH treats an unavailable range as
an individually invalid URL (NIL), preserving other URLs and tagged OK.

The compatible root client correction ends COMPRESS at successful UNAUTHENTICATE
completion, preserving TLS and prefetched plaintext. The shared internal boundary
reader accepts sync flush, final block, and sync flush followed by a final block.
Ship the root correction before the server's compression teardown correction.

### T33 fixed sweep corrections — 2026-10-21 (#54)

Before the stability window, three **BREAKING behaviour** changes close S-02,
S-03 and S-06: UIDONLY prohibits all sequence-number command forms, sequence-set
search criteria at any depth and SELECT QRESYNC sequence-match data, returning
BAD [UIDREQUIRED]; the framework rejects 8-bit headers in staged APPEND-family
messages until UTF8=ACCEPT or IMAP4rev2 is enabled; and the obsolete UTF8=APPEND
token and memory witness are removed. RFC 9755 does not extend IMAP4rev2, which
already incorporates UTF-8 headers, so ENABLE IMAP4rev2 also permits them.
CATENATE TEXT's grammar is an ordinary literal (RFC 4469); refusing the previously
accepted literal8 TEXT syntax is also recorded as BREAKING behaviour. The BINARY
witness permits whole-message literal8 APPEND, MULTIAPPEND and REPLACE.

Compatible corrections share APPEND staging with REPLACE, prevent mutation
before its command terminator, send BYE on its read timeouts, and repair
REPLACE/LIST/LSUB framing. UID FETCH PARTIAL windows resolved, existing UIDs
before CHANGEDSINCE (RFC 9394 section 3.4). Oversized LITERAL- APPEND-family
literals return BAD [TOOBIG]. NO on a supported SAVE search empties the saved
result; BAD preserves it. SORT's unsupported RETURN (SAVE) still receives BAD.

Memory's CATENATE URL resolver now honors relative URLs, sections, UIDVALIDITY
and byte ranges under the existing CatenateSession contract (#199). The
backendtest relative-section and BINARY APPEND checks enforce existing witness
obligations, adding no backend duty. BINARY mailboxes that cannot store binary
content may return NO [UNKNOWN-CTE], as RFC 3516 allows. No exported API changes.

A refused CATENATE URL produces NO [BADURL <url>]. BADURL must echo the URL, and
url-resp-text cannot carry "]", CR, LF or NUL (RFC 4469 section 5), so a URL
containing one of them is refused with a plain NO. The response code is optional
(section 3). The refusal is the client's, not the backend's, so it is not
reported to OnError (#204, follow-up S-15). The response encoder's SERVERBUG
substitution remains for backend errors whose code cannot be written.

### T33 QRESYNC and UIDONLY follow-up — 2026-10-21 (#54)

**BREAKING pre-v1 contract:** `QResyncMailbox.Resync` is no longer limited to
one call for each QRESYNC SELECT/EXAMINE. The framework also calls it for each
UID FETCH with CHANGEDSINCE and VANISHED for nonempty requested UID sets,
permitting repeated history requests within one selection. `QResyncSelect`
carries the selection's UIDVALIDITY,
CHANGEDSINCE as ModSeq and the full requested UID set as KnownUIDs, with no
sequence-match data. Only Vanished is used; the ordinary Fetch supplies changed
messages. This expands the documented backend call contract without changing
any exported method signature or adding an interface requirement.

RFC 7162 section 3.2.6 requires VANISHED (EARLIER) before FETCH responses.
Requested UIDs include messages no longer present; PARTIAL windows only the
surviving FETCH results. Empty saved results never become unrestricted history
requests. Invalid command forms, disabled/withdrawn QRESYNC and NOMODSEQ are
refused before Resync. A failed UID FETCH retains its selection; the existing
selection-release rule applies only to failed SELECT/EXAMINE resynchronisation.
The QRESYNC-gated backendtest history check covers repeatable retained removals
and KnownUIDs restriction, under this explicit pre-v1 contract correction.

**BREAKING behaviour (pre-v1):** VANISHED now receives BAD outside UID FETCH
or without advertised, enabled QRESYNC. Previously these forms were accepted
and the modifier was ignored.

**BREAKING behaviour (pre-v1):** UIDONLY SELECT/EXAMINE suppress the rev1
UNSEEN response code because its value is a sequence number. STORE's UIDONLY
check now precedes read-only refusal, preserving BAD [UIDREQUIRED] on EXAMINE;
UID STORE still receives NO [READ-ONLY]. The latter correction rejects no new
input. These changes close G-1–G-3 before the stability window.

### T33 H follow-up corrections and compatibility decisions — 2026-10-21 (#54)

The compatible H-1 correction retains UID FETCH VANISHED wildcard ranges on an
empty selection. UIDNEXT has not been assigned; using the UID maximum as that
endpoint selects the same historical removals, while a lone `*` matches none.
The existing Resync contract already accepts these static UID ranges. The root
codec's H-2 correction maps `UID $` to the existing saved-result criterion at
any search depth. The SEARCHRES gate and UID normalization remain unchanged.
Neither correction changes exported declarations or backend obligations; the
root codec correction must ship before the server release.

Preserve and document the accepted SEARCH return-option combinations in #206:
repeated ALL is treated once; PARTIAL together with ALL reports both the full
result and its requested window. Preserve memory's CATENATE authority aliases
in #207: absolute hostnames and ports identify the same authenticated account.
Absolute URLs without userinfo inherit that account; mechanism-only userinfo is
refused. Other-user and URLAUTH-only URLs remain refused.
No stricter parsing or authority rejection is introduced. A future opt-in policy
may restrict these forms while retaining existing default acceptance.

The comparability rule in section 7 applies to server types too. SERVER-DESIGN
section 8 now distinguishes implemented Limits from application/backend budgets
and outstanding design goals; it does not make every listed budget an implicit
Server guarantee. These documentation corrections alter no limit or default.

### T33 pre-window conformance corrections — 2026-10-21 (#204, #205)

imaptest's scripted corpus now runs against memory (#205), and the corrections
it prompted land before the stability window opens.

**Additive:** `message.Message.EncodeNULParts` and `message.EncodeOptions`.
The method follows the package's shape: a context, a caller-owned writer and
a guarded options struct for future policy. It is a method on a concrete
type, not an interface. It re-encodes NUL-bearing parts as base64 for backends
that accept BINARY APPEND (RFC 3516 section 4.4). Memory uses it; no backend
is required to.

**BREAKING pre-v1 contract:** `message.Message.OpenBinarySection` accepts
multipart and encapsulated message sections and returns their stored octets.
RFC 3516 allows these sections; RFC 9051 lets an IMAP4rev2 client request only
leaf parts, and serving them anyway is the lenient choice. Base64 decoding
ignores characters outside the alphabet (RFC 2045 section 6.8), so malformed
base64 no longer returns CodeUnknownCTE. Unknown transfer encodings and
quoted-printable decoding failures still return that code.

**Backend-observable call:** when APPEND or REPLACE is refused while staging,
for example over a CATENATE URL, the framework calls `Session.Status` with no
items for the destination. A NONEXISTENT or TRYCREATE answer turns the
refusal into NO [TRYCREATE], as RFC 3501 section 6.3.11 requires; any other
answer keeps the original response. Status already answers for any mailbox,
and with no items requested it need populate nothing, so this adds no backend
obligation.

**Framework wire corrections:** THREAD responses follow the RFC 5256 section
5 grammar. SORT accepts the PARTIAL return option under CONTEXT=SORT, as
SEARCH accepts it (#206). ESORT sets write ascending runs as ranges, which
RFC 5267 section 3.2 permits.

**Memory behaviour (reference backend):** Subscriptions belong to names and
survive DELETE and RENAME. LIST returns missing hierarchy levels as
`\NonExistent \HasChildren`. SORT and THREAD keys follow RFC 5256 and RFC
5957, using the session's active comparator (i;unicode-casemap by default).
CATENATE escapes the login
inherited into URL userinfo. A BINARY APPEND is stored with NUL-bearing parts
re-encoded.

**Root, for the next root release:** `internal/imapmessage` keeps
domainless addresses in the ENVELOPE with host `MISSING_DOMAIN`, the
placeholder Dovecot uses, because a NIL host would mean group syntax.

**Left open:** a BODY section that a backend already stores with NUL still
closes the connection (#210). Resolved below, under "NUL in a stored message".

`message.MatchOptions.Comparator` is an additive field on a guarded options
struct. Empty selects i;unicode-casemap; i;octet selects exact octets. Unknown
names return NO [BADCOMPARATOR]. Memory passes its active comparator to SEARCH,
SORT/THREAD criteria and MULTISEARCH; textual sort keys and ORDEREDSUBJECT use
the same RFC 5051 preparation. Text that cannot be converted (invalid UTF-8,
unknown stored charsets, malformed transfer encodings) compares as i;octet
under a named comparator and sorts after valid keys (RFC 5255 section 4.6).
An empty comparator keeps RFC 3501's ASCII case-insensitive matching for that
text, which is what a backend without I18NLEVEL, such as Maildir, gets. No
backend interface or obligation is added.

SORT UPDATE now registers its complete ordered result, including outside a
PARTIAL window. Refreshes use the existing SortMailbox operation, and explicit
positions preserve the requested order across removals and additions. Context
failure sends untagged NO [NOUPDATE "tag"]. Reusing an active UPDATE tag is
refused before backend access across SEARCH, SORT and MULTISEARCH; this is a
BREAKING pre-v1 behavior correction. Cancellation or selection teardown frees
the tag.

**Backend-observable deadline:** context refresh calls (`Search`, `Sort`) and
capability predicates (`SupportsCapability`, `AllowCapability`) receive a
context bounded by `Limits.CommandTimeout`, as that field promises; they
previously inherited the connection's lifetime. A drain's refresh pass shares
one timeout, and a context whose refresh misses it ends with NOUPDATE. A
sorted context's refresh can call `Sort` a second time, with a UID-set query
over the entries it keeps, to place them; that call shares the same timeout
and adds no obligation beyond answering UID criteria.

### SEARCH=FUZZY relevancy scores — 2026-10-23 (#202)

RFC 6203's RELEVANCY return option was refused with BAD, although a server
advertising SEARCH=FUZZY with ESEARCH or ESORT offers it. It is added inside
the `imapserver` stability window, so it must be additive and must not put a
new obligation on a backend that conformed before.

**Additive:** `SearchOptions.ReturnRelevancy` and
`MultiSearchOptions.ReturnRelevancy` ask for scores. Both are bound to the
`search-relevancy` feature, which is active when SEARCH=FUZZY is advertised.
`SearchResult.Relevancy` and `MultiSearchMailboxResult.Relevancy` carry them,
paired with UIDs by position as `MultiSearchMailboxResult.ModSeqs` already is.
All four are fields of guarded structs. No interface gains a method and no
interface is added.

**No new obligation:** scores are optional. A backend that ignores
`ReturnRelevancy` gets a valid response in which every match scores 100, so a
backend that already witnessed SEARCH=FUZZY keeps working unchanged, and so
does one that returns a nil or empty `Relevancy`. Scores that a backend does
supply are checked: a length that differs from UIDs, or a score outside 1 to
100, fails the command as a backend error. They are read
only when the client asked for them. Starting strict keeps the choice open: a
later release can accept more without breaking anyone, while rejecting more
later would be an incompatible change.

**Backend-observable call:** `SortMailbox.Sort` returns only an order, so SORT
RETURN (RELEVANCY) also calls `SelectedMailbox.Search` with the same query and
`ReturnRelevancy` set. A sorted UID that this Search does not return scores
100. Search is part of every selected mailbox, so this adds no obligation. A
successor to `SortMailbox` that returns scores with the order can still be
added later as an optional interface, without changing this one.

**Which messages are scored** follows the rule RFC 4731 section 3.2 gives for
MODSEQ. When the response returns only its MIN, MAX or PARTIAL messages,
without ALL or COUNT, only their scores are reported; otherwise every
match's score is. The backend is asked for every match's score either way. The
scores follow the result order. RELEVANCY alone does not imply ALL, and a
MODSEQ search with RELEVANCY alone reports the clock of every match.

### NOTIFY MessageNew fetch attributes — 2026-10-23 (#195)

RFC 5465 lets a SELECTED or SELECTED-DELAYED group attach a fetch-att list
to MessageNew. The framework parsed such a list but refused it with
`NO [CANNOT]`. It is now delivered inside the `imapserver` stability window,
so the change must be additive and must not put a new obligation on a
backend that conformed before.

**Additive:** `NotifyWatch.MessageNewFetchItems`, a guarded field bound to
the existing `notify` feature. It is named like the client's
`imapclient.NotifyFilter.MessageNewFetchItems`, so both directions use the
same name for the list. `NotifySession` keeps its method set.

**No new obligation:** the framework delivers the attributes itself. It calls
`SelectedMailbox.Fetch`, which every selected mailbox already implements, and
writes the result as unsolicited FETCH responses. A backend can ignore the
field.

**Behaviour, which freezes with v1:**

- The attributes are gated as FETCH items are.
- Attributes that would set \Seen are refused with `NO [CANNOT]`: RFC 5465
  section 5.2 says a client SHOULD NOT use them, and the framework would
  otherwise mark every new message read. A later release can accept them;
  refusing more later would be incompatible.
- MODSEQ among the attributes counts as a CONDSTORE enabling use, as FETCH
  MODSEQ does. Where CONDSTORE is not in effect for the selection, as in a
  NOMODSEQ one, MODSEQ is left out, and a list left empty sends no FETCH.
- When a drain announces new messages, at most one `Fetch` call supplies
  their data. It requests the client's items adjusted as for a FETCH command:
  UID is added, and MODSEQ is added while CONDSTORE is in effect.
- Each FETCH follows the EXISTS that announced its message and is numbered in
  the client's view when it is written. Its order against ESEARCH ADDTO is
  not part of the contract. RFC 5465 places the FETCH after ADDTO in section
  5.2 and before it in section 7, and a sorted context can hold an ADDTO back
  to a later drain.
- Additions from a batch carrying the origin of one of this connection's
  commands are not fetched.
- Delivery is bounded by the FETCH response limit and by
  `Limits.CommandTimeout`. If `Fetch` returns an error or the bound is
  exceeded, the registration ends as RFC 5465 section 5.8 describes: an
  untagged `OK [NOTIFICATIONOVERFLOW]`, then NOTIFY NONE behaviour, with the
  connection kept. FETCH responses already sent stand. A response that
  cannot be mapped or measured counts as such an error; only a failure while
  writing a response ends the connection.
- Under UIDONLY, a UIDFETCH response keeps the UID item when it is the only
  item, for MessageNew and UID FETCH alike. RFC 9586 section 3.3 allows the
  item, and an empty list is not valid. Previously `UID FETCH n (UID)` sent
  `* n UIDFETCH ()`.
- Registrations without fetch attributes behave exactly as before.

### Unsolicited FETCH delivers every item — 2026-10-23 (#221)

`imapclient.UnilateralDataHandler.Fetch` was documented as receiving "an
unsolicited FETCH update, currently flag updates". The client read
unsolicited FETCH with a FLAGS-only parser. Only FLAGS reached the callback,
a FETCH without FLAGS never did, and an item with a section failed the
connection. That last case is what `NotifyFilter.MessageNewFetchItems` asks
the server to send (RFC 5465 section 5.2), so the client could not receive
data it had requested.

**Compatible:** no exported signature changes. `FetchMessageData` already
holds any item, keyed and open-ended, so the fix is a change of data, not of
type. The callback is now also called for a FETCH without FLAGS, and `Items`
can hold more than FLAGS. The old wording said "currently", and nothing
promised that FLAGS is present. A callback that treated every call as a flag
update, for example by replacing its cached flags with `Items["FLAGS"]`, must
now check that FLAGS is there. An opt-in was rejected: it would need a second,
near-duplicate field for good and would leave `Fetch` dropping UID and MODSEQ.

**Delivery, which freezes with the release that ships it:**

- The callback runs once per response, after the whole response has been
  read. `FetchCommand.Next` streams a body section and yields the items after
  it separately. A callback cannot do that usefully: it would get a section
  without the UID that names its message.
- The value is complete and may be retained. Every reader in it is in memory
  and need not be drained or closed. On this path, that replaces the drain,
  close and lifetime requirements of the individual FetchData types.
- A body section, BINARY or RFC822 literal is kept up to 8 MiB, the codec's
  limit for any value it holds in memory. A larger one is consumed and its
  reader is empty, as the in-memory FETCH reader of a QRESYNC SELECT already
  does. So is a raw item whose wire form exceeds the limit. Other values the
  client cannot accept, such as a string literal over that limit or any
  literal over the hard literal limit, may fail the connection, as in a FETCH
  command's result. Starting strict keeps the choice open, as #202 did: a
  later release may raise the limit or add a streaming field, but lowering
  it would be incompatible.
- While `Fetch` is nil, an unsolicited FETCH is skipped without being
  decoded. A client that does not ask for the data does not buffer it or
  check its items. Limits that apply to every response, such as the hard
  literal limit, still apply.
- With `Fetch` set, the response is decoded as strictly as a FETCH command's
  result. A malformed item, such as `UID 0`, now fails the connection where
  the FLAGS-only parser skipped it.

The precedent: the delivery contract of an existing `UnilateralDataHandler`
callback does not change. If unsolicited data ever needs to stream, that is a
new field with its own contract.

### NUL in a stored message — 2026-10-23 (#210)

No IMAP string can carry NUL (RFC 9051 section 4.3.1). A BODY or RFC822
literal from a message stored with a NUL could therefore not be written. The
encoder refused the payload after the literal's length had been sent, and the
connection closed without a BYE. A BYE is impossible at that point too,
because the client reads everything after the length as literal payload.

**Decision, by the human:** the framework sends each NUL in a non-binary
literal of a BODY, RFC822 or URLFETCH response as 0x80. A literal8 is never
altered. Dovecot does the same. A probe of the interop matrix's Dovecot 2.4
with an 8bit part stored by `doveadm save` returned `BODY[TEXT] {5}` with
`a\x80b`, BODYSTRUCTURE `"8bit" 5`, and the original octets for `BINARY[1]`
in a literal8.

The issue listed three other options:

- Re-encoding the part as base64 at FETCH time means BODY and BODYSTRUCTURE
  must change together, as RFC 3516 section 6 requires, and the sizes with
  them.
- Scanning before writing and answering NO means reading or staging every
  section twice, and the message then cannot be fetched at all.
- A BYE alone is impossible once the literal's length has been sent.

**Compatible:** only failure behaviour changes. A FETCH or URLFETCH response
carrying such a literal used to end the connection. No exported symbol
changes, and no backend obligation is added. A backend that wants no
substitution can store such a part re-encoded as base64 with
`message.Message.EncodeNULParts`: BODY then carries the base64 text,
BODYSTRUCTURE describes base64, and BINARY returns the original octets. A
backend can also substitute differently in its own reader.

**Frozen with the next release:** the substitution is octet for octet, so a
literal's announced length is unchanged, and the framework does not alter
RFC822.SIZE or BODYSTRUCTURE. BINARY literal8 payloads are sent unchanged. A
framework-level choice of another policy could be added later as a guarded
option, with 0x80 staying the default.

### The BINARY methods check whose content they return — 2026-12-26 (#243)

`FetchBinary`, `FetchBinarySize` and their UID forms took the first value that
arrived and then waited for the command, which hung if more message data
followed. They now read every response. No exported signature changes.

**Frozen with the release that ships it:**

- A UID form drops a response that names another UID. A UID FETCH claims the
  FETCH responses of every message, so without this check the content of
  another message would be returned as success. A response without a UID is used
  only if no response with the requested UID carries the item.
- A returned section must be the requested one. For a partial fetch, an origin
  that differs from the requested offset does not match, and a missing one does.
- OK without the item is an `*imap.Error` that wraps `io.EOF`. Some of these
  paths returned a bare `io.EOF` in v1, so `errors.Is` keeps working. A
  comparison with `==` does not, which rule 5 requires. It is not proof that
  the message is gone: a connection closed by the server also yields an error
  that wraps `io.EOF`. A response code of its own could be added later without
  a break.

### UIDFETCH reaches the client — 2026-12-26 (#229)

After ENABLE UIDONLY a server sends message data as `* <uid> UIDFETCH (...)`
in place of FETCH (RFC 9586 section 3.3). The client had no reader for it. A
UID FETCH completed with OK and no data, flag changes were dropped, and a
QRESYNC SELECT reported no changed messages.

UIDFETCH now goes to the same places as FETCH: the results of `FetchUID`,
`FetchUIDSync` and `FetchUIDPartial`, `SyncMailboxStatus.Fetched`, and
`UnilateralDataHandler.Fetch`, which also receives the results of STORE. One
rule differs: a UID FETCH claims only the UIDs in its set, see below.

**It is the same type, with SeqNum zero.** `FetchMessageData` gains no field.
A sequence number is an nz-number, so by rule 8 a zero already is its absence
marker, and `Items` already carries a UID. A separate callback or result type
would have split every consumer into a UIDONLY path and an ordinary one, for
data that differs only in how it names the message. RFC 9586 section 7 rejected
a FETCH response with message number 0 on the wire, because it could reach
client code that had not been updated. A conforming server sends UIDFETCH only
after ENABLE UIDONLY, and v1 already documented on `Client.UIDOnlyEnabled` that
SeqNum is not meaningful then. The client does not check this: a UIDFETCH
without ENABLE is delivered the same way, where it was discarded before.

**Compatible:** no exported signature changes. Without ENABLE UIDONLY a
conforming server sends no UIDFETCH, so nothing changes. With it, the affected
calls returned no data before.

**Delivery, which freezes with the release that ships it:**

- SeqNum is zero, and `Items` always holds the UID, whether or not the UID item
  was requested or sent. If the server sent the item, it keeps the server's
  spelling in the value that contains it. Otherwise it is added under the key
  "UID".
- That holds for every value `FetchCommand.Next` yields. A streamed body
  section splits a response into several values, and with SeqNum zero only the
  UID says which message a later one belongs to.
- A UID FETCH command claims the UIDFETCH responses for the UIDs in its set.
  Any other goes to `UnilateralDataHandler.Fetch`, unless another in-flight
  command claims it. A caller that read other messages' changes from the
  results of a UID FETCH therefore needs the handler after ENABLE UIDONLY. A
  set the client cannot evaluate, today one containing "*", claims all of
  them. FETCH responses to a UID FETCH are still all claimed, as before: a
  sequence number does not say whether the message is in the set.
- A response that names UID 0, or whose UID item contradicts its own number,
  fails the connection when it is decoded. Nothing says which message its other
  items describe. Accepting such a response later would be compatible.

### FetchMessageData is not merged — 2026-12-26 (#244)

The documentation of `FetchMessageData` said that the client merges several
FETCH responses for one message into one value. No release did. The sentence is
corrected and the behaviour stays: merging would hold back every message until
the command ends, which rules out streaming a body. A caller that needs every
item of a message already has to combine the values itself. The documentation
now promises less than before, but nothing that worked stops working.

### Per-command message limits — 2026-12-26 (#194)

RFC 9738 lets a server limit how many messages one command processes. The API
that first carried the name described mailbox size and retention, and was
removed before v1 (#54, A1). This is its replacement, and it reuses none of the
removed names.

**Additive:** `imapserver.CommandLimitSession` is a new optional interface with
one method, which returns the guarded struct `CommandLimits`. In the root
package, `imap.SearchUIDBound` with `imap.SearchUIDBoundKey` carries the search
keys UIDAFTER and UIDBEFORE, and `imap.CodeMessageLimit` names the response
code. A backend that does not implement the interface sees no difference.

**The backend supplies a number and the framework enforces it.** Every message
set is resolved to UIDs before a backend call, so the framework can cut it
there. If each backend had to cut the set and report the lowest UID, the
advertised limit would be a claim that the framework could not check, which is
how the removed API failed.

**A zero means no limit.** Section 8 requires presence to be data. The grammar
of RFC 9738 has no zero limit, so zero can be the marker, and no separate field
is needed.

**One struct for limits per command.** A later RFC that limits something else
per command adds a field to `CommandLimits`. MESSAGELIMIT and SAVELIMIT share
`Messages`, with `MessagesSaveOnly` to choose between them, because RFC 9738
section 3 has a server advertise SAVELIMIT instead of MESSAGELIMIT, not both.

**When the framework asks is not promised.** It currently asks once, after
authentication. The documentation reserves further calls during the session, so
that a later RFC with limits per mailbox, or limits that change, can add a
field to `CommandLimitsOptions` and use this method. Promising a single call
would have made more calls a contract change.

**The limit bounds commands, not backend calls.** Resynchronisation, NOTIFY and
flag updates make calls of their own, and the documentation of
`CommandLimitSession` says that these are not limited.

**Frozen with the release that ships it:**

- A lookup error of any kind, including a protocol error or a cancellation,
  goes to `Options.OnError`, and the session continues without a limit.
- A limit that is not advertised is not enforced, whether the lookup failed or
  `CapabilityFilter` withdrew the capability.
- A limited command processes the messages with the highest UIDs. The order in
  which FETCH responses arrive is still the backend's choice.
- For SEARCH, the messages that count are those the UID keys do not rule out.
  A message outside the UID keys of the criteria is not searched.
- When the tagged OK already carries MODIFIED or HIGHESTMODSEQ, MESSAGELIMIT is
  sent in an untagged NO before it. RFC 9738 prescribes this for EXPUNGEISSUED
  and says nothing about the other two.
- SORT and MULTISEARCH are not limited. RFC 9738 section 3.3 leaves SORT to the
  server, so a backend with a limit witnesses SORT only if it can sort a
  mailbox of any size. The RFC does not mention MULTISEARCH, and its response
  code could not name the mailbox that the UID belongs to.
- RETURN (UPDATE) on a search that reached the limit is answered with NOUPDATE.
- Before a UID EXPUNGE whose set exceeds the limit, the framework calls
  `SelectedMailbox.Search` for the \Deleted messages in it, because only those
  count. Search is part of every selected mailbox, so this adds no obligation.

### A FETCH set containing "*" claims every FETCH response — 2026-12-26 (#242)

`Fetch`, `FetchSync` and `FetchPartial` claimed the FETCH responses whose
number `SeqSet.Contains` accepts, and `Contains` reads "*" as 4294967295. The
answer to `FETCH *` therefore went to `UnilateralDataHandler.Fetch`, or
nowhere, and the command ended with OK and no data.

A set containing "*" now claims every FETCH response, which is the rule
`FetchUID` already follows. No exported signature changes.

**Delivery, which freezes with the release that ships it:** while such a
command is in flight, a FETCH response for a message outside the set is
delivered to the command and not to the handler. Losing the requested message
without an error is worse than delivering one that was not asked for. The
client could guess what "*" is from EXISTS and EXPUNGE, but the server
evaluates the set when it runs the command, and the client cannot tell which
updates it had counted by then.

A set without "*" still claims only its own messages. Commands are asked in the
order they were issued, so a command with "*" also takes the responses to a
later FETCH if the server answers that one first. The later command then ends
with OK and without that data. `FetchUID` already has this effect.

`NumSet.Contains` keeps its behaviour. Its documentation called the result for
a dynamic set an upper bound, which is wrong: the last message can lie below
the other end of the range.
