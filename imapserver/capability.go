package imapserver

import (
	"context"
	"maps"
	"slices"
	"strings"
)

type tlsRequirement uint8

const (
	tlsEither tlsRequirement = iota
	tlsOnly
	plaintextOnly
)

type frameworkComponent string

const (
	frameworkCore       frameworkComponent = "core"
	frameworkStartTLS   frameworkComponent = "starttls"
	frameworkAuth       frameworkComponent = "auth"
	frameworkEnable     frameworkComponent = "enable"
	frameworkUTF8       frameworkComponent = "utf8"
	frameworkIdle       frameworkComponent = "idle"
	frameworkCompress   frameworkComponent = "compress"
	frameworkMove       frameworkComponent = "move"
	frameworkRev2       frameworkComponent = "rev2"
	frameworkListExtend frameworkComponent = "list-extended"
)

type capabilityDescriptor struct {
	Name              string
	RequiresBackend   func(context.Context, *sessionState, Backend) bool
	RequiresFramework []frameworkComponent
	DependsAny        []string
	Depends           []string
	States            stateMask
	RequiresTLS       tlsRequirement
	Enable            func(*sessionState) bool
	Available         func(*sessionState, *Server) bool
	// Value supplies the value of a capability advertised as NAME=<value>.
	// The framework itself always uses the bare Name; see capabilityTokens.
	Value func(*sessionState) string
}

// capabilityDescriptors is the only source of CAPABILITY output. Commands and
// greetings call deriveCapabilities; they never maintain parallel token lists.
// They render the derived names with capabilityTokens.
var capabilityDescriptors = []capabilityDescriptor{
	{Name: "IMAP4REV1", RequiresFramework: []frameworkComponent{frameworkCore}, States: stateMaskAny},
	{Name: "STARTTLS", RequiresFramework: []frameworkComponent{frameworkStartTLS}, States: stateMaskNotAuthenticated, RequiresTLS: plaintextOnly,
		Available: func(_ *sessionState, server *Server) bool { return server != nil && server.options.TLSConfig != nil }},
	{Name: "LOGINDISABLED", RequiresFramework: []frameworkComponent{frameworkCore}, States: stateMaskNotAuthenticated,
		Available: func(state *sessionState, server *Server) bool {
			return server != nil && (server.backend == nil || state != nil && !state.tls &&
				(server.options.RequireTLS || !server.options.AllowInsecureAuth))
		}},
	{Name: "ENABLE", RequiresFramework: []frameworkComponent{frameworkEnable}, States: stateMaskAny},
	{Name: "ID", RequiresFramework: []frameworkComponent{frameworkCore}, States: stateMaskAny},
	// UIDPLUS (RFC 4315) is three things: the APPENDUID and COPYUID response
	// codes, and the UID EXPUNGE command. Until T24 the server emitted the two
	// codes and implemented neither the command nor the advertisement, so no
	// conforming client could act on any of it.
	//
	// Witnessed rather than framework-only. UID EXPUNGE works for any backend —
	// the Expunge contract has always carried the UID-set filter — but the two
	// response codes exist only if the backend returns UIDs in AppendData and
	// CopyData, and RFC 4315 section 3 requires a UIDPLUS server to send them.
	// A backend that cannot must not have the claim made on its behalf.
	{Name: "UIDPLUS", RequiresFramework: []frameworkComponent{frameworkCore},
		States:          stateMaskAuthenticated | stateMaskSelected,
		RequiresBackend: backendSupportsCapability("UIDPLUS")},
	{Name: "LITERAL-", RequiresFramework: []frameworkComponent{frameworkCore}, States: stateMaskAny},
	{Name: "SASL-IR", RequiresFramework: []frameworkComponent{frameworkAuth}, States: stateMaskNotAuthenticated,
		RequiresBackend: hasAuthenticationBackend},
	{Name: "AUTH=PLAIN", RequiresFramework: []frameworkComponent{frameworkAuth}, States: stateMaskNotAuthenticated,
		RequiresBackend: hasAuthenticationBackend,
		Available: func(state *sessionState, server *Server) bool {
			return state != nil && (state.tls || (server != nil && !server.options.RequireTLS && server.options.AllowInsecureAuth))
		}},
	{Name: "AUTH=LOGIN", RequiresFramework: []frameworkComponent{frameworkAuth}, States: stateMaskNotAuthenticated,
		RequiresBackend: hasAuthenticationBackend,
		Available: func(state *sessionState, server *Server) bool {
			return state != nil && (state.tls || (server != nil && !server.options.RequireTLS && server.options.AllowInsecureAuth))
		}},
	{Name: "AUTH=XOAUTH2", RequiresFramework: []frameworkComponent{frameworkAuth}, States: stateMaskNotAuthenticated,
		RequiresBackend: backendSupportsCapability("AUTH=XOAUTH2"), RequiresTLS: tlsOnly},
	{Name: "AUTH=OAUTHBEARER", RequiresFramework: []frameworkComponent{frameworkAuth}, States: stateMaskNotAuthenticated,
		RequiresBackend: backendSupportsCapability("AUTH=OAUTHBEARER"), RequiresTLS: tlsOnly},
	{Name: "UTF8=ACCEPT", RequiresFramework: []frameworkComponent{frameworkUTF8}, States: stateMaskAuthenticated | stateMaskSelected,
		Enable: func(state *sessionState) bool { return state.enable("UTF8=ACCEPT") }},
	{Name: "IDLE", RequiresFramework: []frameworkComponent{frameworkIdle}, States: stateMaskAuthenticated | stateMaskSelected},
	{Name: "COMPRESS=DEFLATE", RequiresFramework: []frameworkComponent{frameworkCompress}, States: stateMaskAuthenticated | stateMaskSelected,
		Available: func(state *sessionState, _ *Server) bool { return state != nil && !state.compressed }},
	{Name: "UNSELECT", RequiresFramework: []frameworkComponent{frameworkCore}, States: stateMaskAuthenticated | stateMaskSelected},
	{Name: "LIST-EXTENDED", RequiresFramework: []frameworkComponent{frameworkListExtend}, States: stateMaskAuthenticated | stateMaskSelected},
	{Name: "MOVE", RequiresFramework: []frameworkComponent{frameworkMove}, States: stateMaskAuthenticated | stateMaskSelected,
		RequiresBackend: supportsAtomicMove},
}

// IMAP4REV2 is registered here rather than in the table above because it is the
// only descriptor whose witness is other descriptors, and a table entry that
// reads the table it is declared in is an initialisation cycle. Registering it
// from init runs after the table exists. See rev2Incorporated and witnessesRev2.
func init() {
	registerCapabilities(capabilityDescriptor{
		Name:              "IMAP4REV2",
		RequiresFramework: []frameworkComponent{frameworkRev2, frameworkMove},
		States:            stateMaskAny,
		RequiresBackend:   witnessesRev2,
		Enable:            func(state *sessionState) bool { return state.enable("IMAP4REV2") },
	})
}

// backendFeatureWitnesses are backend-only names, never wire capabilities.
// They let an umbrella require a subset without claiming the full extension
// (BINARY-FETCH), or a new baseline item absent from rev1 (STATUS-DELETED).
var backendFeatureWitnesses = map[string]func(context.Context, *sessionState, Backend) bool{
	"BINARY-FETCH":   backendSupportsCapability("BINARY-FETCH"),
	"STATUS-DELETED": backendSupportsCapability("STATUS-DELETED"),
}

// rev2Incorporated names capabilities and backend-only feature witnesses for
// the behaviour RFC 9051 §1 and Appendix E fold into IMAP4rev2 that only the backend can
// supply. SERVER-DESIGN.md §1 sets the bar:
// IMAP4REV2 is advertised only when *every* incorporated behaviour is
// implemented, because "advertising it otherwise is a lie the client cannot
// detect" — the client has no way to ask which half it got.
//
// The rest of the incorporated set — ESEARCH, SEARCHRES, LIST-EXTENDED,
// LIST-STATUS, ENABLE, IDLE, SASL-IR, LITERAL-, UNSELECT — is answered by the
// framework from data the backend already returns, so a backend cannot fail to
// support it and there is nothing to witness for its advertisement.
// "LIST-EXTENDED" is also a routing token (ext_a_list_recursive.go): a backend
// may witness it to evaluate RECURSIVEMATCH itself, which changes who
// evaluates the option, never whether LIST-EXTENDED or IMAP4rev2 is
// advertised. A routing token therefore never appears here.
//
// This is a list rather than a predicate on purpose. A future revision that
// incorporates more extensions adds a token here, which is a data change; a
// hand-written conjunction would make it a code change, and the one thing we
// know about the next revision is that nobody will remember to edit it.
var rev2Incorporated = []string{
	"BINARY-FETCH",
	"CHILDREN",
	"MOVE",
	"NAMESPACE",
	"SPECIAL-USE",
	"STATUS-DELETED",
	"STATUS=SIZE",
	"UIDPLUS",
}

// witnessesRev2 asks each incorporated capability or feature's own witness
// rather than repeating it, so a capability cannot be witnessed one way for its own token
// and another way for the umbrella.
//
// It is one loop in every state, deliberately. Each witness decides for itself
// what it can say before authentication: the spoken ones answer from the backend,
// and the structural ones abstain because there is no session to inspect yet.
// A pre-authentication special case here would be the hand-written conjunction
// this list exists to abolish — adding a token would then leave the greeting
// silently unchanged.
//
// So the greeting reflects every witness that can answer, and the set is
// re-derived — and the token withdrawn — once the session exists. That the
// remainder is deferred rather than assumed is sound because ENABLE consults the
// derived set too: a backend that loses IMAP4REV2 on authentication can never
// have rev2 enabled against it, which is where a premature claim would have had
// consequences.
func witnessesRev2(ctx context.Context, state *sessionState, backend Backend) bool {
	for _, name := range rev2Incorporated {
		witness := capabilityWitness(name)
		if witness != nil && !witness(ctx, state, backend) {
			return false
		}
		_, backendOnly := backendFeatureWitnesses[name]
		if witness != nil && !backendOnly && !backendAllowsCapability(ctx, state, backend, name) {
			return false
		}
	}
	return true
}

// capabilityWitness resolves a backend-only feature or capability descriptor's
// backend witness, or nil when the capability needs no backend support. It returns nil for an unknown name
// as well; TestRev2IncorporatedNamesResolve is what stops that being silent,
// because a typo here would otherwise widen the gate rather than break a build.
func capabilityWitness(name string) func(context.Context, *sessionState, Backend) bool {
	if witness := backendFeatureWitnesses[name]; witness != nil {
		return witness
	}
	for _, descriptor := range capabilityDescriptors {
		if descriptor.Name == name {
			return descriptor.RequiresBackend
		}
	}
	return nil
}

func hasAuthenticationBackend(_ context.Context, _ *sessionState, backend Backend) bool {
	return backend != nil
}

func supportsAtomicMove(ctx context.Context, state *sessionState, backend Backend) bool {
	if !backendSupportsCapability("MOVE")(ctx, state, backend) {
		return false
	}
	if state != nil && state.selected != nil {
		_, ok := state.selected.mailbox.(MoveMailbox)
		return ok
	}
	return true
}

func compiledFrameworkSupport() map[frameworkComponent]bool {
	// This registry is deliberately tied to compiled command handlers. A
	// capability is never advertised merely because a backend happens to expose
	// a similarly named operation.
	return map[frameworkComponent]bool{
		frameworkCore:     true,
		frameworkStartTLS: true,
		frameworkAuth:     true,
		frameworkEnable:   true,
		frameworkUTF8:     true,
		frameworkIdle:     true,
		frameworkCompress: true,
		frameworkMove:     true,
		frameworkRev2:     true,
		// LIST-EXTENDED's selection, return and multi-pattern handling is
		// compiled in as of T23's group A. See ext_a_list.go.
		frameworkListExtend: true,
	}
}

func deriveCapabilitiesContext(ctx context.Context, state *sessionState, server *Server) []string {
	if state == nil || server == nil {
		return nil
	}
	support := server.framework
	available := make(map[string]bool, len(capabilityDescriptors))
	for _, descriptor := range capabilityDescriptors {
		if !state.allows(descriptor.States) || !tlsMatches(state.tls, descriptor.RequiresTLS) {
			continue
		}
		ok := true
		for _, component := range descriptor.RequiresFramework {
			if !support[component] {
				ok = false
				break
			}
		}
		if !ok || descriptor.RequiresBackend != nil && !descriptor.RequiresBackend(ctx, state, server.backend) ||
			descriptor.Available != nil && !descriptor.Available(state, server) {
			continue
		}
		if descriptor.RequiresBackend != nil && !backendAllowsCapability(ctx, state, server.backend, descriptor.Name) {
			continue
		}
		available[descriptor.Name] = true
	}

	// Prune to a fixed point: a filtered witness can withdraw a whole chain
	// of dependent capabilities, regardless of descriptor registration order.
	for changed := true; changed; {
		changed = false
		for _, descriptor := range capabilityDescriptors {
			if !available[descriptor.Name] {
				continue
			}
			if len(descriptor.DependsAny) > 0 && !slices.ContainsFunc(descriptor.DependsAny, func(name string) bool { return available[name] }) {
				delete(available, descriptor.Name)
				changed = true
				continue
			}
			for _, dependency := range descriptor.Depends {
				if !available[dependency] {
					delete(available, descriptor.Name)
					changed = true
					break
				}
			}
		}
	}
	var capabilities []string
	for _, descriptor := range capabilityDescriptors {
		if available[descriptor.Name] {
			capabilities = append(capabilities, descriptor.Name)
		}
	}
	slices.Sort(capabilities)
	if at := slices.Index(capabilities, "IMAP4REV1"); at > 0 {
		capabilities[0], capabilities[at] = capabilities[at], capabilities[0]
	}
	return capabilities
}

// capabilityTokens renders derived names for the wire, adding the value of the
// capabilities that carry one. Only the code that writes a CAPABILITY response
// uses it, so membership tests never have to know about values.
func capabilityTokens(state *sessionState, names []string) []string {
	tokens := slices.Clone(names)
	for _, descriptor := range capabilityDescriptors {
		if descriptor.Value == nil {
			continue
		}
		if at := slices.Index(names, descriptor.Name); at >= 0 {
			tokens[at] = descriptor.Name + "=" + descriptor.Value(state)
		}
	}
	return tokens
}

func deriveCapabilities(state *sessionState, server *Server) []string {
	return deriveCapabilitiesContext(context.Background(), state, server)
}

// connCapabilities and connFeatures serve helpers that hold only the
// connection's context: the greeting, literal admission and the option checks
// handlers delegate. The predicates they consult are backend calls, so
// Limits.CommandTimeout bounds them rather than the connection's lifetime. A
// caller holding its command context passes that to deriveCapabilitiesContext.
func connCapabilities(c *conn) []string {
	ctx, cancel := context.WithTimeout(c.ctx, c.server.options.Limits.CommandTimeout)
	defer cancel()
	return deriveCapabilitiesContext(ctx, &c.state, c.server)
}

func connFeatures(c *conn) map[featureID]bool {
	ctx, cancel := context.WithTimeout(c.ctx, c.server.options.Limits.CommandTimeout)
	defer cancel()
	return activeFeaturesContext(ctx, &c.state, c.server)
}

func tlsMatches(active bool, requirement tlsRequirement) bool {
	switch requirement {
	case tlsOnly:
		return active
	case plaintextOnly:
		return !active
	default:
		return true
	}
}

// enableCapabilities applies ENABLE and returns the names its ENABLED
// response reports. ENABLE is additive, but each ENABLED response names only
// the extensions that command enabled (RFC 5161 section 3.1). A name that was
// already enabled before the command, by an earlier ENABLE or implicitly, is
// not reported again. A requested name that this command enabled implicitly,
// as QRESYNC enables CONDSTORE, is reported.
func enableCapabilities(ctx context.Context, state *sessionState, server *Server, requested []string) []string {
	advertised := deriveCapabilitiesContext(ctx, state, server)
	before := maps.Clone(state.enabled)
	var enabled []string
	seen := make(map[string]bool)
	for _, name := range requested {
		name = strings.ToUpper(name)
		if seen[name] || !slices.Contains(advertised, name) {
			continue
		}
		seen[name] = true
		for _, descriptor := range capabilityDescriptors {
			if descriptor.Name == name && descriptor.Enable != nil && descriptor.Enable(state) && !before[name] {
				enabled = append(enabled, name)
			}
		}
	}
	return enabled
}

type featureID string

const (
	featureBinaryFetch   featureID = "binary-fetch"
	featureBinaryAppend  featureID = "binary-append"
	featureListMulti     featureID = "list-multi-pattern"
	featureListSubscribe featureID = "list-subscribed"
)

type featureDescriptor struct {
	ID       featureID
	Active   func(*sessionState, map[string]bool) bool
	Requires func(*sessionState) bool
}

var featureDescriptors = []featureDescriptor{
	{ID: featureBinaryFetch, Active: func(state *sessionState, advertised map[string]bool) bool {
		return state.revision == revisionIMAP4rev2 || advertised["BINARY"]
	}},
	{ID: featureBinaryAppend, Active: func(_ *sessionState, advertised map[string]bool) bool { return advertised["BINARY"] }},
	{ID: featureListMulti, Active: func(state *sessionState, advertised map[string]bool) bool {
		return state.revision == revisionIMAP4rev2 || advertised["LIST-EXTENDED"]
	}},
	{ID: featureListSubscribe, Active: func(state *sessionState, advertised map[string]bool) bool {
		return state.revision == revisionIMAP4rev2 || advertised["LIST-EXTENDED"]
	}},
}

func activeFeaturesContext(ctx context.Context, state *sessionState, server *Server) map[featureID]bool {
	capabilities := make(map[string]bool)
	for _, capability := range deriveCapabilitiesContext(ctx, state, server) {
		capabilities[capability] = true
	}
	features := make(map[featureID]bool)
	for _, descriptor := range featureDescriptors {
		if descriptor.Active(state, capabilities) && (descriptor.Requires == nil || descriptor.Requires(state)) {
			features[descriptor.ID] = true
		}
	}
	return features
}

func activeFeatures(state *sessionState, server *Server) map[featureID]bool {
	return activeFeaturesContext(context.Background(), state, server)
}
