package imapclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/kiliant/go-imap"
)

// abandonedFetches starts a FETCH through each method whose Next streams body
// sections.
var abandonedFetches = map[string]func(*Client) *FetchCommand{
	"Fetch": func(c *Client) *FetchCommand {
		return c.Fetch(imap.SeqSetNum(1), nil, &imap.FetchItemBodySection{})
	},
	"FetchSync": func(c *Client) *FetchCommand {
		return c.FetchSync(imap.SeqSetNum(1), nil, &imap.FetchItemBodySection{}).FetchCommand
	},
	"FetchPartial": func(c *Client) *FetchCommand {
		c.addCapabilities([]string{"PARTIAL"})
		return c.FetchPartial(imap.SeqSetNum(1), &PartialFetchOptions{Range: PartialRange{FirstStart: 1, FirstEnd: 1}}, &imap.FetchItemBodySection{})
	},
}

// The body is either complete or still on its way when the caller gives up.
var abandonedBodies = map[string]string{
	"complete": "* 1 FETCH (BODY[] {5}\r\nhello UID 7)\r\n$TAG OK done\r\n",
	"partial":  "* 1 FETCH (BODY[] {500}\r\nhello",
}

func waitReaderDone(t *testing.T, c *Client) {
	t.Helper()
	select {
	case <-c.readerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the reader goroutine did not end")
	}
}

// A body section that the caller never received has no reader that could be
// consumed, so the reader goroutine must not wait for one. (#250)
func TestFetchAbandonedBeforeNextEndsReader(t *testing.T) {
	for method, fetch := range abandonedFetches {
		for body, script := range abandonedBodies {
			t.Run(method+"/"+body, func(t *testing.T) {
				c, _ := scriptedServer(t, script)
				setState(c, StateSelected)
				cmd := fetch(c)
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				if err := cmd.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Wait() = %v, want the context's error", err)
				}
				waitReaderDone(t, c)
			})
		}
	}
}

// A caller may also receive the section and close the client without reading
// all of it. The reader goroutine must end then too. It must leave the
// connection's decoder alone, because the caller can still be reading: run with
// -race. (#250)
func TestFetchAbandonedBeforeReadEndsReader(t *testing.T) {
	for method, fetch := range abandonedFetches {
		for body, script := range abandonedBodies {
			for _, reading := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/reading=%t", method, body, reading), func(t *testing.T) {
					c, _ := scriptedServer(t, script)
					setState(c, StateSelected)
					data, err := fetch(c).Next(testContext(t))
					if err != nil {
						t.Fatal(err)
					}
					section, ok := data.Items["BODY[]"][0].(*imap.FetchDataBodySection)
					if !ok {
						t.Fatalf("Items = %v, want a body section", data.Items)
					}
					_ = c.Close()
					read := make(chan struct{})
					if !reading {
						waitReaderDone(t, c)
					}
					go func() {
						defer close(read)
						_, _ = io.Copy(io.Discard, section.Literal)
					}()
					waitReaderDone(t, c)
					select {
					case <-read:
					case <-time.After(3 * time.Second):
						t.Fatal("reading the section after Close did not end")
					}
				})
			}
		}
	}
}
