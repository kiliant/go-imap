package imapserver_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/imapserver"
	"github.com/kiliant/go-imap/imapserver/memory"
)

// limitBackend is the memory backend with RFC 9738 limits. It records what the
// framework asks of the mailbox, because "the backend never has to know" is
// part of the contract.
type limitBackend struct {
	*memory.Backend
	limits   *imapserver.CommandLimits
	err      error
	withdraw string
	queries  int
	largest  int // the most messages one mailbox call was given
	bounds   int // UIDAFTER or UIDBEFORE keys that reached the backend
}

func (b *limitBackend) AllowCapability(_ context.Context, name string, _ *imapserver.CapabilityFilterOptions) bool {
	return !slices.Contains(strings.Fields(b.withdraw), name)
}

func (b *limitBackend) Authenticate(ctx context.Context, info *imapserver.ConnInfo, credentials *imapserver.Credentials, options *imapserver.AuthenticateOptions) (imapserver.Session, error) {
	s, err := b.Backend.Authenticate(ctx, info, credentials, options)
	if err != nil {
		return nil, err
	}
	return &limitSession{
		Session: s, MultiAppendSession: s.(imapserver.MultiAppendSession), MetadataSession: s.(imapserver.MetadataSession),
		UnauthenticateSession: s.(imapserver.UnauthenticateSession),
		multi:                 s.(imapserver.MultiSearchSession), backend: b,
	}, nil
}

type limitSession struct {
	imapserver.Session
	imapserver.MultiAppendSession
	imapserver.MetadataSession
	imapserver.UnauthenticateSession
	multi   imapserver.MultiSearchSession
	backend *limitBackend
}

func (s *limitSession) CommandLimits(context.Context, *imapserver.CommandLimitsOptions) (*imapserver.CommandLimits, error) {
	s.backend.queries++
	return s.backend.limits, s.backend.err
}

// Filter returns the new key itself, as a backend's stored filter may.
func (s *limitSession) Filter(_ context.Context, name string, _ *imapserver.FilterOptions) (imap.SearchCriteria, error) {
	if name == "early" {
		return imap.SearchFuzzy{Criteria: imap.SearchUIDBound{Key: imap.SearchUIDBoundKeyBefore, UID: 5}}, nil
	}
	return imap.SearchUIDBound{Key: imap.SearchUIDBoundKeyAfter, UID: 8}, nil
}

func (s *limitSession) MultiSearch(ctx context.Context, mailboxes []string, criteria imap.SearchCriteria, options *imapserver.MultiSearchOptions) ([]imapserver.MultiSearchMailboxResult, error) {
	s.backend.note(criteria)
	return s.multi.MultiSearch(ctx, mailboxes, criteria, options)
}

func (s *limitSession) Select(ctx context.Context, name string, updater *imapserver.Updater, options *imapserver.SelectOptions) (*imapserver.SelectResult, error) {
	result, err := s.Session.Select(ctx, name, updater, options)
	if err != nil {
		return nil, err
	}
	m := result.Mailbox
	result.Mailbox = &limitMailbox{
		SelectedMailbox: m, CondStoreMailbox: m.(imapserver.CondStoreMailbox), QResyncMailbox: m.(imapserver.QResyncMailbox),
		move: m.(imapserver.MoveMailbox), sort: m.(imapserver.SortMailbox), thread: m.(imapserver.ThreadMailbox), backend: s.backend,
	}
	return result, nil
}

type limitMailbox struct {
	imapserver.SelectedMailbox
	imapserver.CondStoreMailbox
	imapserver.QResyncMailbox
	move    imapserver.MoveMailbox
	sort    imapserver.SortMailbox
	thread  imapserver.ThreadMailbox
	backend *limitBackend
}

func (b *limitBackend) note(criteria imap.SearchCriteria) {
	switch criteria := criteria.(type) {
	case imap.SearchUIDBound:
		b.bounds++
	case imap.SearchAnd:
		for _, child := range criteria {
			b.note(child)
		}
	case imap.SearchOr:
		b.note(criteria.Left)
		b.note(criteria.Right)
	case imap.SearchNot:
		b.note(criteria.Criteria)
	case imap.SearchFuzzy:
		b.note(criteria.Criteria)
	}
}

func (b *limitBackend) size(set imap.UIDSet) {
	n := 0
	for uid := imap.UID(1); uid <= 100; uid++ {
		if set.Contains(uid) {
			n++
		}
	}
	b.largest = max(b.largest, n)
}

func (m *limitMailbox) Search(ctx context.Context, query *imapserver.SearchQuery, options *imapserver.SearchOptions) (*imapserver.SearchResult, error) {
	m.backend.note(query.Criteria())
	return m.SelectedMailbox.Search(ctx, query, options)
}

func (m *limitMailbox) Fetch(ctx context.Context, writer *imapserver.FetchWriter, uids imap.UIDSet, options *imapserver.FetchOptions) error {
	m.backend.size(uids)
	return m.SelectedMailbox.Fetch(ctx, writer, uids, options)
}

func (m *limitMailbox) Store(ctx context.Context, writer *imapserver.FetchWriter, uids imap.UIDSet, flags *imapserver.StoreFlags, options *imapserver.StoreOptions) error {
	m.backend.size(uids)
	return m.SelectedMailbox.Store(ctx, writer, uids, flags, options)
}

func (m *limitMailbox) Copy(ctx context.Context, uids imap.UIDSet, destination string, options *imapserver.CopyOptions) (*imap.CopyData, error) {
	m.backend.size(uids)
	return m.SelectedMailbox.Copy(ctx, uids, destination, options)
}

func (m *limitMailbox) Expunge(ctx context.Context, writer *imapserver.ExpungeWriter, uids *imap.UIDSet, options *imapserver.ExpungeOptions) error {
	if uids != nil {
		m.backend.size(*uids)
	}
	return m.SelectedMailbox.Expunge(ctx, writer, uids, options)
}

func (m *limitMailbox) Move(ctx context.Context, uids imap.UIDSet, destination string, options *imapserver.MoveOptions) (*imap.CopyData, error) {
	m.backend.size(uids)
	return m.move.Move(ctx, uids, destination, options)
}

func (m *limitMailbox) Sort(ctx context.Context, query *imapserver.SearchQuery, keys []imap.SortKeySpec, options *imapserver.SortOptions) ([]imap.UID, error) {
	m.backend.note(query.Criteria())
	return m.sort.Sort(ctx, query, keys, options)
}

func (m *limitMailbox) Thread(ctx context.Context, query *imapserver.SearchQuery, algorithm imap.ThreadAlgorithm, options *imapserver.ThreadOptions) ([]imap.ThreadNode, error) {
	m.backend.note(query.Criteria())
	return m.thread.Thread(ctx, query, algorithm, options)
}

// limitOpen selects INBOX with eight messages, UID 3 to 10 at sequence numbers
// 1 to 8, so that a sequence number is never mistaken for a UID.
func limitOpen(t *testing.T, b *limitBackend, options *imapserver.Options) *r4Wire {
	t.Helper()
	b.Backend = r4Memory()
	review6fFill(t, b.Backend, 10)
	w := r4Open(t, b, options)
	limitRun(t, w, "S OK", "CREATE Target", "SELECT INBOX", "UID STORE 1:2 +FLAGS.SILENT (\\Deleted)", "EXPUNGE",
		// The second SELECT leaves no \Recent message, and so no RECENT responses.
		"SELECT INBOX")
	b.largest, b.bounds = 0, 0
	return w
}

func limitRun(t *testing.T, w *r4Wire, want string, commands ...string) {
	t.Helper()
	for _, command := range commands {
		if got := r4Tagged(w.cmd("S", command)); !strings.HasPrefix(got, want) {
			t.Fatalf("%s = %q, want %s", command, got, want)
		}
	}
}

// limitWant runs one command and requires its responses to start with want, in
// order and without any other response.
func limitWant(t *testing.T, w *r4Wire, command string, want ...string) {
	t.Helper()
	lines := w.cmd("T", command)
	ok := len(lines) == len(want)
	for i := 0; ok && i < len(want); i++ {
		ok = strings.HasPrefix(lines[i], want[i])
	}
	if !ok {
		t.Fatalf("%s:\n got  %s\n want %s", command, strings.Join(lines, "\n      "), strings.Join(want, "\n      "))
	}
}

func messageLimit(n uint32) *limitBackend {
	return &limitBackend{limits: &imapserver.CommandLimits{Messages: n}}
}

func saveLimit(n uint32) *limitBackend {
	return &limitBackend{limits: &imapserver.CommandLimits{Messages: n, MessagesSaveOnly: true}}
}

func TestMessageLimitCapability(t *testing.T) {
	for _, test := range []struct {
		name    string
		backend *limitBackend
		want    string // the one limit token, or empty
		queries int
	}{
		{"message limit", messageLimit(3), "MESSAGELIMIT=3", 1},
		{"save limit", saveLimit(3), "SAVELIMIT=3", 1},
		{"largest value", messageLimit(1<<32 - 1), "MESSAGELIMIT=4294967295", 1},
		{"zero", messageLimit(0), "", 1},
		{"nil", &limitBackend{}, "", 1},
		{"withdrawn", &limitBackend{limits: messageLimit(3).limits, withdraw: "MESSAGELIMIT"}, "", 1},
		{"other one withdrawn", &limitBackend{limits: messageLimit(3).limits, withdraw: "SAVELIMIT"}, "MESSAGELIMIT=3", 1},
		{"both withdrawn", &limitBackend{limits: messageLimit(3).limits, withdraw: "MESSAGELIMIT SAVELIMIT"}, "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := limitOpen(t, test.backend, nil)
			tokens := func() (found []string) {
				for _, line := range w.cmd("C", "CAPABILITY") {
					for _, token := range strings.Fields(line) {
						if strings.Contains(token, "LIMIT") && token != "APPENDLIMIT" {
							found = append(found, token)
						}
					}
				}
				return found
			}
			if got := strings.Join(tokens(), " "); got != test.want {
				t.Errorf("selected: advertised %q, want %q", got, test.want)
			}
			if test.want == "" {
				// A limit the client was not told about is not enforced either.
				limitWant(t, w, "COPY 1:* Target", "T OK [COPYUID ")
				limitRun(t, w, "S NO [CANNOT]", "SEARCH UIDAFTER 3")
			}
			limitRun(t, w, "S OK", "UNAUTHENTICATE")
			if got := tokens(); len(got) != 0 {
				t.Errorf("not authenticated: advertised %q", got)
			}
			if test.backend.queries != test.queries {
				t.Errorf("limit queries = %d, want %d", test.backend.queries, test.queries)
			}
		})
	}
}

func TestMessageLimitQueryFailure(t *testing.T) {
	for name, err := range map[string]error{
		"plain":    errors.New("limits unavailable"),
		"protocol": &imap.Error{Type: imap.ErrorTypeNo, Code: imap.CodeUnavailable, Text: "limits unavailable"},
		"no code":  &imap.Error{Type: imap.ErrorTypeNo, Text: "limits unavailable"},
		"canceled": context.Canceled,
		"timeout":  context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			events := make(chan *imapserver.ServerEvent, 1)
			b := &limitBackend{limits: messageLimit(3).limits, err: err}
			w := limitOpen(t, b, &imapserver.Options{AllowInsecureAuth: true, OnError: func(_ context.Context, event *imapserver.ServerEvent) { events <- event }})
			if lines := w.cmd("C", "CAPABILITY"); r4Has(lines, "MESSAGELIMIT|SAVELIMIT") {
				t.Errorf("advertised a limit after a failed query: %q", lines)
			}
			select {
			case event := <-events:
				if !errors.Is(event.Err, err) {
					t.Errorf("reported %v, want %v", event.Err, err)
				}
			case <-time.After(5 * time.Second):
				t.Error("the failed query was not reported")
			}
			limitWant(t, w, "COPY 1:* Target", "T OK [COPYUID ")
		})
	}
}

func TestMessageLimitFetch(t *testing.T) {
	b := messageLimit(3)
	w := limitOpen(t, b, nil)
	top := []string{"* 6 FETCH ", "* 7 FETCH ", "* 8 FETCH "}
	limited := append(slices.Clone(top), "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "FETCH 1:* (UID)", limited...)
	limitWant(t, w, "UID FETCH 1:* (UID)", limited...)
	// The client continues below the reported UID, until no code is returned.
	limitWant(t, w, "UID FETCH 1:7 (UID)", "* 3 FETCH ", "* 4 FETCH ", "* 5 FETCH ", "T OK [MESSAGELIMIT 3 5] ")
	limitWant(t, w, "UID FETCH 1:4 (UID)", "* 1 FETCH ", "* 2 FETCH ", "T OK UID FETCH completed")
	// Exactly at the limit. UIDs that do not exist do not count.
	limitWant(t, w, "UID FETCH 1:2,8:900 (UID)", append(slices.Clone(top), "T OK UID FETCH completed")...)

	// PARTIAL asks for a window of a certain size, so it is all or nothing.
	limitWant(t, w, "UID FETCH 1:* (UID) (PARTIAL -1:-4)", "T NO [MESSAGELIMIT 3] ")
	limitWant(t, w, "UID FETCH 1:* (UID) (PARTIAL -1:-3)", append(slices.Clone(top), "T OK UID FETCH completed")...)
	limitWant(t, w, "UID FETCH 9:10 (UID) (PARTIAL 1:500)", "* 7 FETCH ", "* 8 FETCH ", "T OK UID FETCH completed")
	if b.largest > 3 {
		t.Errorf("the backend was asked for %d messages at once", b.largest)
	}
}

func TestMessageLimitStore(t *testing.T) {
	b := messageLimit(3)
	w := limitOpen(t, b, nil)
	limitWant(t, w, "STORE 1:* +FLAGS (\\Flagged)", "* 6 FETCH ", "* 7 FETCH ", "* 8 FETCH ", "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "UID STORE 1:7 +FLAGS.SILENT (\\Flagged)", "T OK [MESSAGELIMIT 3 5] ")
	limitWant(t, w, "ESEARCH FLAGGED", `* ESEARCH (TAG "T" MAILBOX INBOX UIDVALIDITY 1) UID ALL 5:10`, "T OK ")

	// MODIFIED keeps the tagged OK, and the limit moves to an untagged NO.
	lines := w.cmd("T", "UID STORE 1:* (UNCHANGEDSINCE 1) +FLAGS.SILENT (\\Seen)")
	if n := len(lines); n < 2 || !strings.HasPrefix(lines[n-2], "* NO [MESSAGELIMIT 3 8] ") || !strings.HasPrefix(lines[n-1], "T OK [MODIFIED 8:10] ") {
		t.Errorf("conditional STORE = %q", lines)
	}
	if b.largest > 3 {
		t.Errorf("the backend was asked for %d messages at once", b.largest)
	}
}

func TestMessageLimitSearch(t *testing.T) {
	w := limitOpen(t, messageLimit(3), nil)
	limitRun(t, w, "S OK", "UID STORE 4,9 +FLAGS.SILENT (\\Flagged)")

	// The messages searched count, not the ones matched.
	limitWant(t, w, "UID SEARCH FLAGGED", "* SEARCH 9", "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "SEARCH FLAGGED", "* SEARCH 7", "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "UID SEARCH UIDBEFORE 8 FLAGGED", "* SEARCH", "T OK [MESSAGELIMIT 3 5] ")
	limitWant(t, w, "UID SEARCH UIDBEFORE 5 FLAGGED", "* SEARCH 4", "T OK UID SEARCH completed")
	limitWant(t, w, "UID SEARCH ALL", "* SEARCH 8 9 10", "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "UID SEARCH OR UID 4 UID 9:10 FLAGGED", "* SEARCH 4 9", "T OK UID SEARCH completed")
	limitWant(t, w, "UID SEARCH NOT UID 5:9", "* SEARCH 3 4 10", "T OK UID SEARCH completed")
	limitWant(t, w, "SEARCH 1:3 UNFLAGGED", "* SEARCH 1 3", "T OK SEARCH completed")

	limitWant(t, w, "UID SEARCH RETURN (COUNT MIN) ALL", `* ESEARCH (TAG "T") UID MIN 8 COUNT 3`, "T OK [MESSAGELIMIT 3 8] ")
	// Section 3.4: the saved result is cut as well.
	limitWant(t, w, "UID SEARCH RETURN (SAVE) ALL", "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "UID SEARCH $", "* SEARCH 8 9 10", "T OK UID SEARCH completed")

	// A context for an incomplete result would report changes against a list
	// the client never got.
	limitWant(t, w, "UID SEARCH RETURN (UPDATE COUNT) ALL", `* NO [NOUPDATE "T"] `, `* ESEARCH (TAG "T") UID COUNT 3`, "T OK [MESSAGELIMIT 3 8] ")
	limitWant(t, w, "NOOP", "T OK ")
	limitWant(t, w, "UID SEARCH RETURN (UPDATE COUNT) UID 9:10", `* ESEARCH (TAG "T") UID COUNT 2`, "T OK UID SEARCH completed")
}

func TestMessageLimitCopyAndAppend(t *testing.T) {
	for name, b := range map[string]*limitBackend{"MESSAGELIMIT": messageLimit(3), "SAVELIMIT": saveLimit(3)} {
		t.Run(name, func(t *testing.T) {
			w := limitOpen(t, b, nil)
			messages := func(want int) {
				t.Helper()
				limitWant(t, w, "STATUS Target (MESSAGES)", fmt.Sprintf("* STATUS Target (MESSAGES %d)", want), "T OK ")
			}
			limitWant(t, w, "COPY 1:* Target", "T NO [MESSAGELIMIT 3 8] ")
			limitWant(t, w, "UID COPY 1:7 Target", "T NO [MESSAGELIMIT 3 5] ")
			messages(0)
			limitWant(t, w, "UID COPY 5:7 Target", "T OK [COPYUID ")
			messages(3)

			literal := " {4+}\r\na\r\n\r"
			limitWant(t, w, "APPEND Target"+strings.Repeat(literal, 4), "T NO [MESSAGELIMIT 3] ")
			messages(3)
			limitWant(t, w, "APPEND Target"+strings.Repeat(literal, 3), "T OK [APPENDUID ")
			messages(6)
			// A missing destination keeps the code that RFC 3501 requires.
			limitWant(t, w, "APPEND Missing"+strings.Repeat(literal, 4), "T NO [TRYCREATE] ")
			if b.largest > 3 {
				t.Errorf("the backend was asked for %d messages at once", b.largest)
			}
		})
	}
}

func TestMessageLimitMove(t *testing.T) {
	b := messageLimit(3)
	w := limitOpen(t, b, nil)
	// UID MOVE repeats with the same argument (RFC 9738 section 3.1).
	gone := func(numbers ...int) (lines []string) {
		for _, n := range numbers {
			lines = append(lines, fmt.Sprintf("* %d EXPUNGE", n))
		}
		return lines
	}
	first := w.cmd("T", "UID MOVE 1:* Target")
	if len(first) != 5 || !strings.HasPrefix(first[0], "* OK [COPYUID ") || !strings.Contains(first[0], " 8:10 1:3]") ||
		!strings.HasPrefix(r4Tagged(first), "T OK [MESSAGELIMIT 3 8] ") {
		t.Fatalf("first MOVE = %q", first)
	}
	if got := r4Tagged(w.cmd("T", "UID MOVE 1:* Target")); !strings.HasPrefix(got, "T OK [MESSAGELIMIT 3 5] ") {
		t.Fatalf("second MOVE = %q", got)
	}
	limitWant(t, w, "UID MOVE 1:* Target", append(append([]string{"* OK [COPYUID "}, gone(1, 1)...), "T OK UID MOVE completed")...)
	limitWant(t, w, "STATUS Target (MESSAGES)", "* STATUS Target (MESSAGES 8)", "T OK ")
	if b.largest > 3 {
		t.Errorf("the backend was asked for %d messages at once", b.largest)
	}
}

func TestMessageLimitExpunge(t *testing.T) {
	b := messageLimit(3)
	w := limitOpen(t, b, nil)
	mark := func(set string) {
		t.Helper()
		for _, uid := range strings.Split(set, ",") {
			limitRun(t, w, "S OK", "UID STORE "+uid+" +FLAGS.SILENT (\\Deleted)")
		}
	}
	// Only \Deleted messages count, not the eight the set names.
	mark("4,9")
	limitWant(t, w, "UID EXPUNGE 1:*", "* 2 EXPUNGE", "* 6 EXPUNGE", "T OK UID EXPUNGE completed")
	limitWant(t, w, "UID EXPUNGE 1:*", "T OK UID EXPUNGE completed")
	// Left: UID 3, 5, 6, 7, 8 and 10.
	mark("3,5,6,8,10")
	lines := w.cmd("T", "UID EXPUNGE 1:*")
	if len(lines) != 4 || !strings.HasPrefix(r4Tagged(lines), "T OK [MESSAGELIMIT 3 6] ") {
		t.Fatalf("limited UID EXPUNGE = %q", lines)
	}
	limitWant(t, w, "UID SEARCH ALL", "* SEARCH 3 5 7", "T OK UID SEARCH completed")
	if b.largest > 3 {
		t.Errorf("the backend was asked for %d messages at once", b.largest)
	}
}

// RFC 9738 section 3.1: EXPUNGE, CLOSE and STATUS UNSEEN must not be limited.
func TestMessageLimitExemptCommands(t *testing.T) {
	for _, command := range []string{"EXPUNGE", "CLOSE"} {
		t.Run(command, func(t *testing.T) {
			w := limitOpen(t, messageLimit(3), nil)
			limitWant(t, w, "STATUS INBOX (UNSEEN)", "* STATUS INBOX (UNSEEN 8)", "T OK ")
			limitRun(t, w, "S OK", "UID STORE 3:5 +FLAGS.SILENT (\\Deleted)", "UID STORE 6:8 +FLAGS.SILENT (\\Deleted)")
			limitRun(t, w, "S OK "+command+" completed", command)
			limitWant(t, w, "STATUS INBOX (MESSAGES)", "* STATUS INBOX (MESSAGES 2)", "T OK ")
		})
	}
	w := limitOpen(t, messageLimit(3), nil)
	limitWant(t, w, "UID SORT (REVERSE ARRIVAL) UTF-8 ALL", "* SORT ", "T OK UID SORT completed")
	limitWant(t, w, "ESEARCH IN (selected) RETURN (COUNT) ALL", `* ESEARCH (TAG "T" MAILBOX INBOX UIDVALIDITY 1) UID COUNT 8`, "T OK ")
	// Section 3.3: threading looks at the whole mailbox, whatever is asked for.
	limitWant(t, w, "THREAD ORDEREDSUBJECT UTF-8 UID 9:10", "T NO [MESSAGELIMIT 3] ")
}

func TestSaveLimitAppliesOnlyToSaving(t *testing.T) {
	w := limitOpen(t, saveLimit(3), nil)
	for _, command := range []string{
		"FETCH 1:* (UID)", "UID STORE 1:* +FLAGS (\\Deleted)", "SEARCH ALL", "THREAD ORDEREDSUBJECT UTF-8 ALL",
		"UID MOVE 3:7 Target", "UID EXPUNGE 1:*",
	} {
		name := strings.Fields(command)[0]
		if lines := w.cmd("T", command); r4Has(lines, "MESSAGELIMIT") || !strings.HasPrefix(r4Tagged(lines), "T OK "+name) {
			t.Errorf("%s = %q", command, lines)
		}
	}
	// The search keys belong to MESSAGELIMIT.
	limitRun(t, w, "S NO [CANNOT]", "SEARCH UIDBEFORE 5")
}

// With QRESYNC the tagged OK of a removal carries HIGHESTMODSEQ, so the limit
// moves to an untagged NO, as RFC 9738 section 3.1 prescribes for EXPUNGEISSUED.
func TestMessageLimitWithQResync(t *testing.T) {
	for _, command := range []string{"UID MOVE 1:* Target", "UID EXPUNGE 1:*"} {
		t.Run(command, func(t *testing.T) {
			w := limitOpen(t, messageLimit(3), nil)
			limitRun(t, w, "S OK", "UID STORE 3:5 +FLAGS.SILENT (\\Deleted)", "UID STORE 6:8 +FLAGS.SILENT (\\Deleted)", "UNSELECT", "ENABLE QRESYNC", "SELECT INBOX")
			lines := w.cmd("T", command)
			limit := r4Index(lines, `^\* NO \[MESSAGELIMIT 3 \d+\] `)
			if limit < 0 || limit != len(lines)-2 || !r4Has(lines[limit+1:], `^T OK \[HIGHESTMODSEQ \d+\] `) {
				t.Errorf("%s = %q", command, lines)
			}
		})
	}
}

// VANISHED (EARLIER) reports removals, not messages the command processes, so
// the limit does not shorten it.
func TestMessageLimitKeepsVanishedComplete(t *testing.T) {
	w := limitOpen(t, messageLimit(3), nil)
	limitRun(t, w, "S OK", "UNSELECT", "ENABLE QRESYNC", "SELECT INBOX")
	limitWant(t, w, "UID FETCH 1:* (UID) (CHANGEDSINCE 1 VANISHED)",
		"* VANISHED (EARLIER) 1:2", "* 6 FETCH ", "* 7 FETCH ", "* 8 FETCH ", "T OK [MESSAGELIMIT 3 8] ")
}

// Every command that takes search keys resolves UIDAFTER and UIDBEFORE, so
// that a backend compiled before them never meets the new criteria type
// (docs/API-STABILITY.md section 10).
func TestUIDBoundKeysNeverReachTheBackend(t *testing.T) {
	b := messageLimit(50)
	w := limitOpen(t, b, nil)
	for keys, want := range map[string][]int{
		"UIDAFTER 8":                       {9, 10},
		"UIDAFTER 10":                      nil,
		"UIDAFTER 4294967295":              nil,
		"UIDBEFORE 5":                      {3, 4},
		"UIDBEFORE 1":                      nil,
		"NOT UIDAFTER 4":                   {3, 4},
		"NOT UIDBEFORE 9":                  {9, 10},
		"FUZZY UIDAFTER 9":                 {10},
		"FUZZY UIDBEFORE 4":                {3},
		"OR UIDBEFORE 4 UIDAFTER 9":        {3, 10},
		"UIDAFTER 5 UIDBEFORE 8":           {6, 7},
		"FILTER late":                      {9, 10},
		"NOT FILTER late UIDBEFORE 5":      {3, 4},
		"FILTER early":                     {3, 4},
		"OR FILTER early NOT UIDBEFORE 10": {3, 4, 10},
	} {
		list, set := "", ""
		for i, uid := range want {
			list += fmt.Sprintf(" %d", uid)
			if i > 0 && want[i-1] == uid-1 {
				set = strings.TrimSuffix(set, fmt.Sprintf(":%d", uid-1)) + fmt.Sprintf(":%d", uid)
			} else {
				set += fmt.Sprintf(",%d", uid)
			}
		}
		limitWant(t, w, "UID SEARCH "+keys, "* SEARCH"+list, "T OK ")
		limitWant(t, w, "UID SORT (ARRIVAL) UTF-8 "+keys, "* SORT"+list, "T OK ")
		// How messages are threaded does not matter here, only which ones are.
		lines := w.cmd("T", "UID THREAD ORDEREDSUBJECT UTF-8 "+keys)
		var threaded []int
		for _, number := range regexp.MustCompile(`\d+`).FindAllString(lines[0], -1) {
			uid, _ := strconv.Atoi(number)
			threaded = append(threaded, uid)
		}
		slices.Sort(threaded)
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "* THREAD") || !slices.Equal(threaded, want) {
			t.Errorf("THREAD %s = %q, want UIDs %v", keys, lines, want)
		}
		for _, source := range []string{"", "IN (mailboxes INBOX) "} {
			response := `* ESEARCH (TAG "T" MAILBOX INBOX UIDVALIDITY 1) UID`
			if set != "" {
				response += " ALL " + set[1:]
			}
			lines := w.cmd("T", "ESEARCH "+source+keys)
			if len(want) == 0 && len(lines) == 1 && strings.HasPrefix(lines[0], "T OK ") {
				continue // RFC 7377 section 2.1 lets a mailbox without a match go unmentioned.
			}
			if len(lines) != 2 || lines[0] != response || !strings.HasPrefix(lines[1], "T OK ") {
				t.Errorf("ESEARCH %s%s = %q, want %q", source, keys, lines, response)
			}
		}
	}
	limitRun(t, w, "S BAD", "SEARCH UIDAFTER 0", "SEARCH UIDAFTER *", "SEARCH UIDBEFORE")
	if b.bounds != 0 {
		t.Errorf("%d UIDAFTER or UIDBEFORE keys reached the backend", b.bounds)
	}
}
