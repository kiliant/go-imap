package imapclient

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime/quotedprintable"
	"slices"
	"strings"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/internal/imapwire"
)

// BinaryFetchOptions configures a BINARY fetch with optional UNKNOWN-CTE
// fallback. A nil pointer enables the fallback.
//
// Construct with keyed fields only; fields may be added in a future release.
type BinaryFetchOptions struct {
	// DisableUnknownCTEFallback refuses the BODY[] + client-side decode path
	// when the server answers NO [UNKNOWN-CTE]. The default (false) performs
	// that fallback and documents it on [BinaryFetchData.FellBack].
	DisableUnknownCTEFallback bool

	_ struct{}
}

func (o *BinaryFetchOptions) allowFallback() bool {
	return o == nil || !o.DisableUnknownCTEFallback
}

// BinaryFetchData is the decoded body returned by [Client.FetchBinary].
// BINARY, RFC 3516.
//
// Construct with keyed fields only; fields may be added in a future release.
type BinaryFetchData struct {
	// Content is the decoded section. Ownership passes to the caller.
	Content []byte

	// FellBack reports that the server rejected BINARY with UNKNOWN-CTE and
	// the content was obtained by fetching BODY[] (or the matching part) and
	// decoding Content-Transfer-Encoding on the client. RFC 3516 section 4.1
	// explicitly contemplates that failure mode: a server that cannot decode a
	// CTE answers NO [UNKNOWN-CTE], and the client is expected to fall back.
	FellBack bool

	// CTE is the Content-Transfer-Encoding that was decoded on the fallback
	// path, empty on the native BINARY path.
	CTE string

	_ struct{}
}

// FetchBinary fetches one message's binary section, falling back to BODY[]
// plus client-side CTE decoding when the server answers UNKNOWN-CTE.
// BINARY, RFC 3516 section 4.
//
// The request uses BINARY.PEEK so the \Seen flag is not set as a side effect
// of probing whether the server can decode the part. Native BINARY responses
// arrive as literal8 and may contain NUL octets; that is handled by the wire
// codec.
//
// # UNKNOWN-CTE fallback
//
// When the server cannot decode the part's Content-Transfer-Encoding it MUST
// answer NO with the UNKNOWN-CTE response code (RFC 3516 section 4.1). This
// method then issues a BODY.PEEK for the same part, reads the MIME headers to
// learn the CTE, and decodes base64 or quoted-printable locally. The fallback
// transfers the encoded octets and performs the decode in-process — cheaper
// than failing, more expensive than a server that supports BINARY for the
// part. Callers that want to handle UNKNOWN-CTE themselves set
// [BinaryFetchOptions.DisableUnknownCTEFallback].
//
// If the server reports success without the section, for example because the
// message is gone, the error is an [*imap.Error] that wraps io.EOF. An error for
// a connection that the server closed can wrap io.EOF too; [Client.State] is
// then [StateLogout].
func (c *Client) FetchBinary(ctx context.Context, seqNum imap.SeqNum, section *imap.FetchItemBinarySection, options *BinaryFetchOptions) (*BinaryFetchData, error) {
	return c.fetchBinary(ctx, false, uint32(seqNum), section, options)
}

// FetchBinaryUID is [Client.FetchBinary] addressing the message by UID.
func (c *Client) FetchBinaryUID(ctx context.Context, uid imap.UID, section *imap.FetchItemBinarySection, options *BinaryFetchOptions) (*BinaryFetchData, error) {
	return c.fetchBinary(ctx, true, uint32(uid), section, options)
}

func (c *Client) fetchBinary(ctx context.Context, byUID bool, id uint32, section *imap.FetchItemBinarySection, options *BinaryFetchOptions) (*BinaryFetchData, error) {
	if ctx == nil {
		return nil, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY fetch requires a non-nil context"}
	}
	if id == 0 {
		return nil, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY fetch requires a non-zero message identifier"}
	}
	if section == nil {
		section = &imap.FetchItemBinarySection{Peek: true}
	}
	// The reader goroutine consults the section, also after ctx ended the call,
	// when the caller may reuse it.
	req := *section
	req.Peek = true
	req.Part = slices.Clone(section.Part)
	if section.Partial != nil {
		partial := *section.Partial
		req.Partial = &partial
	}

	if !c.Supports("BINARY") {
		if !options.allowFallback() {
			return nil, capabilityError("BINARY", "BINARY")
		}
		return c.fetchBinaryFallback(ctx, byUID, id, &req)
	}

	content, found, err := fetchOne(ctx, c, byUID, id, &req, func(_ imap.FetchDataKey, value imap.FetchData) ([]byte, bool) {
		section, ok := value.(*imap.FetchDataBinarySection)
		if !ok || !sameSection(req.Part, req.Partial, section.Part, section.Origin, section.HasOrigin) {
			return nil, false
		}
		return readFetchLiteral(section.Literal), true
	})
	// The tagged result comes first: some servers answer with a FETCH that lacks
	// BINARY and then tag NO [UNKNOWN-CTE] (RFC 3516 section 4.1).
	if err != nil {
		if options.allowFallback() && isUnknownCTE(err) {
			return c.fetchBinaryFallback(ctx, byUID, id, &req)
		}
		return nil, err
	}
	if !found {
		return nil, missingItemError("BINARY fetch returned no BINARY section")
	}
	return &BinaryFetchData{Content: content}, nil
}

// fetchOne fetches one item of one message and returns what read makes of its
// value. read reports false for a value that is not the wanted one. It may read
// the value's literal, and fetchOne discards what is left of it.
//
// The responses are decoded where they arrive, on the reader goroutine, and not
// through [FetchCommand.Next]. That keeps the parts of one response together: a
// UID FETCH claims the FETCH responses of every message, and the UID that says
// whose content it is can follow the literal. A response for another message is
// dropped. One without a UID is used only if no response with the right UID
// carries the item.
func fetchOne[T any](ctx context.Context, c *Client, byUID bool, id uint32, item imap.FetchItem, read func(imap.FetchDataKey, imap.FetchData) (T, bool)) (T, bool, error) {
	var none T
	if err := validateFetchItems([]imap.FetchItem{item}); err != nil {
		return none, false, &imap.Error{Type: imap.ErrorTypeProtocol, Text: err.Error()}
	}
	seqNums := imap.SeqSetNum(imap.SeqNum(id))
	name, set, claims := "FETCH", seqNums.String(), claimSeqFetch(seqNums)
	if byUID {
		uids := imap.UIDSetNum(imap.UID(id))
		name, set, claims = "UID FETCH", uids.String(), claimUIDFetch(uids)
	}
	// The reader goroutine writes these until the command is done.
	var (
		result    T
		found     bool
		confirmed bool // result is known to belong to the message
	)
	cmd := c.beginCommand(name, stateSelected, func(enc *imapwire.Encoder) {
		enc.SP()
		writeNumSet(enc, set)
		enc.SP().List(1, func(int) { writeFetchItem(enc, item) })
	}, func(resp *untaggedResponse) (bool, error) {
		if !claims(resp) {
			return false, nil
		}
		var (
			value T
			have  bool
			uid   imap.UID
		)
		err := decodeFetch(resp, discardUnreadLiteral, func(data *imap.FetchMessageData) {
			if got, ok := messageUID(data); ok {
				uid = got
			}
			if have || confirmed || byUID && uid != 0 && uid != imap.UID(id) {
				return
			}
			for key, values := range data.Items {
				for _, v := range values {
					if !have {
						value, have = read(key, v)
					}
				}
			}
		})
		if err != nil {
			return true, err
		}
		if !have || byUID && uid != 0 && uid != imap.UID(id) {
			return true, nil
		}
		if matches := !byUID || uid != 0; matches || !found {
			result, found, confirmed = value, true, matches
		}
		return true, nil
	})
	if err := cmd.Wait(ctx); err != nil {
		return none, false, err
	}
	return result, found, nil
}

// discardUnreadLiteral is the [imapcodec.LiteralAdapter] of fetchOne: each
// value is handed over with its literal still unread, and whatever the callback
// left of it is discarded before decoding goes on.
func discardUnreadLiteral(lr *imapwire.LiteralReader) (io.Reader, func()) {
	// A failed discard leaves the decoder failed, so the error surfaces at its
	// next read.
	return lr, func() { _ = lr.Discard() }
}

// messageUID returns the UID item of data.
func messageUID(data *imap.FetchMessageData) (imap.UID, bool) {
	for _, values := range data.Items {
		for _, value := range values {
			if uid, ok := value.(imap.FetchDataUID); ok {
				return imap.UID(uid), true
			}
		}
	}
	return 0, false
}

// sameSection reports whether a returned section is the requested one. A
// server has to repeat the origin of a partial fetch; one that leaves it out is
// taken at its word.
func sameSection(part []int, partial *imap.SectionPartial, gotPart []int, origin int64, hasOrigin bool) bool {
	if !slices.Equal(part, gotPart) {
		return false
	}
	return !hasOrigin || partial != nil && partial.Offset == origin
}

// missingItemError reports a FETCH that succeeded without the wanted item. It
// wraps io.EOF, which some callers of it returned bare in v1.
func missingItemError(text string) error {
	return &imap.Error{Type: imap.ErrorTypeProtocol, Text: text, Err: io.EOF}
}

func isUnknownCTE(err error) bool {
	var ie *imap.Error
	if err == nil {
		return false
	}
	if e, ok := err.(*imap.Error); ok {
		ie = e
	}
	return ie != nil && strings.EqualFold(string(ie.Code), string(imap.CodeUnknownCTE))
}

// readFetchLiteral reads r, which is nil for a NIL value. A failed read leaves
// the decoder failed and so ends the command, which reports the error.
func readFetchLiteral(r io.Reader) []byte {
	if r == nil {
		return nil
	}
	b, _ := io.ReadAll(r)
	return b
}

func (c *Client) fetchBinaryFallback(ctx context.Context, byUID bool, id uint32, section *imap.FetchItemBinarySection) (*BinaryFetchData, error) {
	body := &imap.FetchItemBodySection{
		Part:    append([]int(nil), section.Part...),
		Partial: section.Partial,
		Peek:    true,
	}
	raw, found, err := fetchOne(ctx, c, byUID, id, body, func(_ imap.FetchDataKey, value imap.FetchData) ([]byte, bool) {
		got, ok := value.(*imap.FetchDataBodySection)
		if !ok || got.Specifier != "" || !sameSection(body.Part, body.Partial, got.Part, got.Origin, got.HasOrigin) {
			return nil, false
		}
		return readFetchLiteral(got.Literal), true
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, missingItemError("BODY fetch returned no body section")
	}
	encoded, headers := splitMIMEHeaders(raw)
	cte := headerValue(headers, "Content-Transfer-Encoding")
	decoded, err := decodeTransferEncoding(encoded, cte)
	if err != nil {
		return nil, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY fallback CTE decode failed", Err: err}
	}
	return &BinaryFetchData{Content: decoded, FellBack: true, CTE: cte}, nil
}

func splitMIMEHeaders(raw []byte) (body []byte, headers string) {
	// When the section is the whole message, headers precede the body.
	// Part fetches of a leaf often return body octets only; CTE then has to
	// come from a separate HEADER fetch — callers of the fallback for a
	// nested part should prefer native BINARY. Best-effort: if there is a
	// blank-line separator, split; otherwise treat everything as body.
	text := string(raw)
	if i := strings.Index(text, "\r\n\r\n"); i >= 0 {
		return raw[i+4:], text[:i]
	}
	if i := strings.Index(text, "\n\n"); i >= 0 {
		return raw[i+2:], text[:i]
	}
	return raw, ""
}

func headerValue(headers, name string) string {
	for _, line := range strings.Split(headers, "\n") {
		line = strings.TrimRight(line, "\r")
		if i := strings.IndexByte(line, ':'); i >= 0 {
			if strings.EqualFold(strings.TrimSpace(line[:i]), name) {
				return strings.TrimSpace(line[i+1:])
			}
		}
	}
	return ""
}

func decodeTransferEncoding(raw []byte, cte string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "", "7bit", "8bit", "binary":
		return raw, nil
	case "base64":
		// MIME base64 may contain whitespace; StdEncoding rejects it.
		compact := make([]byte, 0, len(raw))
		for _, b := range raw {
			if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
				compact = append(compact, b)
			}
		}
		out := make([]byte, base64.StdEncoding.DecodedLen(len(compact)))
		n, err := base64.StdEncoding.Decode(out, compact)
		if err != nil {
			return nil, err
		}
		return out[:n], nil
	case "quoted-printable":
		return io.ReadAll(quotedprintable.NewReader(strings.NewReader(string(raw))))
	default:
		return nil, fmt.Errorf("unsupported Content-Transfer-Encoding %q", cte)
	}
}

// BinaryFetchSizeOptions configures a BINARY.SIZE lookup. A nil pointer
// selects the defaults.
//
// It carries no fields today. It exists so that a future FETCH modifier — the
// pressure [SyncFetchOptions.ChangedSince] and [PartialFetchOptions.Range]
// already apply to ordinary FETCH — can be threaded through BINARY.SIZE
// without changing this method's signature.
//
// Construct with keyed fields only; fields may be added in a future release.
type BinaryFetchSizeOptions struct {
	_ struct{}
}

// FetchBinarySize requests BINARY.SIZE for one message part.
// BINARY, RFC 3516 section 4.2. A nil options pointer selects the defaults. A
// missing size is reported as [Client.FetchBinary] reports a missing section.
func (c *Client) FetchBinarySize(ctx context.Context, seqNum imap.SeqNum, part []int, options *BinaryFetchSizeOptions) (int64, error) {
	return c.fetchBinarySize(ctx, false, uint32(seqNum), part, options)
}

// FetchBinarySizeUID is [Client.FetchBinarySize] by UID. A nil options pointer
// selects the defaults.
func (c *Client) FetchBinarySizeUID(ctx context.Context, uid imap.UID, part []int, options *BinaryFetchSizeOptions) (int64, error) {
	return c.fetchBinarySize(ctx, true, uint32(uid), part, options)
}

func (c *Client) fetchBinarySize(ctx context.Context, byUID bool, id uint32, part []int, _ *BinaryFetchSizeOptions) (int64, error) {
	if ctx == nil {
		return 0, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY.SIZE requires a non-nil context"}
	}
	if id == 0 {
		return 0, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY.SIZE requires a non-zero message identifier"}
	}
	if !c.Supports("BINARY") {
		return 0, capabilityError("BINARY.SIZE", "BINARY")
	}
	wireSection := imapwire.BodySection{Part: make([]uint32, len(part))}
	for i, n := range part {
		wireSection.Part[i] = uint32(n)
	}
	wantKey := formatSectionKey("BINARY.SIZE", &wireSection)
	size, found, err := fetchOne(ctx, c, byUID, id, &imap.FetchItemBinarySectionSize{Part: part}, func(key imap.FetchDataKey, value imap.FetchData) (int64, bool) {
		got, ok := value.(imap.FetchDataBinarySectionSize)
		return int64(got), ok && strings.EqualFold(string(key), wantKey)
	})
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, missingItemError("BINARY.SIZE missing from FETCH response")
	}
	return size, nil
}

// writeBinaryLiteral announces a literal8 when the payload may contain NUL,
// which APPEND under BINARY / UTF8=ACCEPT requires. RFC 3516, RFC 9755.
func writeBinaryLiteral(enc *imapwire.Encoder, size int64, binary bool, r io.Reader, ctx context.Context) error {
	literal, err := enc.Literal(size, binary)
	if err != nil {
		return err
	}
	if _, err := io.Copy(literal, appendContextReader{ctx: ctx, reader: io.LimitReader(r, size)}); err != nil {
		_ = literal.Close()
		return err
	}
	return literal.Close()
}
