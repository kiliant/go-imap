package imapclient

import (
	"github.com/kiliant/go-imap"
)

// UIDOnlyEnabled reports whether ENABLE UIDONLY succeeded in this session.
// UIDONLY, RFC 9586.
//
// After UIDONLY is enabled the server suppresses sequence numbers: EXPUNGE
// becomes VANISHED, and sequence-number forms of FETCH/STORE/SEARCH/COPY/MOVE
// are answered with [imap.CodeUIDRequired]. Callers must use the UID command
// variants and [UnilateralDataHandler.Vanished].
//
// Message data arrives as UIDFETCH instead of FETCH responses. It reaches the
// same results and the same [UnilateralDataHandler.Fetch] callback, with
// [imap.FetchMessageData.SeqNum] zero and the UID always in Items, whether or
// not the UID item was requested.
func (c *Client) UIDOnlyEnabled() bool {
	return c.hasEnabled("UIDONLY")
}

// ErrUIDRequired is returned locally when a sequence-number command is
// refused because UIDONLY is enabled. It wraps into [imap.Error] with
// [imap.CodeUIDRequired] so callers can match either form.
func uidRequiredError(operation string) *imap.Error {
	return &imap.Error{
		Type: imap.ErrorTypeProtocol,
		Code: imap.CodeUIDRequired,
		Text: operation + " is not available after ENABLE UIDONLY; use the UID form",
	}
}

// requireUIDCommands reports whether sequence-number message commands must be
// refused locally. Used by extension helpers that share this package; core
// FETCH/STORE are not rewritten here.
func (c *Client) requireUIDCommands() bool {
	return c.UIDOnlyEnabled()
}
