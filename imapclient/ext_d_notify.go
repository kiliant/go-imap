package imapclient

import (
	"context"
	"fmt"
	"strings"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/internal/imapwire"
)

// The NOTIFY vocabulary is defined once, in the root package, so the client and
// the server cannot disagree about the spelling of an event name — they did, and
// a backend comparing against the wrong package's constant matched nothing.
//
// These stay distinct defined types rather than becoming aliases of
// [imap.NotifyEventName] and [imap.NotifyMailboxSpecifier]. Aliasing them would
// be invisible to every realistic caller, but it changes type identity, which
// this package froze at v1.0. The *values* are what had to agree, and they are
// derived from the root constants below, so their *values* cannot drift apart.
// Membership is pinned separately, by TestNotifyVocabularyMirrorsRootPackage.
// Collapsing the identities is an imapclient v2 change; see
// docs/API-STABILITY.md.

// NotifyEventName is a NOTIFY event name. It is string-backed and open-ended:
// RFC 5465 defines MessageNew, MessageExpunge, FlagChange, MailboxName,
// SubscriptionChange, MailboxMetadataChange and ServerMetadataChange; later
// RFCs may add more. The canonical spellings are [imap.NotifyEventName]'s.
type NotifyEventName string

// Notify event names from RFC 5465 section 5.
const (
	NotifyEventMessageNew            NotifyEventName = NotifyEventName(imap.NotifyEventMessageNew)
	NotifyEventMessageExpunge        NotifyEventName = NotifyEventName(imap.NotifyEventMessageExpunge)
	NotifyEventFlagChange            NotifyEventName = NotifyEventName(imap.NotifyEventFlagChange)
	NotifyEventMailboxName           NotifyEventName = NotifyEventName(imap.NotifyEventMailboxName)
	NotifyEventSubscriptionChange    NotifyEventName = NotifyEventName(imap.NotifyEventSubscriptionChange)
	NotifyEventMailboxMetadataChange NotifyEventName = NotifyEventName(imap.NotifyEventMailboxMetadataChange)
	NotifyEventServerMetadataChange  NotifyEventName = NotifyEventName(imap.NotifyEventServerMetadataChange)
)

// NotifyMailboxSpecifier names which mailboxes a NOTIFY filter applies to.
// The canonical spellings are [imap.NotifyMailboxSpecifier]'s.
type NotifyMailboxSpecifier string

const (
	// NotifySelected covers the currently selected mailbox.
	NotifySelected NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifySelected)
	// NotifySelectedDelayed is SELECTED with delayed MessageNew until the
	// client becomes idle or issues a command (RFC 5465).
	NotifySelectedDelayed NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifySelectedDelayed)
	// NotifyPersonal covers all personal-namespace mailboxes.
	NotifyPersonal NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifyPersonal)
	// NotifySubscribed covers all subscribed mailboxes.
	NotifySubscribed NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifySubscribed)
	// NotifySubtree is used with [NotifyFilter.Mailboxes] patterns.
	NotifySubtree NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifySubtree)
	// NotifyMailboxes is used with an explicit mailbox list in
	// [NotifyFilter.Mailboxes].
	NotifyMailboxes NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifyMailboxes)
	// NotifyInboxes covers mailboxes the server considers inboxes.
	NotifyInboxes NotifyMailboxSpecifier = NotifyMailboxSpecifier(imap.NotifyInboxes)
)

// NotifyFilter is one mailbox set and its events in a NOTIFY command.
// RFC 5465 section 4.
//
// Construct with keyed fields only; fields may be added in a future release.
type NotifyFilter struct {
	// Specifier selects the mailbox set. When it is SUBTREE or MAILBOXES,
	// Mailboxes must be non-empty.
	Specifier NotifyMailboxSpecifier

	// Mailboxes are the names or patterns for SUBTREE / MAILBOXES.
	Mailboxes []string

	// Events are the event names to watch. At least one is required unless
	// None is set.
	Events []NotifyEventName

	// None requests NOTIFY NONE for this filter (disables notifications for
	// the specifier). When set, Events must be empty.
	None bool

	// MessageNewFetchItems, when non-empty, attaches a FETCH item list to a
	// MessageNew event (RFC 5465 MessageNew (fetch-att)). The server sends
	// the items as an unsolicited FETCH response, or as UIDFETCH after ENABLE
	// UIDONLY. Unless an in-flight command claims it, it arrives at
	// [UnilateralDataHandler.Fetch]. An in-flight FETCH or UID FETCH can claim
	// it as one of its results. Ask only for sections that fit the in-memory
	// limit described there.
	MessageNewFetchItems []imap.FetchItem

	_ struct{}
}

// NotifyOptions configures NOTIFY. A nil pointer selects the defaults
// (no STATUS, no NONE — filters must be non-empty).
//
// Construct with keyed fields only; fields may be added in a future release.
type NotifyOptions struct {
	// Status, when true, asks for STATUS notifications for non-selected
	// mailboxes (NOTIFY SET STATUS ...). RFC 5465 section 4.
	Status bool

	// None cancels all notifications (NOTIFY NONE). When set, filters must
	// be empty and Status must be false.
	None bool

	_ struct{}
}

// Notify registers event notifications. NOTIFY, RFC 5465.
//
// filters is the ordered list of mailbox/event filters. Pass a nil or empty
// filters slice with options.None set to issue NOTIFY NONE and cancel prior
// watches. A nil options pointer selects the defaults; either filters or
// NONE is required.
//
// After a successful NOTIFY, message-level events for the selected mailbox
// arrive through [UnilateralDataHandler] (Exists, Expunge, Fetch, Vanished) —
// the same path IDLE uses. Do not install a second notification mechanism.
//
// Events for mailboxes other than the selected one arrive as unsolicited
// STATUS responses, through [UnilateralDataHandler.Status]. The MailboxName and
// SubscriptionChange events arrive as unsolicited LIST responses, through
// [UnilateralDataHandler.List]. A rename carries the previous name in
// [imap.ListData.OldName].
//
// MailboxMetadataChange and ServerMetadataChange events arrive as names-only
// METADATA responses through [UnilateralDataHandler.Metadata]. The callback
// names entries to refresh; it does not carry their current values.
//
// A STATUS event for the mailbox of an in-flight STATUS command is
// indistinguishable from a result and stays with that command; events for
// other mailboxes reach the handler. A LIST event during a LIST command joins
// its listing, since that response carries no command tag.
func (c *Client) Notify(ctx context.Context, filters []NotifyFilter, options *NotifyOptions) error {
	if ctx == nil {
		return &imap.Error{Type: imap.ErrorTypeProtocol, Text: "NOTIFY requires a non-nil context"}
	}
	if !c.Supports("NOTIFY") {
		return capabilityError("NOTIFY", "NOTIFY")
	}
	if err := validateNotify(filters, options); err != nil {
		return err
	}
	cmd := c.beginCommand("NOTIFY", stateAuthenticated|stateSelected, func(enc *imapwire.Encoder) {
		writeNotify(enc, filters, options)
	}, nil)
	return cmd.Wait(ctx)
}

func validateNotify(filters []NotifyFilter, options *NotifyOptions) error {
	none := options != nil && options.None
	status := options != nil && options.Status
	if none {
		if status || len(filters) != 0 {
			return &imap.Error{Type: imap.ErrorTypeProtocol, Text: "NOTIFY NONE cannot combine with STATUS or filters"}
		}
		return nil
	}
	if len(filters) == 0 {
		return &imap.Error{Type: imap.ErrorTypeProtocol, Text: "NOTIFY requires at least one filter or NONE"}
	}
	for i, filter := range filters {
		if err := validateNotifyFilter(filter); err != nil {
			return &imap.Error{Type: imap.ErrorTypeProtocol, Text: fmt.Sprintf("NOTIFY filter %d: %s", i, err.Error())}
		}
	}
	return nil
}

func validateNotifyFilter(filter NotifyFilter) error {
	spec := strings.ToUpper(string(filter.Specifier))
	switch NotifyMailboxSpecifier(spec) {
	case NotifySelected, NotifySelectedDelayed, NotifyPersonal, NotifySubscribed, NotifyInboxes:
		if len(filter.Mailboxes) != 0 {
			return fmt.Errorf("specifier %s does not take mailbox names", spec)
		}
	case NotifySubtree, NotifyMailboxes:
		if len(filter.Mailboxes) == 0 {
			return fmt.Errorf("specifier %s requires mailbox names", spec)
		}
	default:
		if spec == "" {
			return fmt.Errorf("missing mailbox specifier")
		}
		// Open-ended: a future specifier is accepted if it looks like an atom.
		if strings.ContainsAny(spec, " (){%*\\\"") {
			return fmt.Errorf("invalid mailbox specifier %q", filter.Specifier)
		}
	}
	if filter.None {
		if len(filter.Events) != 0 || len(filter.MessageNewFetchItems) != 0 {
			return fmt.Errorf("NONE cannot combine with events")
		}
		return nil
	}
	if len(filter.Events) == 0 {
		return fmt.Errorf("at least one event is required")
	}
	for _, event := range filter.Events {
		if strings.TrimSpace(string(event)) == "" {
			return fmt.Errorf("empty event name")
		}
	}
	if len(filter.MessageNewFetchItems) != 0 {
		hasNew := false
		for _, event := range filter.Events {
			if strings.EqualFold(string(event), string(NotifyEventMessageNew)) {
				hasNew = true
				break
			}
		}
		if !hasNew {
			return fmt.Errorf("MessageNew fetch items require a MessageNew event")
		}
		if err := validateFetchItems(filter.MessageNewFetchItems); err != nil {
			return err
		}
	}
	return nil
}

func writeNotify(enc *imapwire.Encoder, filters []NotifyFilter, options *NotifyOptions) {
	enc.SP()
	if options != nil && options.None {
		enc.Atom("NONE")
		return
	}
	enc.Atom("SET")
	if options != nil && options.Status {
		enc.SP().Atom("STATUS")
	}
	for _, filter := range filters {
		enc.SP().Special('(')
		writeNotifyFilter(enc, filter)
		enc.Special(')')
	}
}

func writeNotifyFilter(enc *imapwire.Encoder, filter NotifyFilter) {
	spec := strings.ToUpper(string(filter.Specifier))
	enc.Atom(spec)
	if len(filter.Mailboxes) != 0 {
		enc.SP().List(len(filter.Mailboxes), func(i int) { enc.Mailbox(filter.Mailboxes[i]) })
	}
	enc.SP()
	if filter.None {
		enc.Atom("NONE")
		return
	}
	enc.List(len(filter.Events), func(i int) {
		name := string(filter.Events[i])
		enc.Atom(name)
		if strings.EqualFold(name, string(NotifyEventMessageNew)) && len(filter.MessageNewFetchItems) != 0 {
			enc.SP().List(len(filter.MessageNewFetchItems), func(j int) {
				writeFetchItem(enc, filter.MessageNewFetchItems[j])
			})
		}
	})
}
