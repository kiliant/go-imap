package memory

import (
	"strings"
	"testing"

	servermessage "github.com/kiliant/go-imap/imapserver/message"
)

func TestPreviewOf(t *testing.T) {
	const utf8Text = "Content-Type: text/plain; charset=UTF-8\r\n\r\n"
	longPrefix := strings.Repeat("a", 199)
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "default text",
			raw:  "Subject: title\r\n\r\n\tOne\r\n two \t three  \r\n",
			want: "One two three",
		},
		{
			name: "base64 with Latin-1 and NUL",
			raw:  "Content-Type: text/plain; charset=ISO-8859-1\r\nContent-Transfer-Encoding: base64\r\n\r\nY2Fm6QB4",
			want: "caféx",
		},
		{
			name: "limit counts characters",
			raw:  utf8Text + longPrefix + "éé",
			want: longPrefix + "é",
		},
		{
			name: "malformed UTF-8",
			raw:  utf8Text + "a\xffb",
			want: "a�b",
		},
		{
			name: "no supported text",
			raw:  "Content-Type: application/octet-stream\r\n\r\nbinary data",
			want: "",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			msg, err := servermessage.Analyze(ctx, strings.NewReader(test.raw), int64(len(test.raw)), nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := previewOf(ctx, msg)
			if err != nil || got != test.want {
				t.Fatalf("preview = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}
