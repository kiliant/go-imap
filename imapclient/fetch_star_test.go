package imapclient

import (
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/kiliant/go-imap"
)

// These tests cover #242: "*" is the last message, whose number only the
// server knows, so its data must reach the command that asked for it.

// fetchStarClient starts a client with INBOX selected. updates receives what
// reaches UnilateralDataHandler.Fetch.
func fetchStarClient(t *testing.T, respond func(tag, line string) string) (c *Client, updates chan imap.SeqNum) {
	t.Helper()
	c, _ = extDDial(t, respond)
	updates = make(chan imap.SeqNum, 16)
	c.opts.UnilateralData = &UnilateralDataHandler{
		Fetch: func(data *imap.FetchMessageData) { updates <- data.SeqNum },
	}
	extDReady(c, []string{"IMAP4rev1", "CONDSTORE", "PARTIAL"}, []string{"CONDSTORE"}, true)
	return c, updates
}

func fetchStarCollect(t *testing.T, cmd *FetchCommand) []imap.SeqNum {
	t.Helper()
	ctx := extDContext(t)
	var got []imap.SeqNum
	for {
		data, err := cmd.Next(ctx)
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatalf("Next() = %v", err)
		}
		got = append(got, data.SeqNum)
	}
}

func TestFetchStarClaimsLastMessage(t *testing.T) {
	methods := map[string]func(*Client, imap.SeqSet) *FetchCommand{
		"Fetch": func(c *Client, set imap.SeqSet) *FetchCommand {
			return c.Fetch(set, nil, imap.FetchItemFlags)
		},
		"FetchSync": func(c *Client, set imap.SeqSet) *FetchCommand {
			return c.FetchSync(set, &SyncFetchOptions{ChangedSince: 1}, imap.FetchItemFlags).FetchCommand
		},
		"FetchPartial": func(c *Client, set imap.SeqSet) *FetchCommand {
			return c.FetchPartial(set, &PartialFetchOptions{Range: PartialRange{FirstStart: 1, FirstEnd: 10}}, imap.FetchItemFlags)
		},
	}
	for _, test := range []struct {
		name      string
		set       imap.SeqSet
		responses string
		want      []imap.SeqNum
		unclaimed []imap.SeqNum
	}{
		{"star", imap.SeqSetRange(0, 0), "* 5 FETCH (FLAGS ())\r\n", []imap.SeqNum{5}, nil},
		{"star below range", imap.SeqSetRange(9, 0), "* 5 FETCH (FLAGS ())\r\n", []imap.SeqNum{5}, nil},
		{"star first", imap.SeqSet{{Start: 0, Stop: 9}}, "* 5 FETCH (FLAGS ())\r\n", []imap.SeqNum{5}, nil},
		{"star with number", imap.SeqSet{{Start: 2, Stop: 2}, {}}, "* 2 FETCH (FLAGS ())\r\n* 5 FETCH (FLAGS ())\r\n", []imap.SeqNum{2, 5}, nil},
		{"all", imap.SeqSetRange(1, 0), "* 1 FETCH (FLAGS ())\r\n* 2 FETCH (FLAGS ())\r\n", []imap.SeqNum{1, 2}, nil},
		// Without "*", a message outside the set stays unsolicited.
		{"static", imap.SeqSetNum(5), "* 3 FETCH (FLAGS ())\r\n* 5 FETCH (FLAGS ())\r\n", []imap.SeqNum{5}, []imap.SeqNum{3}},
	} {
		for method, fetch := range methods {
			t.Run(test.name+"/"+method, func(t *testing.T) {
				c, updates := fetchStarClient(t, func(tag, _ string) string {
					return test.responses + tag + " OK done\r\n"
				})
				if got := fetchStarCollect(t, fetch(c, test.set)); !slices.Equal(got, test.want) {
					t.Errorf("claimed = %v, want %v", got, test.want)
				}
				var unclaimed []imap.SeqNum
				for range len(updates) {
					unclaimed = append(unclaimed, <-updates)
				}
				if !slices.Equal(unclaimed, test.unclaimed) {
					t.Errorf("unsolicited = %v, want %v", unclaimed, test.unclaimed)
				}
			})
		}
	}
}

// A caller may reuse its set once the command method has returned.
func TestFetchClaimKeepsOwnSet(t *testing.T) {
	release := make(chan struct{})
	c, updates := fetchStarClient(t, func(tag, _ string) string {
		<-release
		return "* 5 FETCH (FLAGS ())\r\n" + tag + " OK done\r\n"
	})
	set := imap.SeqSetNum(5)
	cmd := c.Fetch(set, nil, imap.FetchItemFlags)
	set[0] = imap.SeqRange{Start: 1, Stop: 1}
	close(release)
	if got := fetchStarCollect(t, cmd); !slices.Equal(got, []imap.SeqNum{5}) {
		t.Errorf("claimed = %v, want [5]", got)
	}
	if len(updates) != 0 {
		t.Error("a requested message was delivered as unsolicited")
	}
}
