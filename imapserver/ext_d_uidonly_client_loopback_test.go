package imapserver_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/imapclient"
	"github.com/kiliant/go-imap/imapserver"
	"github.com/kiliant/go-imap/imapserver/memory"
)

// TestLoopbackUIDOnlyClient runs our client against our server under UIDONLY:
// every UIDFETCH the server writes has to reach the client's results or its
// unsolicited data callback (#229).
func TestLoopbackUIDOnlyClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	backend := memory.New(&memory.Options{Users: map[string]string{"alice": "secret"}})
	server := imapserver.New(backend, &imapserver.Options{AllowInsecureAuth: true})
	setup, _ := openLoopbackClient(t, ctx, server, &imapclient.Options{AllowInsecureAuth: true})
	if err := setup.Login(ctx, "alice", "secret", nil); err != nil {
		t.Fatal(err)
	}
	seedMessages(t, ctx, setup, 3)

	updates := make(chan *imap.FetchMessageData, 16)
	client, _ := openLoopbackClient(t, ctx, server, &imapclient.Options{
		AllowInsecureAuth: true,
		UnilateralData: &imapclient.UnilateralDataHandler{
			Fetch: func(data *imap.FetchMessageData) { updates <- data },
		},
	})
	if err := client.Login(ctx, "alice", "secret", nil); err != nil {
		t.Fatal(err)
	}
	if enabled, err := client.Enable(nil, "UIDONLY").Wait(ctx); err != nil || len(enabled) != 1 {
		t.Fatalf("ENABLE UIDONLY = %v, %v", enabled, err)
	}
	if _, err := client.Select("INBOX", nil).Wait(ctx); err != nil {
		t.Fatal(err)
	}

	fetchUIDs := func(items ...imap.FetchItem) []imap.UID {
		t.Helper()
		var uids []imap.UID
		cmd := client.FetchUID(imap.UIDSetRange(2, 3), nil, items...)
		for {
			data, err := cmd.Next(ctx)
			if errors.Is(err, io.EOF) {
				return uids
			}
			if err != nil {
				t.Fatal(err)
			}
			uids = append(uids, uidOnlyMessage(t, data))
			for _, values := range data.Items {
				if section, ok := values[0].(*imap.FetchDataBodySection); ok {
					if b, err := io.ReadAll(section.Literal); err != nil || len(b) == 0 {
						t.Fatalf("body = %q, %v", b, err)
					}
				}
			}
		}
	}
	for name, items := range map[string][]imap.FetchItem{
		"FLAGS":     {imap.FetchItemFlags},
		"UID FLAGS": {imap.FetchItemUID, imap.FetchItemFlags},
		"UID":       {imap.FetchItemUID},
	} {
		if got := fetchUIDs(items...); len(got) != 2 || got[0] != 2 || got[1] != 3 {
			t.Errorf("UID FETCH (%s) = %v, want UIDs 2 and 3", name, got)
		}
	}
	// A body section splits each response, so a UID may repeat.
	seen := map[imap.UID]bool{}
	for _, uid := range fetchUIDs(&imap.FetchItemBodySection{Peek: true}, imap.FetchItemFlags) {
		seen[uid] = true
	}
	if len(seen) != 2 || !seen[2] || !seen[3] {
		t.Errorf("UID FETCH (BODY[]) UIDs = %v, want 2 and 3", seen)
	}
	if len(updates) != 0 {
		t.Fatalf("%d requested responses arrived as unsolicited data", len(updates))
	}

	if err := client.StoreUID(imap.UIDSetNum(2), []imap.Flag{imap.FlagFlagged}, &imapclient.StoreOptions{Op: imapclient.StoreFlagsAdd}).Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 {
		t.Fatalf("UID STORE delivered %d updates, want 1", len(updates))
	}
	if uid := uidOnlyMessage(t, <-updates); uid != 2 {
		t.Errorf("UID STORE update names UID %d, want 2", uid)
	}
}

func uidOnlyMessage(t *testing.T, data *imap.FetchMessageData) imap.UID {
	t.Helper()
	if data.SeqNum != 0 {
		t.Errorf("SeqNum = %d under UIDONLY, want 0", data.SeqNum)
	}
	values := data.Items["UID"]
	if len(values) != 1 {
		t.Fatalf("UID values = %#v, want one", values)
	}
	return imap.UID(values[0].(imap.FetchDataUID))
}
