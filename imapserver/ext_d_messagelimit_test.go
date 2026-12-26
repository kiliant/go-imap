package imapserver

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/kiliant/go-imap"
)

// TestSearchScopeCoversEveryMatch compares searchScope with a brute-force
// evaluation. A message outside the scope must not match, whatever the keys
// that are not UID sets decide, and an exact scope must be the result itself.
func TestSearchScopeCoversEveryMatch(t *testing.T) {
	random := rand.New(rand.NewPCG(9738, 1))
	// seen stands for every key whose answer only the backend knows.
	seen := map[imap.UID]bool{}
	var matches func(imap.SearchCriteria, imap.UID) bool
	matches = func(criteria imap.SearchCriteria, uid imap.UID) bool {
		switch criteria := criteria.(type) {
		case imap.SearchUID:
			return criteria.Set.Contains(uid)
		case imap.SearchAnd:
			return !slices.ContainsFunc(criteria, func(child imap.SearchCriteria) bool { return !matches(child, uid) })
		case imap.SearchOr:
			return matches(criteria.Left, uid) || matches(criteria.Right, uid)
		case imap.SearchNot:
			return !matches(criteria.Criteria, uid)
		case imap.SearchFuzzy:
			return matches(criteria.Criteria, uid)
		}
		return criteria == imap.SearchCriteria(imap.SearchAll) || seen[uid]
	}
	var tree func(depth int) imap.SearchCriteria
	tree = func(depth int) imap.SearchCriteria {
		kind := random.IntN(8)
		if depth == 0 {
			kind = random.IntN(4)
		}
		switch kind {
		case 0:
			return imap.SearchAll
		case 1:
			return imap.SearchSeen
		case 2, 3:
			start, stop := imap.UID(1+random.IntN(500)), imap.UID(1+random.IntN(500))
			return imap.SearchUID{Set: imap.UIDSet{{Start: start, Stop: stop}, {Start: start/2 + 1, Stop: start/2 + 4}}}
		case 4:
			return imap.SearchAnd{tree(depth - 1), tree(depth - 1), tree(depth - 1)}[:random.IntN(4)]
		case 5:
			return imap.SearchOr{Left: tree(depth - 1), Right: tree(depth - 1)}
		case 6:
			return imap.SearchFuzzy{Criteria: tree(depth - 1)}
		default:
			return imap.SearchNot{Criteria: tree(depth - 1)}
		}
	}
	for range 5000 {
		var uids []imap.UID
		clear(seen)
		for uid := imap.UID(2); uid < 400; uid += imap.UID(1 + random.IntN(12)) {
			uids = append(uids, uid)
			seen[uid] = random.IntN(2) == 0
		}
		uids = uids[:random.IntN(len(uids)+1)]
		criteria := tree(4)
		scope, exact := searchScope(criteria, uids)
		var positions []int
		for i, uid := range uids {
			in := scope.words[i/64]&(1<<(i%64)) != 0
			if in {
				positions = append(positions, i)
			}
			if match := matches(criteria, uid); match && !in || exact && match != in {
				t.Fatalf("UID %d: match %t, in scope %t, exact %t for %#v", uid, match, in, exact, criteria)
			}
		}
		for n := 1; n <= len(positions)+1; n++ {
			want := -1
			if n <= len(positions) {
				want = positions[len(positions)-n]
			}
			if got := scope.nthFromEnd(n); got != want {
				t.Fatalf("nthFromEnd(%d) = %d, want %d", n, got, want)
			}
			if want >= 0 && scope.anyBefore(want) != (n < len(positions)) {
				t.Fatalf("anyBefore(%d) = %t with %d of %d", want, scope.anyBefore(want), n, len(positions))
			}
		}
	}
}

func TestResolveUIDBound(t *testing.T) {
	const highest = ^imap.UID(0)
	for _, test := range []struct {
		key  imap.SearchUIDBoundKey
		uid  imap.UID
		want string // empty for a key that matches nothing
	}{
		{imap.SearchUIDBoundKeyAfter, 7, "8:4294967295"},
		{imap.SearchUIDBoundKeyAfter, highest - 1, "4294967295"},
		{imap.SearchUIDBoundKeyAfter, highest, ""},
		{imap.SearchUIDBoundKeyBefore, 7, "1:6"},
		{imap.SearchUIDBoundKeyBefore, 2, "1"},
		// RFC 9738 section 3.2: the empty set.
		{imap.SearchUIDBoundKeyBefore, 1, ""},
	} {
		got := newSearchQuery(imap.SearchFuzzy{Criteria: imap.SearchUIDBound{Key: test.key, UID: test.uid}}, []imap.UID{3, 9}, nil).
			Criteria().(imap.SearchFuzzy).Criteria
		if test.want == "" {
			if not, ok := got.(imap.SearchNot); !ok || not.Criteria != imap.SearchAll {
				t.Errorf("%s %d = %#v, want NOT ALL", test.key, test.uid, got)
			}
			continue
		}
		if set, ok := got.(imap.SearchUID); !ok || set.Set.String() != test.want {
			t.Errorf("%s %d = %#v, want UID %s", test.key, test.uid, got, test.want)
		}
	}
}

// TestEveryUIDBoundKeyIsRewritten catches a key that has a gate but no case in
// resolveUIDBound. Such a key would be accepted and match nothing.
func TestEveryUIDBoundKeyIsRewritten(t *testing.T) {
	for key := range searchUIDBoundGates {
		if _, ok := resolveUIDBound(imap.SearchUIDBound{Key: key, UID: 7}).(imap.SearchUID); !ok {
			t.Errorf("%s has no rewrite in resolveUIDBound", key)
		}
	}
}

func TestNewSearchQueryResolvesUIDBounds(t *testing.T) {
	for _, uid := range []imap.UID{0, 7} {
		query, err := NewSearchQuery(imap.SearchUIDBound{Key: imap.SearchUIDBoundKeyAfter, UID: uid}, nil)
		if (err == nil) != (uid != 0) {
			t.Errorf("NewSearchQuery(UIDAFTER %d) = %v, %v", uid, query, err)
		}
	}
	if _, err := NewSearchQuery(imap.SearchUIDBound{Key: "FUTURE", UID: 1}, nil); err == nil {
		t.Error("NewSearchQuery accepted an unknown single-UID key")
	}
}
