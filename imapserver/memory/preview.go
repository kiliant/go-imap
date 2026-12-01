package memory

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"strings"
	"unicode"

	"github.com/kiliant/go-imap"
	servermessage "github.com/kiliant/go-imap/imapserver/message"
)

// previewOf uses the first inline text/plain part with a supported encoding.
// RFC 8970 permits an empty preview when no useful text can be generated.
func previewOf(ctx context.Context, msg *servermessage.Message) (string, error) {
	const previewInputLimit = 16 << 10
	structure := msg.BodyStructure()
	if structure == nil {
		return "", ctx.Err()
	}
	var section *imap.FetchItemBodySection
	var encoding string
	var latin1 bool
	structure.Walk(func(path []int, part imap.BodyStructure) bool {
		if section != nil {
			return false
		}
		if disposition := part.Disposition(); disposition != nil && !strings.EqualFold(disposition.Value, "inline") {
			return false
		}
		if _, ok := part.(*imap.BodyStructureMultiPart); ok {
			return true
		}
		text, ok := part.(*imap.BodyStructureSinglePart)
		if !ok || text.MediaType() != "text/plain" {
			return false
		}
		encoding = strings.ToLower(strings.TrimSpace(text.Encoding))
		switch encoding {
		case "", "7bit", "8bit", "binary", "base64", "quoted-printable":
		default:
			return false
		}
		switch strings.ToLower(strings.TrimSpace(text.Params["charset"])) {
		case "", "us-ascii", "ascii", "utf-8", "utf8":
			latin1 = false
		case "iso-8859-1", "iso8859-1", "latin1", "latin-1":
			latin1 = true
		default:
			return false
		}
		section = &imap.FetchItemBodySection{
			Part: path, Specifier: imap.PartSpecifierText,
			Partial: &imap.SectionPartial{Size: previewInputLimit},
		}
		return false
	})
	if section == nil {
		return "", ctx.Err()
	}
	// BINARY sizes require an exact count and thus decode the whole part.
	// A preview only needs a prefix of the encoded section.
	body, _, err := msg.OpenBodySection(ctx, section, nil)
	if err != nil {
		return "", ctx.Err()
	}
	switch encoding {
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	}
	return previewText(body, latin1), ctx.Err()
}

func previewText(body io.Reader, latin1 bool) string {
	const previewLimit = 200 // Unicode characters, per RFC 8970 section 3.3.
	reader := bufio.NewReader(body)
	readRune := reader.ReadRune
	if latin1 {
		readRune = func() (rune, int, error) {
			b, err := reader.ReadByte()
			return rune(b), 1, err
		}
	}
	var text strings.Builder
	space := false
	for remaining := previewLimit; remaining > 0; {
		char, _, err := readRune()
		if err != nil {
			break
		}
		switch {
		case unicode.IsSpace(char):
			space = text.Len() > 0
		case !unicode.IsControl(char):
			if space {
				if remaining == 1 {
					return text.String()
				}
				text.WriteByte(' ')
				space = false
				remaining--
			}
			text.WriteRune(char)
			remaining--
		}
	}
	return text.String()
}
