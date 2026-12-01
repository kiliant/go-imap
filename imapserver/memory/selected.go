package memory

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/imapserver"
	servermessage "github.com/kiliant/go-imap/imapserver/message"
)

type message struct {
	recent       bool
	uid          imap.UID
	flags        []imap.Flag
	internalDate time.Time
	raw          []byte
	analysis     *servermessage.Message
	// modSeq is the CONDSTORE modification sequence, bumped on every change to
	// this message's flags. See ext_b.go.
	modSeq uint64
	// saveDate is when the message was placed in this mailbox, which SAVEDATE
	// distinguishes from the internal date the message carries.
	saveDate time.Time
}

type selected struct {
	session  *session
	mailbox  *mailbox
	readOnly bool
	closed   bool
	recent   map[imap.UID]bool
}

func (s *selected) Fetch(ctx context.Context, writer *imapserver.FetchWriter, uids imap.UIDSet, options *imapserver.FetchOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.session.account.mu.Lock()
	if s.closed {
		s.session.account.mu.Unlock()
		return noError(imap.CodeClosed, "mailbox is no longer selected")
	}
	items := []imap.FetchItem{imap.FetchItemUID, imap.FetchItemFlags}
	if options != nil && len(options.Items) != 0 {
		items = options.Items
	}
	var results []*imap.FetchMessageData
	var flagUpdates []imapserver.Update
	changedSince := uint64(0)
	var origin imapserver.ChangeToken
	if options != nil {
		changedSince = options.ChangedSince
		origin = options.Origin
	}
	// Build every result before marking anything \Seen: a later failure must
	// not leave an earlier message's flag change stored but unpublished.
	type built struct {
		msg       *message
		data      *imap.FetchMessageData
		marksSeen bool
	}
	var pending []built
	for i, msg := range s.mailbox.messages {
		if !uids.Contains(msg.uid) {
			continue
		}
		// CONDSTORE's CHANGEDSINCE restricts the result to messages modified
		// after the client's modification sequence. RFC 7162 section 3.1.4.
		if changedSince != 0 && msg.modSeq <= changedSince {
			continue
		}
		data, marksSeen, err := fetchMessageData(ctx, msg, imap.SeqNum(i+1), items)
		if err != nil {
			s.session.account.mu.Unlock()
			return err
		}
		pending = append(pending, built{msg: msg, data: data, marksSeen: marksSeen})
	}
	for _, p := range pending {
		msg, data := p.msg, p.data
		if p.marksSeen && !s.readOnly && !imap.ContainsFlag(msg.flags, imap.FlagSeen) {
			msg.flags = append(msg.flags, imap.FlagSeen)
			msg.modSeq = bumpModSeqLocked(s.mailbox)
			if _, requested := data.Items[imap.FetchDataKey(imap.FetchItemFlags)]; requested {
				data.Items[imap.FetchDataKey(imap.FetchItemFlags)] = []imap.FetchData{imap.FetchDataFlags(cloneFlags(msg.flags))}
			}
			if _, requested := data.Items[imap.FetchDataKey(imap.FetchItemModSeq)]; requested {
				data.Items[imap.FetchDataKey(imap.FetchItemModSeq)] = []imap.FetchData{imap.FetchDataModSeq(msg.modSeq)}
			}
			flagUpdates = append(flagUpdates, &imapserver.UpdateFlags{UID: msg.uid, Flags: cloneFlags(msg.flags), ModSeq: msg.modSeq})
		}
		s.decorateRecent(data, msg.uid)
		results = append(results, data)
	}
	if len(flagUpdates) != 0 {
		batch := advanceLocked(s.mailbox, origin, flagUpdates)
		publishLocked(s.mailbox, batch)
	}
	s.session.account.mu.Unlock()
	for _, data := range results {
		if err := writer.WriteMessage(ctx, data); err != nil {
			return err
		}
	}
	return nil
}

func (s *selected) Search(ctx context.Context, query *imapserver.SearchQuery, options *imapserver.SearchOptions) (*imapserver.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.session.account.mu.Lock()
	if s.closed {
		s.session.account.mu.Unlock()
		return nil, noError(imap.CodeClosed, "mailbox is no longer selected")
	}
	criteria := query.Criteria()
	if criteria == nil {
		criteria = imap.SearchAll
	}
	charset := ""
	if options != nil {
		charset = options.Charset
	}
	// Validate the request even when the mailbox has no messages. Charset
	// support must not depend on whether the per-message loop runs.
	empty, err := servermessage.Analyze(ctx, bytes.NewReader(nil), 0, nil)
	if err == nil {
		_, err = servermessage.Match(ctx, empty, servermessage.Metadata{}, criteria, &servermessage.MatchOptions{Charset: charset, Comparator: s.session.comparator})
	}
	if err != nil {
		s.session.account.mu.Unlock()
		return nil, err
	}
	var matches []imap.UID
	var highest uint64
	needsEmailID := searchNeedsEmailID(criteria)
	for i, msg := range s.mailbox.messages {
		metadata := searchMetadata(i, msg, s.recentFlags(msg.uid, msg.flags), needsEmailID)
		matched, err := servermessage.Match(ctx, msg.analysis, metadata, criteria, &servermessage.MatchOptions{Charset: charset, Comparator: s.session.comparator})
		if err != nil {
			s.session.account.mu.Unlock()
			return nil, err
		}
		if matched {
			matches = append(matches, msg.uid)
			highest = max(highest, msg.modSeq)
		}
	}
	s.session.account.mu.Unlock()
	result := &imapserver.SearchResult{UIDs: matches, ModSeq: highest}
	if options != nil && options.ReturnRelevancy {
		result.Relevancy = exactRelevancy(len(matches))
	}
	return result, nil
}

// exactRelevancy scores n matches for RFC 6203's RELEVANCY. The shared
// evaluator answers FUZZY with exact matches, so every match is as relevant
// as a match can be.
func exactRelevancy(n int) []uint8 {
	scores := make([]uint8, n)
	for i := range scores {
		scores[i] = 100
	}
	return scores
}

// Avoid hashing every message for searches that do not use its object ID.
// searchMetadata is the evaluator input for the message at index i, shared by
// SEARCH, SORT, THREAD and MULTISEARCH so that each selects the same messages.
// Computing an EMAILID costs a digest, so it is filled only when asked for.
func searchMetadata(i int, msg *message, flags []imap.Flag, needsEmailID bool) servermessage.Metadata {
	metadata := servermessage.Metadata{
		SeqNum:       imap.SeqNum(i + 1),
		UID:          msg.uid,
		Flags:        flags,
		InternalDate: msg.internalDate,
		RFC822Size:   int64(len(msg.raw)),
		ModSeq:       msg.modSeq,
		SaveDate:     saveDateOf(msg),
	}
	if needsEmailID {
		metadata.EmailID = emailID(msg)
	}
	return metadata
}

func searchNeedsEmailID(criteria imap.SearchCriteria) bool {
	switch criteria := criteria.(type) {
	case imap.SearchObjectID:
		return criteria.Key == imap.SearchObjectIDKeyEmail
	case imap.SearchAnd:
		return slices.ContainsFunc(criteria, searchNeedsEmailID)
	case imap.SearchOr:
		return searchNeedsEmailID(criteria.Left) || searchNeedsEmailID(criteria.Right)
	case imap.SearchNot:
		return searchNeedsEmailID(criteria.Criteria)
	case imap.SearchFuzzy:
		return searchNeedsEmailID(criteria.Criteria)
	}
	return false
}

func (s *selected) Store(ctx context.Context, writer *imapserver.FetchWriter, uids imap.UIDSet, store *imapserver.StoreFlags, options *imapserver.StoreOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.readOnly {
		return noError(imap.CodeReadOnly, "mailbox is read-only")
	}
	if store == nil {
		return noError(imap.CodeClientBug, "nil STORE flags")
	}
	s.session.account.mu.Lock()
	if s.closed {
		s.session.account.mu.Unlock()
		return noError(imap.CodeClosed, "mailbox is no longer selected")
	}
	var origin imapserver.ChangeToken
	silent := false
	if options != nil {
		origin, silent = options.Origin, options.Silent
	}
	var changes []imapserver.Update
	var results []*imap.FetchMessageData
	beforeFlags := mailboxFlagsLocked(s.mailbox)
	for i, msg := range s.mailbox.messages {
		if !uids.Contains(msg.uid) {
			continue
		}
		flags, err := applyStoreFlags(msg.flags, store)
		if err != nil {
			s.session.account.mu.Unlock()
			return err
		}
		msg.flags = flags
		ensureMailboxFlagsLocked(s.mailbox, flags)
		msg.modSeq = bumpModSeqLocked(s.mailbox)
		changes = append(changes, &imapserver.UpdateFlags{UID: msg.uid, Flags: cloneFlags(flags), ModSeq: msg.modSeq})
		if !silent {
			data := flagsFetchData(imap.SeqNum(i+1), msg)
			s.decorateRecent(data, msg.uid)
			results = append(results, data)
		}
	}
	afterFlags := mailboxFlagsLocked(s.mailbox)
	if !slices.Equal(beforeFlags, afterFlags) {
		changes = append([]imapserver.Update{&imapserver.UpdateMailboxFlags{Flags: afterFlags}}, changes...)
	}
	if len(changes) != 0 {
		batch := advanceLocked(s.mailbox, origin, changes)
		publishLocked(s.mailbox, batch)
	}
	s.session.account.mu.Unlock()
	for _, data := range results {
		if err := writer.WriteMessage(ctx, data); err != nil {
			return err
		}
	}
	return nil
}

func (s *selected) Copy(ctx context.Context, uids imap.UIDSet, destination string, options *imapserver.CopyOptions) (*imap.CopyData, error) {
	var origin imapserver.ChangeToken
	if options != nil {
		origin = options.Origin
	}
	return s.copyOrMove(ctx, uids, destination, origin, false)
}

func (s *selected) Move(ctx context.Context, uids imap.UIDSet, destination string, options *imapserver.MoveOptions) (*imap.CopyData, error) {
	if s.readOnly {
		return nil, noError(imap.CodeReadOnly, "mailbox is read-only")
	}
	var origin imapserver.ChangeToken
	if options != nil {
		origin = options.Origin
	}
	return s.copyOrMove(ctx, uids, destination, origin, true)
}

func (s *selected) copyOrMove(ctx context.Context, uids imap.UIDSet, destination string, origin imapserver.ChangeToken, move bool) (*imap.CopyData, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.session.account.mu.Lock()
	defer s.session.account.mu.Unlock()
	if s.closed {
		return nil, noError(imap.CodeClosed, "mailbox is no longer selected")
	}
	destinationMailbox := s.session.account.mailboxes[mailboxKey(destination)]
	if destinationMailbox == nil {
		return nil, noError(imap.CodeTryCreate, "destination mailbox does not exist")
	}
	var sources, destinations []imap.UID
	var additions []imapserver.Update
	var removals []imapserver.Update
	beforeFlags := mailboxFlagsLocked(destinationMailbox)
	original := append([]*message(nil), s.mailbox.messages...)
	retained := make([]*message, 0, len(original))
	for _, msg := range original {
		if !uids.Contains(msg.uid) {
			if move {
				retained = append(retained, msg)
			}
			continue
		}
		uid := destinationMailbox.uidNext
		destinationMailbox.uidNext++
		clone := *msg
		clone.uid = uid
		clone.saveDate = time.Now()
		clone.recent = true
		clone.modSeq = bumpModSeqLocked(destinationMailbox)
		clone.flags = cloneFlags(msg.flags)
		destinationMailbox.messages = append(destinationMailbox.messages, &clone)
		ensureMailboxFlagsLocked(destinationMailbox, clone.flags)
		sources, destinations = append(sources, msg.uid), append(destinations, uid)
		additions = append(additions, &imapserver.UpdateAdd{UIDs: []imap.UID{uid}})
		if move {
			// RFC 7162 section 3.2: a MOVE is a removal from the source at a
			// new modification sequence, which QRESYNC reports as VANISHED.
			recordVanishedLocked(s.mailbox, msg.uid)
			removals = append(removals, &imapserver.UpdateExpunge{UID: msg.uid})
		}
	}
	if move && destinationMailbox == s.mailbox && len(additions) > 0 {
		s.mailbox.messages = append(retained, destinationMailbox.messages[len(original):]...)
		if !slices.Equal(beforeFlags, mailboxFlagsLocked(destinationMailbox)) {
			additions = append([]imapserver.Update{&imapserver.UpdateMailboxFlags{Flags: mailboxFlagsLocked(destinationMailbox)}}, additions...)
		}
		publishLocked(s.mailbox, advanceLocked(s.mailbox, origin, append(removals, additions...)))
		return &imap.CopyData{HasUIDs: true, UIDValidity: s.mailbox.uidValidity, SourceUIDs: imap.UIDSetNum(sources...), DestinationUIDs: imap.UIDSetNum(destinations...)}, nil
	}
	if len(additions) != 0 {
		if !slices.Equal(beforeFlags, mailboxFlagsLocked(destinationMailbox)) {
			additions = append([]imapserver.Update{&imapserver.UpdateMailboxFlags{Flags: mailboxFlagsLocked(destinationMailbox)}}, additions...)
		}
		publishLocked(destinationMailbox, advanceLocked(destinationMailbox, origin, additions))
	}
	if move && len(removals) != 0 {
		if destinationMailbox == s.mailbox {
			retained = append(retained, destinationMailbox.messages[len(original):]...)
		}
		s.mailbox.messages = retained
		publishLocked(s.mailbox, advanceLocked(s.mailbox, origin, removals))
	}
	return &imap.CopyData{
		HasUIDs:         len(sources) != 0,
		UIDValidity:     destinationMailbox.uidValidity,
		SourceUIDs:      imap.UIDSetNum(sources...),
		DestinationUIDs: imap.UIDSetNum(destinations...),
	}, nil
}

func (s *selected) Expunge(ctx context.Context, writer *imapserver.ExpungeWriter, uids *imap.UIDSet, options *imapserver.ExpungeOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.readOnly {
		return noError(imap.CodeReadOnly, "mailbox is read-only")
	}
	s.session.account.mu.Lock()
	if s.closed {
		s.session.account.mu.Unlock()
		return noError(imap.CodeClosed, "mailbox is no longer selected")
	}
	var origin imapserver.ChangeToken
	if options != nil {
		origin = options.Origin
	}
	var removed []imap.UID
	var changes []imapserver.Update
	retained := s.mailbox.messages[:0]
	for _, msg := range s.mailbox.messages {
		selected := uids == nil || uids.Contains(msg.uid)
		if selected && imap.ContainsFlag(msg.flags, imap.FlagDeleted) {
			removed = append(removed, msg.uid)
			recordVanishedLocked(s.mailbox, msg.uid)
			changes = append(changes, &imapserver.UpdateExpunge{UID: msg.uid})
			continue
		}
		retained = append(retained, msg)
	}
	s.mailbox.messages = retained
	if len(changes) != 0 {
		publishLocked(s.mailbox, advanceLocked(s.mailbox, origin, changes))
	}
	s.session.account.mu.Unlock()
	for _, uid := range removed {
		if err := writer.WriteExpunge(ctx, uid, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *selected) Unselect(ctx context.Context, _ *imapserver.UnselectOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.session.account.mu.Lock()
	defer s.session.account.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	delete(s.mailbox.watchers, s)
	delete(s.session.selections, s)
	return nil
}

func revision(value uint64) imapserver.MailboxRevision {
	return imapserver.MailboxRevision(strconv.FormatUint(value, 10))
}

func advanceLocked(m *mailbox, origin imapserver.ChangeToken, changes []imapserver.Update) *imapserver.UpdateBatch {
	before := revision(m.revision)
	m.revision++
	return &imapserver.UpdateBatch{Before: before, After: revision(m.revision), Origin: origin, Changes: changes}
}

func cloneFlags(flags []imap.Flag) []imap.Flag { return append([]imap.Flag(nil), flags...) }

func applyStoreFlags(current []imap.Flag, store *imapserver.StoreFlags) ([]imap.Flag, error) {
	switch store.Op {
	case imapserver.StoreFlagsSet:
		return uniqueFlags(store.Flags), nil
	case imapserver.StoreFlagsAdd:
		return uniqueFlags(append(cloneFlags(current), store.Flags...)), nil
	case imapserver.StoreFlagsRemove:
		out := cloneFlags(current)
		for _, remove := range store.Flags {
			out = slices.DeleteFunc(out, func(flag imap.Flag) bool { return flag.Equal(remove) })
		}
		return out, nil
	default:
		return nil, noError(imap.CodeClientBug, fmt.Sprintf("unknown STORE operation %q", store.Op))
	}
}

func uniqueFlags(flags []imap.Flag) []imap.Flag {
	var out []imap.Flag
	for _, flag := range flags {
		if !imap.ContainsFlag(out, flag) && !flag.Equal(imap.FlagRecent) {
			out = append(out, flag)
		}
	}
	return out
}

var (
	_ imapserver.SelectedMailbox = (*selected)(nil)
	_ imapserver.MoveMailbox     = (*selected)(nil)
)

// flagsFetchData is the untagged FETCH a STORE reports for one message.
//
// MODSEQ is always included: only this backend knows the value, and the
// framework removes it again for a session that has not enabled CONDSTORE.
// RFC 7162 section 3.1.4.2.
func flagsFetchData(seqNum imap.SeqNum, msg *message) *imap.FetchMessageData {
	return &imap.FetchMessageData{SeqNum: seqNum, Items: map[imap.FetchDataKey][]imap.FetchData{
		"FLAGS":  {imap.FetchDataFlags(cloneFlags(msg.flags))},
		"UID":    {imap.FetchDataUID(msg.uid)},
		"MODSEQ": {imap.FetchDataModSeq(msg.modSeq)},
	}}
}

func fetchMessageData(ctx context.Context, msg *message, seqNum imap.SeqNum, items []imap.FetchItem) (*imap.FetchMessageData, bool, error) {
	data := &imap.FetchMessageData{SeqNum: seqNum, Items: make(map[imap.FetchDataKey][]imap.FetchData)}
	marksSeen := false
	for _, item := range items {
		switch item := item.(type) {
		case *imap.FetchItemPreview:
			preview, err := previewOf(ctx, msg.analysis)
			if err != nil {
				return nil, false, err
			}
			data.Items["PREVIEW"] = append(data.Items["PREVIEW"], &imap.FetchDataPreview{Text: &preview})
		case imap.FetchItemKeyword:
			key := imap.FetchDataKey(strings.ToUpper(string(item)))
			switch item {
			case imap.FetchItemUID:
				data.Items[key] = []imap.FetchData{imap.FetchDataUID(msg.uid)}
			case imap.FetchItemFlags:
				data.Items[key] = append(data.Items[key], imap.FetchDataFlags(cloneFlags(msg.flags)))
			case imap.FetchItemModSeq:
				data.Items[key] = append(data.Items[key], imap.FetchDataModSeq(msg.modSeq))
			case imap.FetchItemSaveDate:
				// RFC 8514 section 3 permits a nil save date for a message
				// whose arrival time is not known, so the typed value carries
				// presence separately rather than leaning on the zero time.
				data.Items[key] = append(data.Items[key], &imap.FetchDataSaveDate{Date: saveDateOf(msg)})
			case imap.FetchItemEmailID:
				data.Items[key] = append(data.Items[key], imap.FetchDataObjectID(emailID(msg)))
			case imap.FetchItemThreadID:
				// This backend does no threading, and RFC 8474 section 5.4
				// allows a server to return NIL rather than invent a thread.
				data.Items[key] = append(data.Items[key], imap.FetchDataObjectID(""))
			case imap.FetchItemInternalDate:
				data.Items[key] = append(data.Items[key], &imap.FetchDataInternalDate{Time: msg.internalDate})
			case imap.FetchItemRFC822Size:
				data.Items[key] = append(data.Items[key], imap.FetchDataRFC822Size(len(msg.raw)))
			case imap.FetchItemEnvelope:
				data.Items[key] = append(data.Items[key], &imap.FetchDataEnvelope{Envelope: msg.analysis.Envelope()})
			case imap.FetchItemRFC822:
				data.Items[key] = append(data.Items[key], &imap.FetchDataLiteral{Literal: bytes.NewReader(msg.raw)})
				marksSeen = true
			case imap.FetchItemRFC822Header, imap.FetchItemRFC822Text:
				specifier := imap.PartSpecifierHeader
				if item == imap.FetchItemRFC822Text {
					specifier = imap.PartSpecifierText
					marksSeen = true
				}
				reader, _, err := msg.analysis.OpenBodySection(ctx, &imap.FetchItemBodySection{Specifier: specifier, Peek: item == imap.FetchItemRFC822Header}, nil)
				if err != nil {
					return nil, false, err
				}
				data.Items[key] = append(data.Items[key], &imap.FetchDataLiteral{Literal: reader})
			default:
				return nil, false, noError(imap.CodeCannot, fmt.Sprintf("unsupported FETCH item %q", item))
			}
		case *imap.FetchItemBodyStructure:
			key := imap.FetchDataKey("BODY")
			if item.Extended {
				key = "BODYSTRUCTURE"
			}
			data.Items[key] = append(data.Items[key], &imap.FetchDataBodyStructure{BodyStructure: msg.analysis.BodyStructure()})
		case *imap.FetchItemBinarySection:
			// BINARY[] delivers the section with its content-transfer-encoding
			// already undone, which is the whole point of RFC 3516: the client
			// receives bytes rather than base64 it has to decode itself.
			reader, _, err := msg.analysis.OpenBinarySection(ctx, item, nil)
			if err != nil {
				return nil, false, err
			}
			key := imap.FetchDataKey(binarySectionKey(item, false))
			section := &imap.FetchDataBinarySection{Part: append([]int(nil), item.Part...), Literal: reader}
			if item.Partial != nil {
				section.Origin, section.HasOrigin = item.Partial.Offset, true
			}
			data.Items[key] = append(data.Items[key], section)
			marksSeen = marksSeen || !item.Peek
		case *imap.FetchItemBinarySectionSize:
			_, size, err := msg.analysis.OpenBinarySection(ctx, &imap.FetchItemBinarySection{Part: item.Part}, nil)
			if err != nil {
				return nil, false, err
			}
			if size > 1<<32-1 {
				return nil, false, noError(imap.CodeLimit, "decoded body exceeds BINARY.SIZE range")
			}
			key := imap.FetchDataKey(binarySectionKey(&imap.FetchItemBinarySection{Part: item.Part}, true))
			data.Items[key] = append(data.Items[key], imap.FetchDataBinarySectionSize(size))
		case *imap.FetchItemBodySection:
			reader, _, err := msg.analysis.OpenBodySection(ctx, item, nil)
			if err != nil {
				return nil, false, err
			}
			key := imap.FetchDataKey(bodySectionKey(item))
			section := &imap.FetchDataBodySection{
				Part:            append([]int(nil), item.Part...),
				Specifier:       item.Specifier,
				HeaderFields:    append([]string(nil), item.HeaderFields...),
				HeaderFieldsNot: append([]string(nil), item.HeaderFieldsNot...),
				Literal:         reader,
			}
			if item.Partial != nil {
				section.Origin, section.HasOrigin = item.Partial.Offset, true
			}
			data.Items[key] = append(data.Items[key], section)
			marksSeen = marksSeen || !item.Peek
		default:
			return nil, false, noError(imap.CodeCannot, "unsupported FETCH item")
		}
	}
	return data, marksSeen, nil
}

// binarySectionKey renders the response key for a BINARY or BINARY.SIZE item.
// RFC 3516 keys the response by the same text the client sent.
func binarySectionKey(item *imap.FetchItemBinarySection, size bool) string {
	var b strings.Builder
	b.WriteString("BINARY")
	if size {
		b.WriteString(".SIZE")
	}
	b.WriteByte('[')
	for i, number := range item.Part {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(strconv.Itoa(number))
	}
	b.WriteByte(']')
	if !size && item.Partial != nil {
		fmt.Fprintf(&b, "<%d>", item.Partial.Offset)
	}
	return b.String()
}

func bodySectionKey(item *imap.FetchItemBodySection) string {
	var b strings.Builder
	b.WriteString("BODY[")
	for i, number := range item.Part {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(strconv.Itoa(number))
	}
	specifier := string(item.Specifier)
	fields := item.HeaderFields
	if len(fields) != 0 {
		specifier = "HEADER.FIELDS"
	} else if len(item.HeaderFieldsNot) != 0 {
		specifier = "HEADER.FIELDS.NOT"
		fields = item.HeaderFieldsNot
	}
	if specifier != "" {
		if len(item.Part) > 0 {
			b.WriteByte('.')
		}
		b.WriteString(specifier)
		if len(fields) != 0 {
			b.WriteString(" (")
			for i, field := range fields {
				if i > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(field)
			}
			b.WriteByte(')')
		}
	}
	b.WriteByte(']')
	if item.Partial != nil {
		fmt.Fprintf(&b, "<%d>", item.Partial.Offset)
	}
	return b.String()
}
