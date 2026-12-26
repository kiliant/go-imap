package imapclient

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kiliant/go-imap"
)

// These tests cover #229: after ENABLE UIDONLY a server sends message data as
// UIDFETCH responses (RFC 9586 section 3.3), whose number is a UID.

// uidFetchClient starts a client whose session has UIDONLY enabled and INBOX
// selected. updates receives what reaches UnilateralDataHandler.Fetch.
func uidFetchClient(t *testing.T, respond func(tag, line string) string) (c *Client, updates chan *imap.FetchMessageData) {
	t.Helper()
	c, _ = extDDial(t, respond)
	updates = make(chan *imap.FetchMessageData, 16)
	c.opts.UnilateralData = &UnilateralDataHandler{
		Fetch: func(data *imap.FetchMessageData) { updates <- data },
	}
	extDReady(c, []string{"IMAP4rev1", "UIDONLY", "CONDSTORE", "QRESYNC", "PARTIAL"}, []string{"UIDONLY", "QRESYNC", "CONDSTORE"}, true)
	return c, updates
}

// uidFetchCollect reads every value of cmd, draining body sections, and
// returns the UID of each value with the section text it carried.
func uidFetchCollect(t *testing.T, ctx context.Context, cmd *FetchCommand) (uids []imap.UID, bodies []string) {
	t.Helper()
	for {
		data, err := cmd.Next(ctx)
		if errors.Is(err, io.EOF) {
			return uids, bodies
		}
		if err != nil {
			t.Fatalf("Next() = %v", err)
		}
		uids = append(uids, uidFetchUID(t, data))
		body := ""
		for _, values := range data.Items {
			for _, value := range values {
				if section, ok := value.(*imap.FetchDataBodySection); ok {
					b, err := io.ReadAll(section.Literal)
					if err != nil {
						t.Fatal(err)
					}
					body += string(b)
				}
			}
		}
		bodies = append(bodies, body)
	}
}

// uidFetchUID returns the UID of data and checks that SeqNum is zero and that
// the UID is there exactly once.
func uidFetchUID(t *testing.T, data *imap.FetchMessageData) imap.UID {
	t.Helper()
	if data.SeqNum != 0 {
		t.Errorf("SeqNum = %d, want 0 for UIDFETCH", data.SeqNum)
	}
	var uids []imap.UID
	for _, values := range data.Items {
		for _, value := range values {
			if uid, ok := value.(imap.FetchDataUID); ok {
				uids = append(uids, imap.UID(uid))
			}
		}
	}
	if len(uids) != 1 {
		t.Fatalf("UID values = %v in %#v, want one", uids, data.Items)
	}
	return uids[0]
}

func wantUIDs(t *testing.T, what string, got []imap.UID, want ...imap.UID) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s UIDs = %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s UIDs = %v, want %v", what, got, want)
		}
	}
}

func TestUIDFetchCommandResults(t *testing.T) {
	// UID 50 is outside every requested static set: a concurrent flag change.
	const responses = "* 42 UIDFETCH (FLAGS (\\Seen))\r\n" +
		"* 50 UIDFETCH (FLAGS (\\Flagged))\r\n" +
		"* 43 UIDFETCH (UID 43 FLAGS ())\r\n"
	set := imap.UIDSetRange(42, 43)
	for _, test := range []struct {
		name      string
		fetch     func(c *Client) *FetchCommand
		want      []imap.UID
		unclaimed []imap.UID
	}{
		{"FetchUID", func(c *Client) *FetchCommand {
			return c.FetchUID(set, nil, imap.FetchItemFlags)
		}, []imap.UID{42, 43}, []imap.UID{50}},
		{"FetchUIDSync", func(c *Client) *FetchCommand {
			return c.FetchUIDSync(set, &SyncFetchOptions{ChangedSince: 1}, imap.FetchItemFlags).FetchCommand
		}, []imap.UID{42, 43}, []imap.UID{50}},
		{"FetchUIDPartial", func(c *Client) *FetchCommand {
			return c.FetchUIDPartial(set, &PartialFetchOptions{Range: PartialRange{FirstStart: 1, FirstEnd: 10}}, imap.FetchItemFlags)
		}, []imap.UID{42, 43}, []imap.UID{50}},
		// Only the server knows which UID "*" is.
		{"wildcard", func(c *Client) *FetchCommand {
			return c.FetchUID(imap.UIDSet{{Start: 42, Stop: 0}}, nil, imap.FetchItemFlags)
		}, []imap.UID{42, 50, 43}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, updates := uidFetchClient(t, func(tag, line string) string {
				if !strings.Contains(line, "UID FETCH") {
					return tag + " BAD unexpected\r\n"
				}
				return responses + tag + " OK done\r\n"
			})
			ctx := extDContext(t)
			got, _ := uidFetchCollect(t, ctx, test.fetch(c))
			wantUIDs(t, "claimed", got, test.want...)
			var unclaimed []imap.UID
			for range len(updates) {
				unclaimed = append(unclaimed, uidFetchUID(t, <-updates))
			}
			wantUIDs(t, "unsolicited", unclaimed, test.unclaimed...)
		})
	}
}

// These methods run a UID FETCH of their own. Before #229 the SORT fallback
// returned an empty order without an error, and the BINARY methods failed.
func TestUIDFetchBehindOtherMethods(t *testing.T) {
	c, _ := uidFetchClient(t, func(tag, line string) string {
		switch {
		case strings.Contains(line, "UID SEARCH"):
			return "* SEARCH 41 42\r\n" + tag + " OK done\r\n"
		case strings.Contains(line, "BINARY.SIZE"):
			return "* 42 UIDFETCH (BINARY.SIZE[1] 3)\r\n" + tag + " OK done\r\n"
		case strings.Contains(line, "BINARY"):
			return "* 42 UIDFETCH (BINARY[1] ~{3}\r\nabc)\r\n" + tag + " OK done\r\n"
		case strings.Contains(line, "UID FETCH"):
			return "* 41 UIDFETCH (RFC822.SIZE 20)\r\n* 42 UIDFETCH (RFC822.SIZE 10)\r\n" + tag + " OK done\r\n"
		}
		return tag + " BAD unexpected\r\n"
	})
	ctx := extDContext(t)
	sorted, err := c.SortUID(ctx, []SortKeySpec{{Key: imap.SortKeySize}}, imap.SearchAll, &SortOptions{AllowClientFallback: true})
	if err != nil {
		t.Fatalf("SortUID = %v", err)
	}
	wantUIDs(t, "sorted", sorted.UIDs, 42, 41)

	c.setCapabilities([]string{"IMAP4rev1", "UIDONLY", "BINARY"})
	data, err := c.FetchBinaryUID(ctx, 42, &imap.FetchItemBinarySection{Part: []int{1}}, nil)
	if err != nil {
		t.Fatalf("FetchBinaryUID = %v", err)
	}
	if string(data.Content) != "abc" {
		t.Fatalf("FetchBinaryUID content = %q", data.Content)
	}
	size, err := c.FetchBinarySizeUID(ctx, 42, []int{1}, nil)
	if err != nil || size != 3 {
		t.Fatalf("FetchBinarySizeUID = %d, %v", size, err)
	}
}

// A caller may reuse its set once the command method has returned.
func TestUIDFetchClaimKeepsOwnSet(t *testing.T) {
	release := make(chan struct{})
	c, updates := uidFetchClient(t, func(tag, _ string) string {
		<-release
		return "* 42 UIDFETCH (FLAGS ())\r\n" + tag + " OK done\r\n"
	})
	set := imap.UIDSetRange(42, 42)
	cmd := c.FetchUID(set, nil, imap.FetchItemFlags)
	set[0] = imap.UIDRange{Start: 1, Stop: 1}
	close(release)
	got, _ := uidFetchCollect(t, extDContext(t), cmd)
	wantUIDs(t, "claimed", got, 42)
	if len(updates) != 0 {
		t.Fatal("a requested message was delivered as unsolicited")
	}
}

// A streamed body section splits a response into several values. With SeqNum
// zero, only the UID says which message each one belongs to.
func TestUIDFetchStreamedPortionsCarryUID(t *testing.T) {
	c, _ := uidFetchClient(t, func(tag, _ string) string {
		return "* 7 UIDFETCH (FLAGS () BODY[] {5}\r\nhello RFC822.SIZE 5)\r\n" +
			"* 8 UIDFETCH (BODY[] {5}\r\nworld)\r\n" +
			"* 9 UIDFETCH (BODY[] {3}\r\nend UID 9)\r\n" +
			tag + " OK done\r\n"
	})
	cmd := c.FetchUID(imap.UIDSetRange(7, 9), nil, &imap.FetchItemBodySection{}, imap.FetchItemRFC822Size)
	uids, bodies := uidFetchCollect(t, extDContext(t), cmd)
	wantUIDs(t, "streamed", uids, 7, 7, 8, 9, 9)
	if got := strings.Join(bodies, "|"); got != "hello||world|end|" {
		t.Fatalf("bodies = %q", got)
	}
}

// STORE has no result of its own: its flag updates are unsolicited data, as
// they are without UIDONLY.
func TestUIDFetchFromStoreIsUnsolicited(t *testing.T) {
	c, updates := uidFetchClient(t, func(tag, line string) string {
		if !strings.Contains(line, "UID STORE") {
			return tag + " BAD unexpected\r\n"
		}
		return "* 42 UIDFETCH (FLAGS (\\Seen) MODSEQ (12))\r\n" + tag + " OK done\r\n"
	})
	if err := c.StoreUID(imap.UIDSetNum(42), []imap.Flag{imap.FlagSeen}, &StoreOptions{Op: StoreFlagsAdd}).Wait(extDContext(t)); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 {
		t.Fatalf("Fetch called %d times, want 1", len(updates))
	}
	data := <-updates
	wantUIDs(t, "STORE", []imap.UID{uidFetchUID(t, data)}, 42)
	flags, ok := data.Items["FLAGS"][0].(imap.FetchDataFlags)
	if !ok || len(flags) != 1 || flags[0] != imap.FlagSeen {
		t.Fatalf("FLAGS = %#v", data.Items["FLAGS"])
	}
}

// RFC 9586 section 3.7: QRESYNC reports changed messages as UIDFETCH too.
func TestUIDFetchDuringSelectSync(t *testing.T) {
	c, updates := uidFetchClient(t, func(tag, line string) string {
		if !strings.Contains(line, "SELECT") {
			return tag + " BAD unexpected\r\n"
		}
		return "* 3 EXISTS\r\n* OK [UIDVALIDITY 5] ok\r\n* OK [HIGHESTMODSEQ 20] ok\r\n" +
			"* VANISHED (EARLIER) 40\r\n" +
			"* 42 UIDFETCH (FLAGS (\\Seen) MODSEQ (12))\r\n" +
			"* 43 UIDFETCH (UID 43 FLAGS () MODSEQ (13))\r\n" +
			tag + " OK [READ-WRITE] done\r\n"
	})
	data, err := c.SelectSync("INBOX", &SyncSelectOptions{
		QResync: &QResyncOptions{UIDValidity: 5, ModSeq: 10},
	}).Wait(extDContext(t))
	if err != nil {
		t.Fatal(err)
	}
	var got []imap.UID
	for _, message := range data.Fetched {
		got = append(got, uidFetchUID(t, message))
	}
	wantUIDs(t, "Fetched", got, 42, 43)
	if len(updates) != 0 {
		t.Fatal("a SELECT result was delivered as unsolicited")
	}
}

// Without a Fetch callback, unsolicited UIDFETCH is skipped undecoded.
func TestUIDFetchWithoutHandler(t *testing.T) {
	c, _ := uidFetchClient(t, func(tag, _ string) string {
		return "* 9 UIDFETCH (BODY[] {5}\r\nhello UID 0)\r\n" + tag + " OK done\r\n"
	})
	c.opts.UnilateralData = nil
	if err := c.Noop(nil).Wait(extDContext(t)); err != nil {
		t.Fatalf("NOOP = %v", err)
	}
}

func TestUIDFetchMalformed(t *testing.T) {
	for _, response := range []string{
		"* 0 UIDFETCH (FLAGS ())",
		"* 42 UIDFETCH (UID 41 FLAGS ())",
		"* 42 UIDFETCH (BODY[] {1}\r\nx UID 41)",
		"* 42 UIDFETCH FLAGS",
	} {
		for _, command := range []string{"fetch", "noop", "select"} {
			t.Run(command+"/"+strings.ReplaceAll(response, "\r\n", " "), func(t *testing.T) {
				c, _ := uidFetchClient(t, func(tag, _ string) string {
					return response + "\r\n" + tag + " OK done\r\n"
				})
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var err error
				switch command {
				case "fetch":
					cmd := c.FetchUID(imap.UIDSet{{Start: 1, Stop: 0}}, nil, imap.FetchItemFlags)
					for err == nil {
						var data *imap.FetchMessageData
						if data, err = cmd.Next(ctx); err == nil {
							for _, values := range data.Items {
								if section, ok := values[0].(*imap.FetchDataBodySection); ok {
									_, _ = io.Copy(io.Discard, section.Literal)
								}
							}
						}
					}
				case "noop":
					err = c.Noop(nil).Wait(ctx)
				case "select":
					_, err = c.SelectSync("INBOX", nil).Wait(ctx)
				}
				var ierr *imap.Error
				if !errors.As(err, &ierr) || ierr.Type != imap.ErrorTypeProtocol {
					t.Fatalf("error = %v, want a protocol error", err)
				}
			})
		}
	}
}
