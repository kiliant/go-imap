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

// TestFetchStarInterop checks that FETCH * returns the last message (#242).
func TestFetchStarInterop(t *testing.T) {
	t26ForEachServer(t, func(t *testing.T, ctx context.Context, server *harness.Server, _ map[string]bool, client *imapclient.Client) {
		mailbox := t08Mailbox(t, ctx, server, client, "fetchstar")
		t08Append(t, ctx, client, mailbox, "fetchstar one")
		t08Append(t, ctx, client, mailbox, "fetchstar two")
		t26Select(t, ctx, server, client, mailbox)
		found := false
		cmd := client.Fetch(imap.SeqSetRange(0, 0), nil, imap.FetchItemUID)
		for {
			data, err := cmd.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t08Fail(t, server, client, "FETCH *", err)
			}
			found = found || data.SeqNum == 2
		}
		if !found {
			t.Error("FETCH * returned no data for message 2, the last one")
		}
	})
}
