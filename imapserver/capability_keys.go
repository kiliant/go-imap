package imapserver

import (
	"fmt"

	"github.com/kiliant/go-imap"
)

// Capability gating for search keys, FETCH items and STATUS items
//
// Every extension *command* handler calls requireCapability before doing any
// work. A search key is not a command and a fetch item is not a command, so
// both classes escaped that gate entirely: `SEARCH FUZZY …` and
// `FETCH 1 (MODSEQ)` were parsed and handed to a backend that had witnessed
// neither SEARCH=FUZZY nor CONDSTORE.
//
// That is tolerable while this library owns both halves. It stops being
// tolerable the moment `imapserver/v0.1.0` exists, because then there is a
// population of third-party backends compiled against a fixed set of criteria
// and items. When package imap learns a new one — RFC 5257's ANNOTATION is the
// named candidate in docs/API-STABILITY.md §10 — every one of those backends
// starts receiving it, having witnessed nothing, and the realistic outcome is
// not a crash: it is a permissive default branch and a silently empty result.
//
// So the framework classifies instead. The tables below are data, which is what
// makes the next RFC a new row rather than a new code path, and
// TestEverySearchKeyAndFetchItemIsClassified reads the type declarations in
// package imap and fails when something is missing from them — because the
// failure mode of forgetting is to widen the gate, not to close it.
//
// Anything unclassified is refused rather than passed through. A criterion the
// framework cannot name is one it cannot gate, and handing it to a backend is
// the exact thing this exists to prevent.

// keyGate decides whether a session may use a search key, FETCH or STATUS item.
//
// It is a predicate over session state rather than a capability token, and that
// is the whole design. A token can only answer "did the backend witness this
// name", and membership in the FETCH or SEARCH grammar is not always a
// token question: a protocol revision can absorb an extension into the
// baseline, after which the key is legal for a session that enabled the
// revision whether or not the old token was ever advertised.
//
// BINARY[] is the case that proves it, and it proved it the hard way — the
// first version of this file gated on the "BINARY" token and answered
// NO [CANNOT] to a client it had just told to ENABLE IMAP4REV2. RFC 9051
// incorporates the BINARY *fetch* half; the token additionally claims the
// APPEND half, which rev2 did not incorporate, so the two are genuinely
// different questions. SERVER-DESIGN.md §1 calls this "the case where the
// distinction bites".
//
// The signature is deliberately identical to [featureDescriptor.Active]. The
// framework already had this shape one file over and already had BINARY right
// there; sharing the signature is what stops the two models drifting apart
// again, because a gate can simply *be* a feature's own predicate.
type keyGate func(state *sessionState, advertised map[string]bool) bool

var sortKeyGates = map[imap.SortKey]keyGate{
	imap.SortKeyArrival: baselineKey, imap.SortKeyCc: baselineKey,
	imap.SortKeyDate: baselineKey, imap.SortKeyFrom: baselineKey,
	imap.SortKeySize: baselineKey, imap.SortKeySubject: baselineKey,
	imap.SortKeyTo:          baselineKey,
	imap.SortKeyDisplayFrom: requiresToken("SORT=DISPLAY"),
	imap.SortKeyDisplayTo:   requiresToken("SORT=DISPLAY"),
	imap.SortKeyRelevancy:   requiresToken("SEARCH=FUZZY"),
}

func searchHasFuzzy(criteria imap.SearchCriteria) bool {
	if _, ok := criteria.(imap.SearchFuzzy); ok {
		return true
	}
	children, _ := searchCriteriaChildren(criteria)
	for _, child := range children {
		if searchHasFuzzy(child) {
			return true
		}
	}
	return false
}

// baselineKey is the IMAP4rev1 grammar: available to every session.
func baselineKey(*sessionState, map[string]bool) bool { return true }

// requiresToken gates on a capability the backend witnesses by name.
//
// The name must be a literal naming a capabilityDescriptor, because a name that
// matches no descriptor is never in the advertised set and so refuses the key to
// every session, forever, with only a NO to show for it. TestEveryKeyGateResolves
// checks the argument of every call below against the registry, which is the
// only thing keeping this file's spellings and capability.go's from drifting.
//
// The gate reads the advertised set rather than calling the descriptor's own
// predicate. That set is already derived from those predicates for this
// session, so asking again would evaluate the same rule twice; the spelling is
// the only part not single-sourced, and the test is what sources it.
func requiresToken(name string) keyGate {
	return func(_ *sessionState, advertised map[string]bool) bool { return advertised[name] }
}

// requiresFeature gates on a framework feature, which may be activated by a
// token or by a protocol revision. See featureDescriptors in capability.go.
//
// Call this from a function body, never from a package-level var literal.
// featureDescriptors is a base literal that eight init() functions in ext_*.go
// append to via registerFeatures, and Go finishes all var initialisation before
// any init() runs — so a gate constructed in a var literal resolves against an
// incomplete table and silently deny-alls. That is why the two gate maps below
// hold requiresToken, whose lookup happens at call time, and why the one
// requiresFeature gate lives inside fetchItemCapability. The same applies to
// capabilityDescriptors, which registerCapabilities appends to the same way.
func requiresFeature(id featureID) keyGate {
	for _, descriptor := range featureDescriptors {
		if descriptor.ID == id {
			return func(state *sessionState, advertised map[string]bool) bool {
				return descriptor.Active(state, advertised) &&
					(descriptor.Requires == nil || descriptor.Requires(state))
			}
		}
	}
	// An unknown feature refuses rather than admits, matching the treatment of
	// an unclassified key. TestEveryKeyGateResolves is what stops it being
	// silent.
	return func(*sessionState, map[string]bool) bool { return false }
}

// baselineSearchKeywords are the argument-less keys of the IMAP4rev1 baseline.
// SearchKeyword is an open string type, so an unrecognised value is an
// extension key this framework has not been taught, not a baseline one.
var baselineSearchKeywords = map[imap.SearchKeyword]bool{
	imap.SearchAll: true, imap.SearchAnswered: true, imap.SearchDeleted: true,
	imap.SearchDraft: true, imap.SearchFlagged: true, imap.SearchNew: true,
	imap.SearchOld: true, imap.SearchRecent: true, imap.SearchSeen: true,
	imap.SearchUnanswered: true, imap.SearchUndeleted: true, imap.SearchUndraft: true,
	imap.SearchUnflagged: true, imap.SearchUnseen: true,
}

// searchKeywordGates are argument-less keys an extension adds.
//
// Gates rather than token names, like every other classification here: the day
// a revision incorporates one of these into the baseline, the row changes from
// requiresToken to requiresFeature and nothing else moves. A map of strings
// would have forced a type change instead — a new code path rather than a new
// row, which is what this file exists to avoid.
var searchKeywordGates = map[imap.SearchKeyword]keyGate{
	// RFC 8514 section 3: SAVEDATESUPPORTED asks whether the mailbox records
	// save dates at all.
	imap.SearchSaveDateSupported: requiresToken("SAVEDATE"),
}

// baselineSearchStringKeys are the string-argument keys of the baseline.
var baselineSearchStringKeys = map[imap.SearchStringKey]bool{
	imap.SearchKeyBcc: true, imap.SearchKeyBody: true, imap.SearchKeyCc: true,
	imap.SearchKeyFrom: true, imap.SearchKeySubject: true, imap.SearchKeyText: true,
	imap.SearchKeyTo: true,
}

// Search key fields are open string types too. Classify each value so a newer
// root module cannot silently widen the keys accepted by a pinned server.
var searchDateGates = map[imap.SearchDateKey]keyGate{
	imap.SearchDateKeyBefore:      baselineKey,
	imap.SearchDateKeyOn:          baselineKey,
	imap.SearchDateKeySince:       baselineKey,
	imap.SearchDateKeySentBefore:  baselineKey,
	imap.SearchDateKeySentOn:      baselineKey,
	imap.SearchDateKeySentSince:   baselineKey,
	imap.SearchDateKeySavedBefore: requiresToken("SAVEDATE"),
	imap.SearchDateKeySavedOn:     requiresToken("SAVEDATE"),
	imap.SearchDateKeySavedSince:  requiresToken("SAVEDATE"),
}

var searchSizeGates = map[imap.SearchSizeKey]keyGate{
	imap.SearchSizeKeyLarger:  baselineKey,
	imap.SearchSizeKeySmaller: baselineKey,
}

var searchWithinGates = map[imap.SearchWithinKey]keyGate{
	imap.SearchWithinKeyOlder:   requiresToken("WITHIN"),
	imap.SearchWithinKeyYounger: requiresToken("WITHIN"),
}

var searchObjectIDGates = map[imap.SearchObjectIDKey]keyGate{
	imap.SearchObjectIDKeyEmail:  requiresToken("OBJECTID"),
	imap.SearchObjectIDKeyThread: requiresToken("OBJECTID"),
}

var searchUIDBoundGates = map[imap.SearchUIDBoundKey]keyGate{
	imap.SearchUIDBoundKeyAfter:  requiresToken("MESSAGELIMIT"),
	imap.SearchUIDBoundKeyBefore: requiresToken("MESSAGELIMIT"),
}

var searchModSeqMetadata = map[imap.SearchModSeqMetadata]bool{
	imap.SearchModSeqMetadataPrivate: true,
	imap.SearchModSeqMetadataShared:  true,
	imap.SearchModSeqMetadataAll:     true,
}

// criterionCapability reports which capability a single criterion belongs to.
//
// An empty capability with classified true is a baseline key, available to
// every backend. classified false means the framework does not recognise the
// criterion, which is a refusal rather than a pass.
//
// Containers are classified with no capability of their own: the walk in
// requireCriteriaCapabilities descends into them, so gating a container would
// double-report its children.
func criterionCapability(criterion imap.SearchCriteria) (keyGate, bool) {
	switch criterion := criterion.(type) {
	case imap.SearchAnd, imap.SearchOr, imap.SearchNot:
		return keyGate(baselineKey), true
	case imap.SearchKeyword:
		if baselineSearchKeywords[criterion] {
			return keyGate(baselineKey), true
		}
		if gate, ok := searchKeywordGates[criterion]; ok {
			return gate, true
		}
		return nil, false
	case imap.SearchString:
		if baselineSearchStringKeys[criterion.Key] {
			return keyGate(baselineKey), true
		}
		return nil, false
	case imap.SearchDate:
		gate, ok := searchDateGates[criterion.Key]
		return gate, ok
	case imap.SearchSize:
		gate, ok := searchSizeGates[criterion.Key]
		return gate, ok
	case imap.SearchUID, imap.SearchSeqNum,
		imap.SearchFlagKeyword, imap.SearchHeaderField:
		return keyGate(baselineKey), true
	case imap.SearchModSeq:
		if criterion.EntryType != "" && !searchModSeqMetadata[criterion.EntryType] {
			return nil, false
		}
		return requiresToken("CONDSTORE"), true
	case imap.SearchWithin:
		gate, ok := searchWithinGates[criterion.Key]
		return gate, ok
	case imap.SearchObjectID:
		gate, ok := searchObjectIDGates[criterion.Key]
		return gate, ok
	case imap.SearchUIDBound:
		gate, ok := searchUIDBoundGates[criterion.Key]
		return gate, ok
	case imap.SearchFuzzy:
		return requiresToken("SEARCH=FUZZY"), true
	case imap.SearchSavedResult:
		// Always satisfied in practice: SEARCHRES's descriptor is
		// framework-only, with no backend witness, so it is advertised to every
		// authenticated or selected session. The gate is written anyway — the
		// token is what the client sees, and a future descriptor change should
		// flow through here rather than around it.
		return requiresToken("SEARCHRES"), true
	case imap.SearchFilter:
		return requiresToken("FILTERS"), true
	default:
		return nil, false
	}
}

// fetchItemKeywordGates are bare fetch-item names an extension adds. See
// searchKeywordGates for why these are gates and not token names.
var fetchItemKeywordGates = map[imap.FetchItemKeyword]keyGate{
	imap.FetchItemModSeq:   requiresToken("CONDSTORE"),
	imap.FetchItemEmailID:  requiresToken("OBJECTID"),
	imap.FetchItemThreadID: requiresToken("OBJECTID"),
	imap.FetchItemSaveDate: requiresToken("SAVEDATE"),
}

// baselineFetchItemKeywords are the bare item names of the baseline.
var baselineFetchItemKeywords = map[imap.FetchItemKeyword]bool{
	imap.FetchItemUID: true, imap.FetchItemFlags: true, imap.FetchItemInternalDate: true,
	imap.FetchItemRFC822Size: true, imap.FetchItemEnvelope: true, imap.FetchItemRFC822: true,
	imap.FetchItemRFC822Header: true, imap.FetchItemRFC822Text: true,
}

// fetchItemCapability is criterionCapability for the FETCH item list.
func fetchItemCapability(item imap.FetchItem) (keyGate, bool) {
	switch item := item.(type) {
	case imap.FetchItemKeyword:
		if baselineFetchItemKeywords[item] {
			return keyGate(baselineKey), true
		}
		if gate, ok := fetchItemKeywordGates[item]; ok {
			return gate, true
		}
		return nil, false
	case *imap.FetchItemBodySection, *imap.FetchItemBodyStructure:
		return keyGate(baselineKey), true
	case *imap.FetchItemBinarySection, *imap.FetchItemBinarySectionSize:
		// Not the BINARY token. SERVER-DESIGN.md §1 calls this "the case where
		// the distinction bites": RFC 3516's FETCH half is incorporated into
		// IMAP4rev2, so BINARY[] is legal for a rev2 client whether or not the
		// BINARY capability — which additionally claims the APPEND half — is
		// advertised. featureBinaryFetch already encodes exactly that, so the
		// gate asks it rather than re-deriving the rule and getting it wrong.
		//
		// Gating on the token instead refused BINARY[] under rev2, which is how
		// this was found.
		return requiresFeature(featureBinaryFetch), true
	case *imap.FetchItemPreview:
		return requiresToken("PREVIEW"), true
	default:
		return nil, false
	}
}

// requireCriteriaCapabilities refuses a search whose criteria tree names a key
// this session has not been offered, at any nesting depth.
func requireCriteriaCapabilities(c *conn, criteria imap.SearchCriteria) error {
	if uidOnlyEnabled(c) {
		if _, sequence := criteria.(imap.SearchSeqNum); sequence {
			return uidRequiredError("message sequence numbers are not allowed once UIDONLY is enabled")
		}
	}
	if criteria == nil {
		return nil
	}
	gate, classified := criterionCapability(criteria)
	if !classified {
		return &imap.Error{
			Type: imap.ErrorTypeNo,
			Code: imap.CodeCannot,
			Text: fmt.Sprintf("unsupported search key %s", describeCriterion(criteria)),
		}
	}
	if !gate(&c.state, advertisedCapabilities(c)) {
		return &imap.Error{
			Type: imap.ErrorTypeNo,
			Code: imap.CodeCannot,
			Text: fmt.Sprintf("search key %s is not available in this session", describeCriterion(criteria)),
		}
	}
	if children, rebuild := searchCriteriaChildren(criteria); rebuild != nil {
		for _, child := range children {
			if err := requireCriteriaCapabilities(c, child); err != nil {
				return err
			}
		}
	}
	return nil
}

// requireFetchItemCapabilities refuses a FETCH naming an item this session has
// not been offered.
func requireFetchItemCapabilities(c *conn, items []imap.FetchItem) error {
	if len(items) == 0 {
		return nil
	}
	advertised := advertisedCapabilities(c)
	for _, item := range items {
		gate, classified := fetchItemCapability(item)
		if !classified {
			return &imap.Error{
				Type: imap.ErrorTypeNo,
				Code: imap.CodeCannot,
				Text: fmt.Sprintf("unsupported fetch item %s", describeFetchItem(item)),
			}
		}
		if !gate(&c.state, advertised) {
			return &imap.Error{
				Type: imap.ErrorTypeNo,
				Code: imap.CodeCannot,
				Text: fmt.Sprintf("fetch item %s is not available in this session", describeFetchItem(item)),
			}
		}
	}
	return nil
}

// Wire-facing descriptions never expose implementation type names.
func describeCriterion(criterion imap.SearchCriteria) string {
	switch criterion := criterion.(type) {
	case imap.SearchKeyword:
		return string(criterion)
	case imap.SearchString:
		return string(criterion.Key)
	case imap.SearchDate:
		return string(criterion.Key)
	case imap.SearchSize:
		return string(criterion.Key)
	case imap.SearchWithin:
		return string(criterion.Key)
	case imap.SearchObjectID:
		return string(criterion.Key)
	case imap.SearchUIDBound:
		return string(criterion.Key)
	case imap.SearchModSeq:
		return "MODSEQ"
	case imap.SearchFuzzy:
		return "FUZZY"
	case imap.SearchSavedResult:
		return "$"
	case imap.SearchFilter:
		return "FILTER"
	default:
		return "search criterion"
	}
}

func describeFetchItem(item imap.FetchItem) string {
	switch item := item.(type) {
	case imap.FetchItemKeyword:
		return string(item)
	case *imap.FetchItemBodySection:
		return "BODY[...]"
	case *imap.FetchItemBodyStructure:
		return "BODYSTRUCTURE"
	case *imap.FetchItemBinarySection:
		if item != nil && item.Peek {
			return "BINARY.PEEK[...]"
		}
		return "BINARY[...]"
	case *imap.FetchItemBinarySectionSize:
		return "BINARY.SIZE[...]"
	case *imap.FetchItemPreview:
		return "PREVIEW"
	default:
		return "fetch data"
	}
}

// statusItemGates classify every known STATUS keyword. Unknown names and new
// argument-carrying types are refused until they have an explicit gate.
var statusItemGates = map[imap.StatusItemKeyword]keyGate{
	imap.StatusItemMessages:    baselineKey,
	imap.StatusItemUIDNext:     baselineKey,
	imap.StatusItemUIDValidity: baselineKey,
	imap.StatusItemUnseen:      baselineKey,
	imap.StatusItemRecent: func(state *sessionState, _ map[string]bool) bool {
		return state.revision != revisionIMAP4rev2
	},
	imap.StatusItemHighestModSeq: requiresToken("CONDSTORE"),
	imap.StatusItemAppendLimit:   requiresToken("APPENDLIMIT"),
	imap.StatusItemMailboxID:     requiresToken("OBJECTID"),
	imap.StatusItemSize: func(state *sessionState, advertised map[string]bool) bool {
		return state.revision == revisionIMAP4rev2 || advertised["STATUS=SIZE"]
	},
	imap.StatusItemDeleted: func(state *sessionState, advertised map[string]bool) bool {
		return state.revision == revisionIMAP4rev2 || advertised["QUOTA=RES-MESSAGE"]
	},
	imap.StatusItemDeletedStorage: requiresToken("QUOTA=RES-STORAGE"),
}

func statusItemCapability(item imap.StatusItem) (keyGate, bool) {
	keyword, ok := item.(imap.StatusItemKeyword)
	if !ok {
		return nil, false
	}
	gate, ok := statusItemGates[keyword]
	return gate, ok
}

func requireStatusItemCapabilities(c *conn, items []imap.StatusItem) error {
	advertised := advertisedCapabilities(c)
	for _, item := range items {
		gate, ok := statusItemCapability(item)
		if !ok || !gate(&c.state, advertised) {
			name := "status item"
			if keyword, ok := item.(imap.StatusItemKeyword); ok {
				name = string(keyword)
			}
			return fmt.Errorf("STATUS item %s is not available in this session", name)
		}
	}
	return nil
}
