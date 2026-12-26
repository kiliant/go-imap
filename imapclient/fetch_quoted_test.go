package imapclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kiliant/go-imap"
)

// fetchLiteralText returns the item key and text of the one value in data that
// has a literal, and whether data also holds the UID that followed it.
func fetchLiteralText(t *testing.T, data *imap.FetchMessageData) (key, text string, hasUID bool) {
	t.Helper()
	for k, values := range data.Items {
		for _, value := range values {
			var r io.Reader
			switch v := value.(type) {
			case *imap.FetchDataBodySection:
				r = v.Literal
			case *imap.FetchDataBinarySection:
				r = v.Literal
			case *imap.FetchDataLiteral:
				r = v.Literal
			case imap.FetchDataUID:
				hasUID = true
				continue
			default:
				t.Fatalf("unexpected value %T", value)
			}
			b, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			key, text = string(k), string(b)
		}
	}
	return key, text, hasUID
}

// The value of these items is an nstring, so a server may send it as a quoted
// string (RFC 3501 section 9). It used to fail the connection (#252).
func TestFetchQuotedSection(t *testing.T) {
	for _, item := range []string{"BODY[]", "BODY[1]", "BODY[1]<5000>", "BODY[HEADER.FIELDS (SUBJECT)]", "BINARY[1]", "RFC822", "RFC822.HEADER", "RFC822.TEXT"} {
		for wire, want := range map[string]string{
			`"abc"`:                "abc",
			`""`:                   "",
			`"a \"b\" \\ {3} (c)"`: `a "b" \ {3} (c)`,
			"NIL":                  "",
			"nil":                  "",
		} {
			t.Run(item+" "+wire, func(t *testing.T) {
				response := fmt.Sprintf("* 1 FETCH (%s %s UID 7)\r\n", item, wire)
				c, _ := extCDial(t, func(tag, line string) string {
					return response + tag + " OK done\r\n"
				})
				var unsolicited []*imap.FetchMessageData
				c.opts.UnilateralData = &UnilateralDataHandler{Fetch: func(data *imap.FetchMessageData) {
					unsolicited = append(unsolicited, data)
				}}
				extCReady(c, []string{"IMAP4REV1"}, nil, true)
				ctx := extCContext(t)
				cmd := c.Fetch(imap.SeqSetNum(1), nil, imap.FetchItemUID)
				data, err := cmd.Next(ctx)
				if err != nil {
					t.Fatal(err)
				}
				// Nothing is streamed, so the whole response is one value.
				if key, text, hasUID := fetchLiteralText(t, data); key != item || text != want || !hasUID {
					t.Errorf("FETCH = %q, %q, UID %v; want %q, %q with the UID", key, text, hasUID, item, want)
				}
				if _, err := cmd.Next(ctx); err != io.EOF {
					t.Fatalf("second Next = %v, want io.EOF", err)
				}
				if err := c.Noop(nil).Wait(ctx); err != nil {
					t.Fatalf("NOOP = %v", err)
				}
				if len(unsolicited) != 1 {
					t.Fatalf("handler called %d times, want 1", len(unsolicited))
				}
				if key, text, hasUID := fetchLiteralText(t, unsolicited[0]); key != item || text != want || !hasUID {
					t.Errorf("unsolicited = %q, %q, UID %v; want %q, %q with the UID", key, text, hasUID, item, want)
				}
			})
		}
	}
}

func TestFetchBinaryQuoted(t *testing.T) {
	c, _ := extCDial(t, func(tag, line string) string {
		if strings.Contains(line, "BINARY") {
			return "* 5 FETCH (BINARY[1] \"abc\" UID 42)\r\n" + tag + " OK done\r\n"
		}
		return tag + " BAD unexpected\r\n"
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	data, err := c.FetchBinaryUID(extCContext(t), 42, &imap.FetchItemBinarySection{Part: []int{1}}, nil)
	if err != nil || string(data.Content) != "abc" {
		t.Fatalf("FetchBinaryUID = %+v, %v", data, err)
	}
}

func TestFetchSectionMalformedValue(t *testing.T) {
	for _, item := range []string{"BODY[1]", "BINARY[1]", "RFC822.TEXT"} {
		for _, wire := range []string{`abc`, `NILE`, `"abc`, `"a\b"`, "\"a\x00b\"", `(abc)`, `42`} {
			t.Run(fmt.Sprintf("%s %q", item, wire), func(t *testing.T) {
				c, _ := extCDial(t, func(tag, _ string) string {
					return "* 1 FETCH (" + item + " " + wire + ")\r\n" + tag + " OK done\r\n"
				})
				extCReady(c, []string{"IMAP4REV1"}, nil, true)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, err := c.Fetch(imap.SeqSetNum(1), nil, imap.FetchItemFlags).Next(ctx)
				var ierr *imap.Error
				if !errors.As(err, &ierr) || ierr.Type != imap.ErrorTypeProtocol {
					t.Fatalf("Next = %v, want a protocol error", err)
				}
			})
		}
	}
}
