package imapclient

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime/quotedprintable"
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
	req := *section
	req.Peek = true

	if !c.Supports("BINARY") {
		if !options.allowFallback() {
			return nil, capabilityError("BINARY", "BINARY")
		}
		return c.fetchBinaryFallback(ctx, byUID, id, &req)
	}

	var cmd *FetchCommand
	if byUID {
		cmd = c.FetchUID(imap.UIDSetNum(imap.UID(id)), nil, &req)
	} else {
		cmd = c.Fetch(imap.SeqSetNum(imap.SeqNum(id)), nil, &req)
	}
	var (
		content []byte
		found   bool
		readErr error
	)
	err := cmd.readAll(ctx, func(value imap.FetchData) {
		if section, ok := value.(*imap.FetchDataBinarySection); ok && !found {
			found = true
			content, readErr = readFetchLiteral(section.Literal)
		}
	})
	// The tagged result comes first: some servers answer with a FETCH that lacks
	// BINARY and then tag NO [UNKNOWN-CTE] (RFC 3516 section 4.1).
	if err != nil {
		if options.allowFallback() && isUnknownCTE(err) {
			return c.fetchBinaryFallback(ctx, byUID, id, &req)
		}
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	if !found {
		return nil, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY fetch returned no BINARY section"}
	}
	return &BinaryFetchData{Content: content}, nil
}

// readAll reads cmd to its end, passes every item value to visit and returns
// the result of the command. visit may read a value's literal; readAll closes
// each one afterwards.
//
// A method that wants one item still has to read everything. A streamed literal
// splits a response into several values, and other responses can arrive while
// the command runs. The reader goroutine waits until each value is taken, so
// waiting for the command without reading them would never end.
//
// If ctx ends first, the connection is closed, as [Command.Wait] does. This
// also ends a read of a literal that the server stopped sending.
func (cmd *FetchCommand) readAll(ctx context.Context, visit func(imap.FetchData)) error {
	stop := context.AfterFunc(ctx, func() { _ = cmd.Wait(ctx) })
	defer stop()
	for {
		msg, err := cmd.Next(ctx)
		if err != nil {
			return cmd.Wait(ctx)
		}
		for _, values := range msg.Items {
			for _, value := range values {
				visit(value)
				closeFetchLiteral(value)
			}
		}
	}
}

// closeFetchLiteral discards what is left of value's literal, if it has one.
// An error needs no handling here: it also ends the command.
func closeFetchLiteral(value imap.FetchData) {
	var r io.Reader
	switch v := value.(type) {
	case *imap.FetchDataBodySection:
		r = v.Literal
	case *imap.FetchDataBinarySection:
		r = v.Literal
	case *imap.FetchDataLiteral:
		r = v.Literal
	case *imap.FetchDataRaw:
		r = v.Reader
	}
	if closer, ok := r.(io.Closer); ok {
		_ = closer.Close()
	}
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

func readFetchLiteral(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	return io.ReadAll(r)
}

func (c *Client) fetchBinaryFallback(ctx context.Context, byUID bool, id uint32, section *imap.FetchItemBinarySection) (*BinaryFetchData, error) {
	body := &imap.FetchItemBodySection{
		Part:    append([]int(nil), section.Part...),
		Partial: section.Partial,
		Peek:    true,
	}
	var cmd *FetchCommand
	if byUID {
		cmd = c.FetchUID(imap.UIDSetNum(imap.UID(id)), nil, body)
	} else {
		cmd = c.Fetch(imap.SeqSetNum(imap.SeqNum(id)), nil, body)
	}
	var (
		raw     []byte
		found   bool
		readErr error
	)
	err := cmd.readAll(ctx, func(value imap.FetchData) {
		if section, ok := value.(*imap.FetchDataBodySection); ok && !found {
			found = true
			raw, readErr = readFetchLiteral(section.Literal)
		}
	})
	if err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	if !found {
		return nil, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BODY fetch returned no body section"}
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
// BINARY, RFC 3516 section 4.2. A nil options pointer selects the defaults.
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
	item := &imap.FetchItemBinarySectionSize{Part: part}
	var cmd *FetchCommand
	if byUID {
		cmd = c.FetchUID(imap.UIDSetNum(imap.UID(id)), nil, item)
	} else {
		cmd = c.Fetch(imap.SeqSetNum(imap.SeqNum(id)), nil, item)
	}
	var size int64
	found := false
	err := cmd.readAll(ctx, func(value imap.FetchData) {
		if v, ok := value.(imap.FetchDataBinarySectionSize); ok && !found {
			size, found = int64(v), true
		}
	})
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, &imap.Error{Type: imap.ErrorTypeProtocol, Text: "BINARY.SIZE missing from FETCH response"}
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
