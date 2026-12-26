//go:build interop

package imapclient_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/imapclient"
	"github.com/kiliant/go-imap/interop/harness"
)

// TestUIDOnlyInterop checks that UID FETCH returns its data after ENABLE
// UIDONLY, when a server sends it as UIDFETCH responses (RFC 9586, #229).
func TestUIDOnlyInterop(t *testing.T) {
	t26ForEachServer(t, func(t *testing.T, ctx context.Context, server *harness.Server, caps map[string]bool, client *imapclient.Client) {
		harness.RequireCapabilities(t, caps, "ENABLE", "UIDONLY")
		mailbox := t08Mailbox(t, ctx, server, client, "uidonly")
		t08Append(t, ctx, client, mailbox, "uidonly one")
		t08Append(t, ctx, client, mailbox, "uidonly two")
		if _, err := client.Enable(nil, "UIDONLY").Wait(ctx); err != nil {
			t08Fail(t, server, client, "ENABLE UIDONLY", err)
		}
		if !client.UIDOnlyEnabled() {
			t.Fatal("the server advertises UIDONLY but did not enable it")
		}
		t26Select(t, ctx, server, client, mailbox)
		want := t08AllUIDs(t, ctx, server, client)
		if len(want) != 2 {
			t.Fatalf("UID SEARCH ALL = %v, want two UIDs", want)
		}
		got := make(map[imap.UID]bool)
		cmd := client.FetchUID(imap.UIDSetNum(want...), nil, imap.FetchItemFlags)
		for {
			data, err := cmd.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t08Fail(t, server, client, "UID FETCH", err)
			}
			if data.SeqNum != 0 {
				t.Errorf("SeqNum = %d under UIDONLY, want 0", data.SeqNum)
			}
			for _, values := range data.Items {
				for _, value := range values {
					if uid, ok := value.(imap.FetchDataUID); ok {
						got[imap.UID(uid)] = true
					}
				}
			}
		}
		for _, uid := range want {
			if !got[uid] {
				t.Errorf("UID FETCH returned no data for UID %d: %v", uid, got)
			}
		}
	})
}
