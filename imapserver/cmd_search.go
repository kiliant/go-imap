package imapserver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/internal/imapcodec"
	"github.com/kiliant/go-imap/internal/imapwire"
)

type searchArgs struct {
	charset string
	// extended records that a RETURN clause was present, which selects the
	// ESEARCH response shape. See ext_a_esearch.go.
	extended      bool
	returnOptions []string
	// partial is PARTIAL's requested window. See ext_c_partial.go.
	partial  *searchPartialRange
	criteria imap.SearchCriteria
	modSeq   uint64 // response data derived after SEARCH, never a return option
	// relevancy holds one RELEVANCY score per result message, in result order,
	// when the option was requested. See ext_c_relevancy.go.
	relevancy []uint8
	// limited says that a message limit cut the search short.
	// See ext_d_messagelimit.go.
	limited *messageLimitHit
}

func parseSearch(decoder *imapwire.Decoder) (any, int64, error) {
	if !decoder.ExpectSP() {
		return nil, 0, decoder.Err()
	}
	args := &searchArgs{}
	if err := parseSearchReturnOptions(decoder, args); err != nil {
		return nil, 0, err
	}
	if searchStartsWithCharset(decoder) {
		var keyword string
		if !decoder.ExpectAtom(&keyword) || !decoder.ExpectSP() || !decoder.ExpectAstring(&args.charset) || !decoder.ExpectSP() {
			return nil, 0, decoder.Err()
		}
	}
	criteria, err := imapcodec.ReadSearchCriteria(decoder)
	if err != nil {
		return nil, 0, err
	}
	if !decoder.ExpectCRLF() {
		return nil, 0, decoder.Err()
	}
	args.criteria = criteria
	return args, int64(len(args.charset) + 64), nil
}

// validateUTF8AcceptCharset applies RFC 9755 section 3: once UTF8=ACCEPT is
// enabled, search strings are UTF-8, so an optional CHARSET (SEARCH,
// MULTISEARCH) conflicts and a mandatory one (SORT, THREAD) must be UTF-8.
func validateUTF8AcceptCharset(c *conn, charset string, mandatory bool) error {
	if !c.state.enabledCapability("UTF8=ACCEPT") {
		return nil
	}
	if mandatory && !strings.EqualFold(charset, "UTF-8") {
		return fmt.Errorf("charset %s conflicts with UTF8=ACCEPT; use UTF-8", charset)
	}
	if !mandatory && charset != "" {
		return fmt.Errorf("CHARSET is not allowed after ENABLE UTF8=ACCEPT")
	}
	return nil
}

func searchStartsWithCharset(decoder *imapwire.Decoder) bool {
	return decoder.PeekAtomEqual("CHARSET")
}

func handleSearch(ctx context.Context, c *conn, command *queuedCommand) error {
	args, _ := command.args.(*searchArgs)
	if args == nil || args.criteria == nil {
		return c.writeBad(command.tag, "invalid SEARCH arguments")
	}
	if err := requireUIDSearchCriteria(c, args.criteria); err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	c.saveSearchOnNO = slices.Contains(args.returnOptions, searchReturnSave)
	defer func() { c.saveSearchOnNO = false }()
	if err := requireUIDCommand(c, command); err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	if err := validateSearchReturnOptions(c, args); err != nil {
		return c.writeBad(command.tag, err.Error())
	}
	if err := validateContextTag(c, command.tag, args.returnOptions); err != nil {
		return c.writeBad(command.tag, err.Error())
	}
	if err := validateUTF8AcceptCharset(c, args.charset, false); err != nil {
		return c.writeBad(command.tag, err.Error())
	}
	// FILTERS substitutes stored criteria before the backend sees the tree.
	// See ext_e_comparator.go.
	criteria, err := applySearchFilters(ctx, c, args.criteria)
	if err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	// After substitution, not before: a FILTERS expansion can itself contain an
	// extension key, and gating the unexpanded tree would miss it.
	if err := requireCriteriaCapabilities(c, criteria); err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	if err := requireRelevancyFuzzy(args.returnOptions, criteria); err != nil {
		return c.writeBad(command.tag, err.Error())
	}
	if err := validateSelectedCondStoreUse(ctx, c, searchHasModSeq(criteria), "SEARCH MODSEQ"); err != nil {
		return writeCondStoreUseError(c, command.tag, command.name, err)
	}
	query := newSearchQuery(criteria, c.state.selected.uids, c.state.selected.savedSearch)
	args.criteria, args.limited = c.limitSearch(ctx, query.Criteria())
	if args.limited != nil {
		query = &SearchQuery{criteria: args.criteria}
	}
	wantRelevancy := slices.Contains(args.returnOptions, searchReturnRelevancy)
	result, err := c.state.selected.mailbox.Search(ctx, query, &SearchOptions{Charset: args.charset, ReturnRelevancy: wantRelevancy})
	if err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	if result == nil {
		return writeBackendError(c, command.tag, command.name, fmt.Errorf("imapserver: backend SEARCH returned nil"))
	}
	if len(result.UIDs) > maxCommandSearchResults {
		return writeTaggedCondition(c, command.tag, "NO", imap.CodeLimit, "", "SEARCH result limit exceeded")
	}
	var scores map[imap.UID]uint8
	if wantRelevancy {
		if scores, err = pairRelevancy(result.UIDs, result.Relevancy, "SEARCH"); err != nil {
			return writeBackendError(c, command.tag, command.name, err)
		}
	}
	uids := slices.Clone(result.UIDs)
	slices.Sort(uids)
	uids = slices.Compact(uids)
	numbers := make([]uint32, 0, len(uids))
	present := make([]imap.UID, 0, len(uids))
	for _, uid := range uids {
		if uid == 0 {
			return writeBackendError(c, command.tag, command.name, fmt.Errorf("imapserver: backend SEARCH returned UID zero"))
		}
		seqNum, ok := c.state.selected.sequence(uid)
		if !ok {
			continue
		}
		present = append(present, uid)
		if commandUsesUIDs(command) {
			numbers = append(numbers, uint32(uid))
		} else {
			numbers = append(numbers, uint32(seqNum))
		}
	}
	if wantRelevancy {
		args.relevancy = alignRelevancy(present, scores)
	}
	if searchHasModSeq(criteria) && len(present) > 0 {
		args.modSeq, err = searchResponseModSeq(ctx, c, args, result, present)
		if err != nil {
			return writeBackendError(c, command.tag, command.name, err)
		}
	}
	if err := writeSearchResponse(c, command, args, present, numbers); err != nil {
		return err
	}
	if err := c.drainBeforeCompletion(command, updateAccounting{}); err != nil {
		return err
	}
	if err := writeLimitedCompletion(c, command, args.limited, "", ""); err != nil {
		return err
	}
	return c.drainUpdates(updateAccounting{})
}
