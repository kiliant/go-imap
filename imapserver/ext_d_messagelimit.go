package imapserver

import (
	"context"
	"fmt"
	"math/bits"
	"slices"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/internal/imapwire"
)

// MESSAGELIMIT and SAVELIMIT (RFC 9738) limit how many messages one command
// processes.
//
// The backend supplies only the number. The framework already resolves every
// message set to UIDs before a backend call, so it can cut the set itself, and
// a backend never has to know that a limit applied. What it does with a command
// over the limit depends on whether the command is atomic:
//
//   - COPY, APPEND (with MULTIAPPEND) and UID FETCH with PARTIAL are refused
//     with a tagged NO, and nothing is done.
//   - FETCH, STORE, SEARCH, MOVE and UID EXPUNGE process the messages with the
//     highest UIDs and report the lowest processed one, so that the client can
//     continue below it.
//   - THREAD is refused in a mailbox with more messages than the limit
//     (section 3.3).
//   - EXPUNGE, CLOSE and STATUS must not be limited (section 3.1).
//
// Two commands are deliberately not limited. SORT runs over the whole mailbox:
// section 3.3 leaves it to the server whether it can do that, and a backend
// says so by witnessing SORT. ESEARCH (MULTISEARCH, RFC 7377) is not among the
// commands of RFC 9738, and the response code could not say which of several
// mailboxes its UID belongs to.

// CommandLimitSession is optional support for RFC 9738: a limit on the number
// of messages one command processes. A session that implements it and reports a
// limit makes the framework advertise and enforce MESSAGELIMIT or SAVELIMIT.
//
// The framework does all of the enforcement, and a backend's obligations are the
// same as without a limit. For a command that the limit applies to, the set
// passed to Fetch, Store, Copy, Move or Expunge is within the limit. That is not
// a bound on every call a backend receives:
//
//   - Calls that the framework makes for another reason are not limited, such as
//     those for QRESYNC resynchronisation, NOTIFY and flag updates.
//   - SORT and MULTISEARCH are not limited. A backend that witnesses SORT must
//     be able to sort a mailbox larger than the limit, and one that implements
//     [MultiSearchSession] must be able to search one. Withdraw the capability
//     through [CapabilityFilter] otherwise.
//   - EXPUNGE and CLOSE are not limited, because RFC 9738 forbids it.
//
// Before a UID EXPUNGE whose set is larger than a MESSAGELIMIT, the framework
// calls [SelectedMailbox.Search] to find the \Deleted messages in it.
//
// RFC 9738 section 3 says that a limit should not be lower than 1000. Clients
// that do not know the extension see only the messages with the highest UIDs in
// a mailbox larger than a MESSAGELIMIT, so section 4.2 advises caution when
// introducing one. SAVELIMIT has no such effect.
type CommandLimitSession interface {
	// CommandLimits returns the limits of this session. A nil result means no
	// limit. The framework calls it after authentication, unless
	// [CapabilityFilter] withdraws both capabilities. A later release may call
	// it again during the session; the most recent result applies.
	//
	// An error of any kind goes to [Options.OnError] and does not fail the
	// authentication: the session then has no limit and advertises none.
	CommandLimits(ctx context.Context, options *CommandLimitsOptions) (*CommandLimits, error)
}

// CommandLimitsOptions configures the limit query. A nil pointer selects the
// defaults.
// Construct with keyed fields only; fields may be added in a future release.
type CommandLimitsOptions struct{ _ struct{} }

// CommandLimits holds the limits that apply to each single command.
// Construct with keyed fields only; fields may be added in a future release.
type CommandLimits struct {
	// Messages is the largest number of messages one command may process,
	// advertised as MESSAGELIMIT=<n>. Zero means no limit, because the protocol
	// cannot express a limit of zero.
	Messages uint32
	// MessagesSaveOnly applies Messages to COPY and APPEND only, advertised as
	// SAVELIMIT=<n> in place of MESSAGELIMIT.
	MessagesSaveOnly bool
	_                struct{}
}

// The names of the two capabilities. Their wire form carries the limit as a
// value; see capabilityTokens.
const (
	capabilityMessageLimit = "MESSAGELIMIT"
	capabilitySaveLimit    = "SAVELIMIT"
)

func init() {
	limited := func(name string) func(*sessionState, *Server) bool {
		return func(state *sessionState, _ *Server) bool {
			return state != nil && state.limits.Messages != 0 && state.limits.capability() == name
		}
	}
	value := func(state *sessionState) string { return fmt.Sprint(state.limits.Messages) }
	registerCapabilities(
		capabilityDescriptor{
			Name: capabilityMessageLimit, States: stateMaskAuthenticated | stateMaskSelected,
			RequiresBackend: sessionImplements[CommandLimitSession](),
			Available:       limited(capabilityMessageLimit), Value: value,
		},
		capabilityDescriptor{
			Name: capabilitySaveLimit, States: stateMaskAuthenticated | stateMaskSelected,
			RequiresBackend: sessionImplements[CommandLimitSession](),
			Available:       limited(capabilitySaveLimit), Value: value,
		},
	)
}

// capability names the capability that advertises the message limit.
func (l CommandLimits) capability() string {
	if l.MessagesSaveOnly {
		return capabilitySaveLimit
	}
	return capabilityMessageLimit
}

// resolveCommandLimits asks a new session for its limits. It runs once per
// authentication and not while capabilities are derived, because that happens
// for almost every command.
func resolveCommandLimits(ctx context.Context, c *conn) {
	session, ok := c.state.session.(CommandLimitSession)
	if !ok {
		return
	}
	// A filter that withdraws both capabilities leaves nothing to ask for.
	if !backendAllowsCapability(ctx, &c.state, c.server.backend, capabilityMessageLimit) &&
		!backendAllowsCapability(ctx, &c.state, c.server.backend, capabilitySaveLimit) {
		return
	}
	limits, err := session.CommandLimits(ctx, nil)
	if err != nil {
		// Not reportBackendError: it leaves out errors that a client sees as a
		// refusal, and nothing tells the client about this one.
		c.reportCleanupError("COMMAND LIMITS", err)
		return
	}
	if limits != nil {
		c.state.limits = *limits
	}
}

// exceedsMessageLimit reports whether a command that processes count messages
// is over the limit of this session. saves says that the command is COPY or
// APPEND, to which SAVELIMIT applies as well.
//
// A limit the session does not advertise is not enforced: a client could not
// make sense of the response. That covers a limit withdrawn by CapabilityFilter.
func (c *conn) exceedsMessageLimit(ctx context.Context, count int, saves bool) bool {
	limits := c.state.limits
	if limits.Messages == 0 || uint64(count) <= uint64(limits.Messages) || limits.MessagesSaveOnly && !saves {
		return false
	}
	return slices.Contains(deriveCapabilitiesContext(ctx, &c.state, c.server), limits.capability())
}

// messageLimitHit describes a command that processed only part of its messages.
// A nil value means that the command was not limited.
type messageLimitHit struct {
	limit  uint32
	lowest imap.UID
}

func (h *messageLimitHit) args() string { return fmt.Sprintf("%d %d", h.limit, h.lowest) }

// limitMessages cuts an ascending UID list to the messages with the highest
// UIDs, which RFC 9738 section 3.1 requires to be processed first.
func (c *conn) limitMessages(ctx context.Context, ordered []imap.UID) ([]imap.UID, *messageLimitHit) {
	if !c.exceedsMessageLimit(ctx, len(ordered), false) {
		return ordered, nil
	}
	// The list is longer than the limit, so the limit fits an int.
	kept := ordered[len(ordered)-int(c.state.limits.Messages):]
	return kept, &messageLimitHit{limit: c.state.limits.Messages, lowest: kept[0]}
}

// messageLimitRefusal is the error for a command that is not processed at all.
// lowest is the UID down to which the command would have been within the limit,
// or zero when no UID can be given.
func (c *conn) messageLimitRefusal(lowest imap.UID, text string) error {
	args := fmt.Sprint(c.state.limits.Messages)
	if lowest != 0 {
		args = (&messageLimitHit{limit: c.state.limits.Messages, lowest: lowest}).args()
	}
	return &imap.Error{Type: imap.ErrorTypeNo, Code: imap.CodeMessageLimit, CodeArgs: args, Text: text}
}

// writeLimitedCompletion completes a successful command. code and args are the
// response code the command has of its own, if any.
//
// A tagged response carries one code. RFC 9738 section 3.1 settles the conflict
// with EXPUNGEISSUED: that code stays in the tagged OK, and MESSAGELIMIT goes in
// an untagged NO before it. MODIFIED and HIGHESTMODSEQ are handled the same way,
// because RFC 7162 requires them in the tagged OK too.
func writeLimitedCompletion(c *conn, command *queuedCommand, hit *messageLimitHit, code imap.ResponseCode, args string) error {
	text := command.name + " completed"
	if hit != nil {
		limited := fmt.Sprintf("%s completed for %d messages only", command.name, hit.limit)
		if code == "" {
			return writeTaggedCondition(c, command.tag, "OK", imap.CodeMessageLimit, hit.args(), limited)
		}
		c.encoder.BeginResponse(imapwire.ResponseUntagged, "").RespCond(imapwire.RespCond{
			Status: "NO",
			Text:   imapwire.RespText{Code: string(imap.CodeMessageLimit), Args: hit.args(), Text: limited},
		}).CRLF()
	}
	if code == "" {
		return c.writeTagged(command.tag, "OK", text)
	}
	return writeTaggedCondition(c, command.tag, "OK", code, args, text)
}

// limitSearch restricts a normalised criteria tree to as many messages as one
// SEARCH may examine. The limit counts the messages searched, not the messages
// matched (RFC 9738 section 3.1).
func (c *conn) limitSearch(ctx context.Context, criteria imap.SearchCriteria) (imap.SearchCriteria, *messageLimitHit) {
	uids := c.state.selected.uids
	if !c.exceedsMessageLimit(ctx, len(uids), false) {
		return criteria, nil
	}
	scope, _ := searchScope(criteria, uids)
	first := scope.nthFromEnd(int(c.state.limits.Messages))
	if first <= 0 || !scope.anyBefore(first) {
		return criteria, nil
	}
	// Every match is in scope, so one range is enough to leave out the rest.
	hit := &messageLimitHit{limit: c.state.limits.Messages, lowest: uids[first]}
	bounded := imap.SearchUID{Set: imap.UIDSetRange(hit.lowest, uids[len(uids)-1])}
	return imap.SearchAnd{bounded, criteria}, hit
}

// messageScope is a set of positions in a selection's UID list.
type messageScope struct {
	words []uint64
	size  int
}

func newMessageScope(size int) messageScope {
	return messageScope{words: make([]uint64, (size+63)/64), size: size}
}

// add inserts the positions from first up to but not including end.
func (s messageScope) add(first, end int) {
	for first < end {
		word, offset := first/64, first%64
		count := min(64-offset, end-first)
		s.words[word] |= (^uint64(0) >> (64 - count)) << offset
		first += count
	}
}

func (s messageScope) complement() {
	for i := range s.words {
		s.words[i] = ^s.words[i]
	}
	if tail := s.size % 64; tail != 0 {
		s.words[len(s.words)-1] &= ^uint64(0) >> (64 - tail)
	}
}

// nthFromEnd returns the n-th highest position, or -1 if there are fewer.
func (s messageScope) nthFromEnd(n int) int {
	for i := len(s.words) - 1; i >= 0; i-- {
		word := s.words[i]
		if count := bits.OnesCount64(word); count < n {
			n -= count
			continue
		}
		for ; n > 1; n-- {
			word &^= 1 << (bits.Len64(word) - 1)
		}
		return i*64 + bits.Len64(word) - 1
	}
	return -1
}

func (s messageScope) anyBefore(position int) bool {
	for i, word := range s.words[:position/64+1] {
		if i == position/64 {
			word &= 1<<(position%64) - 1
		}
		if word != 0 {
			return true
		}
	}
	return false
}

// searchScope returns the messages a server has to look at to answer criteria:
// those that the UID keys do not rule out. exact means that the scope is the
// result itself, because only UID keys and ALL decide it. Only then can NOT
// invert it; otherwise NOT has to look at every message.
//
// criteria must be normalised, so sequence numbers, "$" and the UIDAFTER and
// UIDBEFORE keys are UID sets already.
func searchScope(criteria imap.SearchCriteria, uids []imap.UID) (scope messageScope, exact bool) {
	scope = newMessageScope(len(uids))
	switch criteria := criteria.(type) {
	case imap.SearchUID:
		for _, r := range criteria.Set {
			first, last := min(r.Start, r.Stop), max(r.Start, r.Stop)
			from, _ := slices.BinarySearch(uids, first)
			to, found := slices.BinarySearch(uids, last)
			if found {
				to++
			}
			scope.add(from, to)
		}
		return scope, true
	case imap.SearchAnd:
		scope.add(0, scope.size)
		exact = true
		for _, child := range criteria {
			part, partExact := searchScope(child, uids)
			for i := range scope.words {
				scope.words[i] &= part.words[i]
			}
			exact = exact && partExact
		}
		return scope, exact
	case imap.SearchOr:
		left, leftExact := searchScope(criteria.Left, uids)
		right, rightExact := searchScope(criteria.Right, uids)
		for i := range left.words {
			left.words[i] |= right.words[i]
		}
		return left, leftExact && rightExact
	case imap.SearchNot:
		if part, partExact := searchScope(criteria.Criteria, uids); partExact {
			part.complement()
			return part, true
		}
	case imap.SearchFuzzy:
		scope, _ = searchScope(criteria.Criteria, uids)
		return scope, false
	}
	scope.add(0, scope.size)
	return scope, criteria == imap.SearchCriteria(imap.SearchAll)
}

// limitUIDExpunge restricts UID EXPUNGE to as many \Deleted messages as one
// command may remove. Only \Deleted messages count (RFC 9738 section 3.1), and
// the framework does not track flags, so it asks the backend which they are.
// Passing on exactly those keeps the command within the limit even if another
// session marks more messages meanwhile.
func (c *conn) limitUIDExpunge(ctx context.Context, set imap.UIDSet, ordered []imap.UID) (imap.UIDSet, *messageLimitHit, error) {
	if !c.exceedsMessageLimit(ctx, len(ordered), false) {
		return set, nil, nil
	}
	query := newSearchQuery(imap.SearchAnd{imap.SearchUID{Set: set}, imap.SearchDeleted}, c.state.selected.uids, nil)
	result, err := c.state.selected.mailbox.Search(ctx, query, &SearchOptions{})
	if err != nil {
		return nil, nil, err
	}
	if result == nil {
		return nil, nil, fmt.Errorf("imapserver: backend SEARCH returned nil")
	}
	deleted := slices.Clone(result.UIDs)
	slices.Sort(deleted)
	deleted = slices.DeleteFunc(slices.Compact(deleted), func(uid imap.UID) bool {
		_, requested := slices.BinarySearch(ordered, uid)
		return !requested
	})
	kept, hit := c.limitMessages(ctx, deleted)
	return imap.UIDSetNum(kept...), hit, nil
}

// resolveUIDBound rewrites a UIDAFTER or UIDBEFORE key as a UID set, so a
// backend never sees it. The rewrite does not depend on the mailbox: an upper
// bound of "*" would match the last message even when its UID is not greater.
func resolveUIDBound(bound imap.SearchUIDBound) imap.SearchCriteria {
	const highest = ^imap.UID(0)
	switch {
	case bound.Key == imap.SearchUIDBoundKeyAfter && bound.UID < highest:
		return imap.SearchUID{Set: imap.UIDSetRange(bound.UID+1, highest)}
	case bound.Key == imap.SearchUIDBoundKeyBefore && bound.UID > 1:
		return imap.SearchUID{Set: imap.UIDSetRange(1, bound.UID-1)}
	}
	return imap.SearchNot{Criteria: imap.SearchAll}
}

// resolveUIDBounds applies resolveUIDBound at every depth. MULTISEARCH needs it
// for criteria that are not bound to the selection and so are not normalised.
func resolveUIDBounds(criteria imap.SearchCriteria) imap.SearchCriteria {
	if children, rebuild := searchCriteriaChildren(criteria); rebuild != nil {
		resolved := make([]imap.SearchCriteria, len(children))
		for i, child := range children {
			resolved[i] = resolveUIDBounds(child)
		}
		return rebuild(resolved)
	}
	if bound, ok := criteria.(imap.SearchUIDBound); ok {
		return resolveUIDBound(bound)
	}
	return criteria
}
