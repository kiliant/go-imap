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

func TestFetchBinaryNative(t *testing.T) {
	payload := "hello\x00world"
	c, _ := extCDial(t, func(tag, line string) string {
		if strings.Contains(line, "UID FETCH") {
			return fmt.Sprintf("* 1 FETCH (UID 7 BINARY[] ~{%d}\r\n%s)\r\n%s OK done\r\n", len(payload), payload, tag)
		}
		return tag + " BAD unexpected\r\n"
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	data, err := c.FetchBinaryUID(extCContext(t), 7, &imap.FetchItemBinarySection{Peek: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if data.FellBack || string(data.Content) != payload {
		t.Fatalf("data = %#v content=%q", data, data.Content)
	}
}

// A response can reach the client as several values, and the server may send
// other message data while the command runs. The BINARY methods read all of it
// and leave the connection usable (#243).
func TestFetchBinaryReadsWholeResponse(t *testing.T) {
	const encoded = "Content-Transfer-Encoding: base64\r\n\r\nYWJj"
	section := &imap.FetchItemBinarySection{Part: []int{1}, Peek: true}
	content := func(data *BinaryFetchData, err error) (string, error) {
		if err != nil {
			return "", err
		}
		return string(data.Content), nil
	}
	bySeq := func(ctx context.Context, c *Client) (string, error) {
		return content(c.FetchBinary(ctx, 5, section, nil))
	}
	byUID := func(ctx context.Context, c *Client) (string, error) {
		return content(c.FetchBinaryUID(ctx, 42, section, nil))
	}
	partial := func(ctx context.Context, c *Client) (string, error) {
		return content(c.FetchBinary(ctx, 5, &imap.FetchItemBinarySection{Part: []int{1}, Partial: &imap.SectionPartial{Offset: 3, Size: 3}}, nil))
	}
	sizeByUID := func(ctx context.Context, c *Client) (string, error) {
		size, err := c.FetchBinarySizeUID(ctx, 42, []int{1}, nil)
		return fmt.Sprint(size), err
	}
	binary := []string{"IMAP4REV1", "BINARY"}
	for _, test := range []struct {
		name      string
		caps      []string
		call      func(context.Context, *Client) (string, error)
		responses string
		want      string
	}{
		{"UID after literal", binary, byUID, "* 5 FETCH (BINARY[1] ~{3}\r\nabc UID 42)\r\n", "abc"},
		{"FLAGS after literal", binary, bySeq, "* 5 FETCH (BINARY[1] ~{3}\r\nabc FLAGS (\\Seen))\r\n", "abc"},
		{"UID after empty literal", binary, byUID, "* 5 FETCH (BINARY[1] ~{0}\r\n UID 42)\r\n", ""},
		{"UID after NIL", binary, byUID, "* 5 FETCH (BINARY[1] NIL UID 42)\r\n", ""},
		{"other message first", binary, byUID, "* 3 FETCH (FLAGS (\\Seen))\r\n* 5 FETCH (UID 42 BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"other message last", binary, byUID, "* 5 FETCH (UID 42 BINARY[1] ~{3}\r\nabc)\r\n* 3 FETCH (FLAGS (\\Seen))\r\n", "abc"},
		{"repeated literal", binary, bySeq, "* 5 FETCH (BINARY[1] ~{3}\r\nabc)\r\n* 5 FETCH (BINARY[1] ~{3}\r\nxyz)\r\n", "abc"},
		// A UID FETCH claims every FETCH response, so content that arrives
		// for another message must not be taken for the wanted one.
		{"content of other message first", binary, byUID, "* 6 FETCH (UID 43 BINARY[1] ~{3}\r\nxyz)\r\n* 5 FETCH (UID 42 BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"content of other message first, UID after literal", binary, byUID, "* 6 FETCH (BINARY[1] ~{3}\r\nxyz UID 43)\r\n* 5 FETCH (BINARY[1] ~{3}\r\nabc UID 42)\r\n", "abc"},
		{"content of other message last", binary, byUID, "* 5 FETCH (BINARY[1] ~{3}\r\nabc UID 42)\r\n* 6 FETCH (BINARY[1] ~{3}\r\nxyz UID 43)\r\n", "abc"},
		{"same sequence number after expunge", binary, byUID, "* 5 FETCH (UID 41 FLAGS ())\r\n* 5 EXPUNGE\r\n* 5 FETCH (BINARY[1] ~{3}\r\nabc UID 42)\r\n", "abc"},
		{"UID before two literals", binary, byUID, "* 6 FETCH (UID 43 BODY[2] {2}\r\nno BINARY[1] ~{3}\r\nxyz)\r\n* 5 FETCH (UID 42 BODY[2] {2}\r\nno BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"no UID", binary, byUID, "* 5 FETCH (BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"no UID, then the right one", binary, byUID, "* 6 FETCH (BINARY[1] ~{3}\r\nxyz)\r\n* 5 FETCH (UID 42 BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"other section first", binary, bySeq, "* 5 FETCH (BINARY[2] ~{3}\r\nxyz BINARY[1]<0> ~{3}\r\nxyz BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"other partial first", binary, partial, "* 5 FETCH (BINARY[1]<0> ~{3}\r\nxyz)\r\n* 5 FETCH (BINARY[1]<3> ~{3}\r\nabc)\r\n", "abc"},
		{"partial without origin", binary, partial, "* 5 FETCH (BINARY[1] ~{3}\r\nabc)\r\n", "abc"},
		{"fallback, content of other message first", []string{"IMAP4REV1"}, byUID, fmt.Sprintf("* 6 FETCH (UID 43 BODY[1] {3}\r\nxyz)\r\n* 5 FETCH (BODY[1] {%d}\r\n%s UID 42)\r\n", len(encoded), encoded), "abc"},
		{"fallback, other section first", []string{"IMAP4REV1"}, bySeq, fmt.Sprintf("* 5 FETCH (BODY[1.MIME] {3}\r\nxyz BODY[1] {%d}\r\n%s)\r\n", len(encoded), encoded), "abc"},
		{"size of other message first", binary, sizeByUID, "* 6 FETCH (UID 43 BINARY.SIZE[1] 9)\r\n* 5 FETCH (BINARY.SIZE[1] 3 UID 42)\r\n", "3"},
		{"size of other section first", binary, sizeByUID, "* 5 FETCH (UID 42 BINARY.SIZE[2] 9 BINARY.SIZE[1] 3)\r\n", "3"},
		{"unrequested literals", binary, bySeq, "* 5 FETCH (BODY[2] {2}\r\nno RFC822 {2}\r\nno BINARY[1] ~{3}\r\nabc BODY[2] {2}\r\nno)\r\n", "abc"},
		{"fallback, UID after literal", []string{"IMAP4REV1"}, byUID, fmt.Sprintf("* 5 FETCH (BODY[1] {%d}\r\n%s UID 42)\r\n", len(encoded), encoded), "abc"},
		{"fallback, other message first", []string{"IMAP4REV1"}, byUID, fmt.Sprintf("* 3 FETCH (FLAGS ())\r\n* 5 FETCH (UID 42 BODY[1] {%d}\r\n%s)\r\n", len(encoded), encoded), "abc"},
		{"size, other message first", binary, sizeByUID, "* 3 FETCH (FLAGS ())\r\n* 5 FETCH (UID 42 BINARY.SIZE[1] 3)\r\n", "3"},
		{"size, other message last", binary, sizeByUID, "* 5 FETCH (UID 42 BINARY.SIZE[1] 3)\r\n* 3 FETCH (FLAGS ())\r\n", "3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := extCDial(t, func(tag, line string) string {
				if strings.Contains(line, "FETCH") {
					return test.responses + tag + " OK done\r\n"
				}
				return tag + " OK done\r\n"
			})
			extCReady(c, test.caps, nil, true)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got, err := test.call(ctx, c)
			if err != nil || got != test.want {
				t.Fatalf("got %q, %v; want %q", got, err, test.want)
			}
			if err := c.Noop(nil).Wait(ctx); err != nil {
				t.Fatalf("NOOP afterwards = %v", err)
			}
		})
	}
}

// A command that ends with OK and without the requested item is an error of
// the one error type, on every path. It wraps io.EOF, which the fallback and
// the size methods returned bare before #243.
func TestFetchBinaryMissingItem(t *testing.T) {
	for _, test := range []struct {
		name string
		caps []string
		call func(context.Context, *Client) error
	}{
		{"native", []string{"IMAP4REV1", "BINARY"}, func(ctx context.Context, c *Client) error {
			_, err := c.FetchBinaryUID(ctx, 42, nil, nil)
			return err
		}},
		{"fallback", []string{"IMAP4REV1"}, func(ctx context.Context, c *Client) error {
			_, err := c.FetchBinaryUID(ctx, 42, nil, nil)
			return err
		}},
		{"size", []string{"IMAP4REV1", "BINARY"}, func(ctx context.Context, c *Client) error {
			_, err := c.FetchBinarySizeUID(ctx, 42, nil, nil)
			return err
		}},
	} {
		for _, responses := range []string{
			"",
			"* 3 FETCH (FLAGS ())\r\n* 4 FETCH (FLAGS ())\r\n",
			"* 6 FETCH (UID 43 BINARY[] ~{3}\r\nxyz BODY[] {3}\r\nxyz BINARY.SIZE[] 3)\r\n",
			"* 6 FETCH (BINARY[] ~{3}\r\nxyz BODY[] {3}\r\nxyz BINARY.SIZE[] 3 UID 43)\r\n",
		} {
			t.Run(fmt.Sprintf("%s/%q", test.name, responses), func(t *testing.T) {
				c, _ := extCDial(t, func(tag, _ string) string { return responses + tag + " OK done\r\n" })
				extCReady(c, test.caps, nil, true)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				err := test.call(ctx, c)
				var ierr *imap.Error
				if !errors.As(err, &ierr) || ierr.Type != imap.ErrorTypeProtocol || !errors.Is(err, io.EOF) {
					t.Fatalf("err = %v (%T), want a protocol error that wraps io.EOF", err, err)
				}
			})
		}
	}
}

// The context ends the call even while the server withholds the rest of a
// literal.
func TestFetchBinaryContextEndsDuringLiteral(t *testing.T) {
	for _, test := range []struct {
		name, response string
		caps           []string
	}{
		{"native", "* 5 FETCH (BINARY[] ~{30}\r\nabc", []string{"IMAP4REV1", "BINARY"}},
		{"fallback", "* 5 FETCH (BODY[] {30}\r\nabc", []string{"IMAP4REV1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := extCDial(t, func(string, string) string { return test.response })
			extCReady(c, test.caps, nil, true)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := c.FetchBinary(ctx, 5, nil, nil)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want the context's", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("still blocked after the context ended")
			}
		})
	}
}

func TestFetchBinaryEmptyFetchIsProtocolError(t *testing.T) {
	c, _ := extCDial(t, func(tag, line string) string {
		return tag + " OK nothing fetched\r\n"
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	_, err := c.FetchBinary(extCContext(t), 1, nil, &BinaryFetchOptions{DisableUnknownCTEFallback: true})
	if err == nil {
		t.Fatal("expected error")
	}
	var ie *imap.Error
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v (%T), want *imap.Error", err, err)
	}
}

func TestFetchBinaryUnknownCTEFallback(t *testing.T) {
	encoded := "aGVsbG8="
	decoded := "hello"
	step := 0
	c, _ := extCDial(t, func(tag, line string) string {
		step++
		switch {
		case strings.Contains(line, "BINARY"):
			return tag + " NO [UNKNOWN-CTE] cannot decode\r\n"
		case strings.Contains(line, "BODY.PEEK"):
			msg := "Content-Transfer-Encoding: base64\r\n\r\n" + encoded
			return fmt.Sprintf("* 1 FETCH (BODY[] {%d}\r\n%s)\r\n%s OK done\r\n", len(msg), msg, tag)
		default:
			return tag + " BAD unexpected\r\n"
		}
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	data, err := c.FetchBinary(extCContext(t), 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !data.FellBack || data.CTE == "" || string(data.Content) != decoded {
		t.Fatalf("data = %#v content=%q", data, data.Content)
	}
}

func TestFetchBinaryUnknownCTEAfterEmptyFetch(t *testing.T) {
	// Server sends a FETCH without BINARY, then tags NO [UNKNOWN-CTE].
	encoded := "aGVsbG8="
	c, _ := extCDial(t, func(tag, line string) string {
		switch {
		case strings.Contains(line, "BINARY"):
			return "* 1 FETCH (FLAGS (\\Seen))\r\n" + tag + " NO [UNKNOWN-CTE] cannot decode\r\n"
		case strings.Contains(line, "BODY.PEEK"):
			msg := "Content-Transfer-Encoding: base64\r\n\r\n" + encoded
			return fmt.Sprintf("* 1 FETCH (BODY[] {%d}\r\n%s)\r\n%s OK done\r\n", len(msg), msg, tag)
		default:
			return tag + " BAD unexpected\r\n"
		}
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	data, err := c.FetchBinary(extCContext(t), 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !data.FellBack || string(data.Content) != "hello" {
		t.Fatalf("data = %#v content=%q", data, data.Content)
	}
}

func TestFetchBinaryFallbackWithoutCapability(t *testing.T) {
	encoded := "aGVsbG8="
	c, server := extCDial(t, func(tag, line string) string {
		msg := "Content-Transfer-Encoding: base64\r\n\r\n" + encoded
		return fmt.Sprintf("* 1 FETCH (BODY[] {%d}\r\n%s)\r\n%s OK done\r\n", len(msg), msg, tag)
	})
	extCReady(c, []string{"IMAP4REV1"}, nil, true)
	data, err := c.FetchBinary(extCContext(t), 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !data.FellBack || string(data.Content) != "hello" {
		t.Fatalf("data = %#v", data)
	}
	if strings.Contains(server.LastLine(), "BINARY") {
		t.Fatalf("BINARY was sent without capability: %q", server.LastLine())
	}
}

func TestFetchBinaryDisableFallback(t *testing.T) {
	c, server := extCDial(t, func(tag, line string) string {
		return tag + " NO [UNKNOWN-CTE] cannot decode\r\n"
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	_, err := c.FetchBinary(extCContext(t), 1, nil, &BinaryFetchOptions{DisableUnknownCTEFallback: true})
	if err == nil {
		t.Fatal("expected UNKNOWN-CTE error")
	}
	var ie *imap.Error
	if !errors.As(err, &ie) || !strings.EqualFold(string(ie.Code), string(imap.CodeUnknownCTE)) {
		t.Fatalf("err = %v", err)
	}
	if len(server.Lines()) != 1 {
		t.Fatalf("lines = %q", server.Lines())
	}
}

func TestFetchBinarySize(t *testing.T) {
	c, _ := extCDial(t, func(tag, line string) string {
		return "* 1 FETCH (BINARY.SIZE[] 42)\r\n" + tag + " OK done\r\n"
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	size, err := c.FetchBinarySize(extCContext(t), 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if size != 42 {
		t.Fatalf("size = %d", size)
	}
}

func TestFetchBinarySizeRequiresCapability(t *testing.T) {
	c, server := extCDial(t, func(tag, line string) string { return tag + " OK\r\n" })
	extCReady(c, []string{"IMAP4REV1"}, nil, true)
	_, err := c.FetchBinarySize(extCContext(t), 1, nil, nil)
	if !errors.Is(err, ErrCapabilityNotAdvertised) {
		t.Fatalf("err = %v", err)
	}
	if len(server.Lines()) != 0 {
		t.Fatalf("sent: %q", server.Lines())
	}
}

func TestFetchBinarySizeRejectsZeroID(t *testing.T) {
	c, server := extCDial(t, func(tag, line string) string { return tag + " OK\r\n" })
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	_, err := c.FetchBinarySize(extCContext(t), 0, nil, nil)
	if err == nil {
		t.Fatal("expected zero-id rejection")
	}
	if len(server.Lines()) != 0 {
		t.Fatalf("sent: %q", server.Lines())
	}
}

// The reader goroutine compares sections with the requested one, and can still
// do so after the context ended the call. The caller may reuse its section then;
// the race detector checks that.
func TestFetchBinaryKeepsOwnSection(t *testing.T) {
	for name, caps := range map[string][]string{"native": {"IMAP4REV1", "BINARY"}, "fallback": {"IMAP4REV1"}} {
		t.Run(name, func(t *testing.T) {
			for range 20 {
				c, _ := extCDial(t, func(tag, _ string) string {
					return strings.Repeat("* 5 FETCH (BINARY[2] ~{1}\r\nx BODY[2] {1}\r\nx)\r\n", 200) + tag + " OK done\r\n"
				})
				extCReady(c, caps, nil, true)
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Microsecond)
				section := &imap.FetchItemBinarySection{Part: []int{1}, Partial: &imap.SectionPartial{Size: 1}}
				_, _ = c.FetchBinary(ctx, 5, section, nil)
				section.Part[0] = 3
				section.Partial.Offset = 7
				cancel()
			}
		})
	}
}

// Two concurrent UID commands whose answers arrive in the other order must not
// get each other's content.
func TestFetchBinaryConcurrentOutOfOrder(t *testing.T) {
	tags := make(chan string, 2)
	c, _ := extCDial(t, func(tag, _ string) string {
		tags <- tag
		if len(tags) < 2 {
			return ""
		}
		first, second := <-tags, <-tags
		return "* 6 FETCH (BINARY[] ~{3}\r\nxyz UID 43)\r\n" + second + " OK done\r\n" +
			"* 5 FETCH (BINARY[] ~{3}\r\nabc UID 42)\r\n" + first + " OK done\r\n"
	})
	extCReady(c, []string{"IMAP4REV1", "BINARY"}, nil, true)
	ctx := extCContext(t)
	type result struct {
		data *BinaryFetchData
		err  error
	}
	fetch := func(uid imap.UID) chan result {
		done := make(chan result, 1)
		go func() {
			data, err := c.FetchBinaryUID(ctx, uid, nil, nil)
			done <- result{data, err}
		}()
		return done
	}
	first := fetch(42)
	for len(tags) == 0 {
		time.Sleep(time.Millisecond)
	}
	second := fetch(43)
	if got := <-first; got.err != nil || string(got.data.Content) != "abc" {
		t.Errorf("UID 42 = %+v, want abc", got)
	}
	// The first command claims the second one's response: a UID FETCH cannot
	// know in advance whose it is. The loss has to be reported.
	if got := <-second; !errors.Is(got.err, io.EOF) {
		t.Errorf("UID 43 = %+v, want an error that wraps io.EOF", got)
	}
}
