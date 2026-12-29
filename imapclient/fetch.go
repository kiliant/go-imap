package imapclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/internal/imapcodec"
	"github.com/kiliant/go-imap/internal/imapwire"
)

// FetchCommand is an in-flight FETCH or UID FETCH command.
//
// Next yields matching FETCH data in wire order. A response containing a
// body section is yielded as soon as its literal has been announced: consume
// or discard the section before calling Next again. This deliberate
// back-pressure keeps large messages out of memory and makes abandoning a
// section a clear protocol error instead of silently desynchronising the
// connection. Each yielded Items map is immutable from the library's side.
// Items following a streamed literal are yielded by later Next calls with the
// same SeqNum; consume Next until io.EOF to receive every item. After ENABLE
// UIDONLY (RFC 9586) SeqNum is zero, and every yielded value instead holds the
// message's UID in Items, whether or not the UID item was requested.
type FetchCommand struct {
	*Command
	responses chan *imap.FetchMessageData

	// stop is closed once the command has completed, and is never sent on.
	// The response channel itself must never be closed: closing it would race
	// with the reader goroutine's send whenever a caller stops consuming a
	// command that the connection then completes.
	stop chan struct{}
}

// fetchLiteralReader couples the decoder's literal interlock to the FETCH
// collector. The collector must not parse the rest of the response until the
// caller consumed this reader.
type fetchLiteralReader struct {
	literal   *imapwire.LiteralReader
	remaining int64
	done      chan struct{}
	err       error // why the literal cannot be consumed; set before done is closed
	once      sync.Once
}

func newFetchLiteralReader(literal *imapwire.LiteralReader) *fetchLiteralReader {
	r := &fetchLiteralReader{literal: literal, remaining: literal.Size(), done: make(chan struct{})}
	if r.remaining == 0 {
		r.finish(nil)
	}
	return r
}

func (r *fetchLiteralReader) finish(err error) {
	r.once.Do(func() {
		r.err = err
		close(r.done)
	})
}

func (r *fetchLiteralReader) Read(p []byte) (int, error) {
	n, err := r.literal.Read(p)
	r.remaining -= int64(n)
	switch {
	case err != nil && err != io.EOF:
		// The rest of the literal will never arrive, so the collector must not
		// wait for it: the command and the connection end with this error.
		r.finish(err)
	case r.remaining == 0:
		r.finish(nil)
	}
	return n, err
}

func (r *fetchLiteralReader) Close() error {
	err := r.literal.Discard()
	r.remaining = 0
	r.finish(err)
	return err
}

// Next waits for the next FETCH response claimed by this command. It returns
// io.EOF once the command completed and every response was delivered.
func (cmd *FetchCommand) Next(ctx context.Context) (*imap.FetchMessageData, error) {
	if cmd == nil || cmd.Command == nil {
		return nil, fmt.Errorf("imapclient: nil fetch command")
	}
	select {
	case data := <-cmd.responses:
		return data, nil
	case <-cmd.stop:
		select {
		case data := <-cmd.responses:
			return data, nil
		default:
		}
		if err := cmd.Command.err; err != nil {
			return nil, err
		}
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// FetchOptions configures a plain FETCH. A nil pointer selects the defaults.
//
// It carries no fields today. FETCH modifiers that already exist have their own
// entry points — [Client.FetchSync] for CONDSTORE/QRESYNC CHANGEDSINCE and
// [Client.FetchPartial] for the PARTIAL range — because this method had no
// options struct to extend. New modifiers belong here.
//
// Construct with keyed fields only; fields may be added in a future release.
type FetchOptions struct {
	_ struct{}
}

// Fetch issues FETCH for a sequence-number set. To fetch by UID, use
// [Client.FetchUID]; the distinct methods make mixing the two address spaces
// impossible at the call site. A nil options pointer selects the defaults.
//
// Next yields the FETCH responses for the messages in set, except those that
// an earlier command still in flight claims. A response that no command claims
// goes to [UnilateralDataHandler.Fetch]. If set contains "*", this command
// claims every FETCH response while it is in flight, because only the server
// knows which message "*" is. Next can then also yield a flag update for a
// message outside set, or the data of a later FETCH that the server answers
// first; that later command does not receive it.
func (c *Client) Fetch(set imap.SeqSet, options *FetchOptions, items ...imap.FetchItem) *FetchCommand {
	return c.fetch("FETCH", set.String(), claimSeqFetch(set), items)
}

// FetchUID issues UID FETCH for a UID set. FETCH responses still carry the
// server's sequence number; include [imap.FetchItemUID] when the UID is needed
// in the returned data. After ENABLE UIDONLY (RFC 9586) there is no sequence
// number, SeqNum is zero, and the UID is always in the returned data. Next then
// yields the responses for UIDs in set; any other goes to
// [UnilateralDataHandler.Fetch], unless another in-flight command claims it. If
// set contains "*", Next yields all of them, because only the server knows
// which UID "*" is. A nil options pointer selects the defaults.
func (c *Client) FetchUID(set imap.UIDSet, options *FetchOptions, items ...imap.FetchItem) *FetchCommand {
	return c.fetch("UID FETCH", set.String(), claimUIDFetch(set), items)
}

// isFetch reports whether resp carries message data: a FETCH response or,
// after ENABLE UIDONLY, a UIDFETCH response (RFC 9586 section 3.3), whose
// number is a UID instead of a sequence number.
func (resp *untaggedResponse) isFetch() bool {
	return resp.hasNum && (resp.name == "FETCH" || resp.name == "UIDFETCH")
}

// fetchClaim decides whether a FETCH-type command owns a message data response.
type fetchClaim func(resp *untaggedResponse) bool

// claimSeqFetch claims the FETCH responses for the messages in set. What "*"
// stands for is known only to the server, and it can be below the other end of
// its range: "9:*" selects message 5 if that is the last one. A set containing
// "*" therefore claims every FETCH response.
func claimSeqFetch(set imap.SeqSet) fetchClaim {
	// The reader goroutine consults the set after the command method returned,
	// when the caller may reuse its slice.
	set = slices.Clone(set)
	dynamic := set.Dynamic()
	return func(resp *untaggedResponse) bool {
		return resp.hasNum && resp.name == "FETCH" && (dynamic || set.Contains(imap.SeqNum(resp.number)))
	}
}

// claimUIDFetch claims every FETCH response, because its sequence number does
// not say whether the message is in set, and the UIDFETCH responses for the
// messages in set. What "*" stands for is known only to the server, so a set
// containing it claims every UIDFETCH response too.
func claimUIDFetch(set imap.UIDSet) fetchClaim {
	// The reader goroutine consults the set after the command method returned,
	// when the caller may reuse its slice.
	set = slices.Clone(set)
	dynamic := set.Dynamic()
	return func(resp *untaggedResponse) bool {
		if !resp.isFetch() {
			return false
		}
		return resp.name == "FETCH" || dynamic || set.Contains(imap.UID(resp.number))
	}
}

func (c *Client) fetch(name, set string, claims fetchClaim, items []imap.FetchItem) *FetchCommand {
	fc := &FetchCommand{responses: make(chan *imap.FetchMessageData), stop: make(chan struct{})}
	if set == "" || len(items) == 0 {
		fc.Command = rejectedCommand(c, name, "FETCH requires a non-empty set and at least one item")
		close(fc.stop)
		return fc
	}
	if err := validateFetchItems(items); err != nil {
		fc.Command = rejectedCommand(c, name, err.Error())
		close(fc.stop)
		return fc
	}
	fc.Command = c.beginCommand(name, stateSelected, func(enc *imapwire.Encoder) {
		enc.SP()
		writeNumSet(enc, set)
		enc.SP().List(len(items), func(i int) { writeFetchItem(enc, items[i]) })
	}, func(resp *untaggedResponse) (bool, error) {
		if !claims(resp) {
			return false, nil
		}
		return true, fc.readResponse(resp)
	})
	go func() {
		<-fc.Command.done
		close(fc.stop)
	}()
	return fc
}

func (fc *FetchCommand) deliver(data *imap.FetchMessageData) {
	select {
	case fc.responses <- data:
	case <-fc.stop:
	}
}

func validateFetchItems(items []imap.FetchItem) error {
	for _, item := range items {
		switch v := item.(type) {
		case nil:
			return fmt.Errorf("nil FETCH item")
		case *imap.FetchItemBodySection:
			if v == nil {
				return fmt.Errorf("nil BODY section item")
			}
			if len(v.HeaderFields) != 0 && len(v.HeaderFieldsNot) != 0 {
				return fmt.Errorf("BODY section cannot use both HeaderFields and HeaderFieldsNot")
			}
			if err := validateSection(v.Part, v.Partial); err != nil {
				return err
			}
		case *imap.FetchItemBinarySection:
			if v == nil {
				return fmt.Errorf("nil BINARY section item")
			}
			if err := validateSection(v.Part, v.Partial); err != nil {
				return err
			}
		case *imap.FetchItemBinarySectionSize:
			if v == nil {
				return fmt.Errorf("nil BINARY.SIZE item")
			}
			if err := validateSection(v.Part, nil); err != nil {
				return err
			}
		case *imap.FetchItemBodyStructure:
			if v == nil {
				return fmt.Errorf("nil BODY item")
			}
		case *imap.FetchItemPreview:
			if v == nil {
				return fmt.Errorf("nil PREVIEW item")
			}
		}
	}
	return nil
}

func validateSection(part []int, partial *imap.SectionPartial) error {
	for _, n := range part {
		if n <= 0 {
			return fmt.Errorf("BODY part numbers must be positive")
		}
	}
	if partial != nil && (partial.Offset < 0 || partial.Size <= 0 || partial.Offset > int64(^uint32(0)) || partial.Size > int64(^uint32(0))) {
		return fmt.Errorf("invalid BODY partial range")
	}
	return nil
}

func rejectedCommand(c *Client, name, text string) *Command {
	cmd := &Command{client: c, name: name, done: make(chan struct{})}
	cmd.complete(&imap.Error{Type: imap.ErrorTypeProtocol, Text: text})
	return cmd
}

func writeFetchItem(enc *imapwire.Encoder, item imap.FetchItem) {
	imapcodec.WriteFetchItem(enc, item)
}

// readResponse decodes a claimed response and delivers it to Next, in portions
// that end at each streamed literal.
func (fc *FetchCommand) readResponse(resp *untaggedResponse) error {
	return decodeFetch(resp, func(lr *imapwire.LiteralReader) (io.Reader, func() error) {
		stream := newFetchLiteralReader(lr)
		if lr.Size() == 0 {
			// Nothing to stream: no wait, so the response is delivered once
			// it is complete.
			return stream, nil
		}
		return stream, func() error {
			select {
			case <-stream.done:
				return stream.err
			case <-fc.stop:
				// The tagged response comes after this one, so only closing the
				// connection can have ended the command. Nobody may be left to
				// consume the literal: deliver drops a value that Next did not
				// take, and a caller can give up on one that it did.
				return net.ErrClosed
			}
		}
	}, fc.deliver)
}

// decodeFetch decodes a FETCH or UIDFETCH response.
func decodeFetch(resp *untaggedResponse, adapt imapcodec.LiteralAdapter, emit func(*imap.FetchMessageData)) error {
	if resp.name == "UIDFETCH" {
		return imapcodec.ReadUIDFetchResponse(resp.dec, imap.UID(resp.number), adapt, emit)
	}
	return imapcodec.ReadFetchResponse(resp.dec, imap.SeqNum(resp.number), adapt, emit)
}

// readUnilateralFetch decodes an unsolicited FETCH or UIDFETCH response with
// the same item grammar as FetchCommand.readResponse, but completely: the handler
// receives one value per response, with every item, and may retain it. Each
// section, BINARY or RFC822 literal is read into memory up to the in-memory
// literal limit. A larger one is consumed and leaves an empty reader, as
// readSyncFetch does for a value it cannot keep.
func readUnilateralFetch(resp *untaggedResponse) (*imap.FetchMessageData, error) {
	limit := resp.dec.Options().MaxBufferedLiteralSize
	adapt := func(lr *imapwire.LiteralReader) (io.Reader, func() error) {
		if limit >= 0 && lr.Size() > limit {
			// A failed discard leaves the decoder failed, so the error
			// surfaces at its next read.
			_ = lr.Discard()
			return bytes.NewReader(nil), nil
		}
		// A failed read leaves the decoder failed in the same way.
		b, _ := io.ReadAll(lr)
		return bytes.NewReader(b), nil
	}
	var data *imap.FetchMessageData
	err := decodeFetch(resp, adapt, func(d *imap.FetchMessageData) {
		data = d
	})
	return data, err
}

func readFetchObjectID(dec *imapwire.Decoder) (string, error) {
	return imapcodec.ReadFetchObjectID(dec)
}

func formatSectionKey(prefix string, section *imapwire.BodySection) string {
	return imapcodec.FormatSectionKey(prefix, section)
}
