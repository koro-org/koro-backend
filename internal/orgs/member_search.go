package orgs

import (
	"context"
	"strings"
	"unicode/utf8"
	"uuid"

	"koro/internal/identity"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// The name search of an org's members (queryOrgMembers, BE-285). Names
// belong to identity, so the search reads the org's memberships in the
// list's own order and keeps those whose account's name holds every word
// of the query: the words never leave this process (no SQL parameter, no
// log, no audit record) and the matches are exactly what the list would
// show (an erased account has no name and matches nothing).
const (
	// minNameQuery and maxNameQuery bound the query in characters (the
	// admin user search's bounds, identity.adminQueryUsers).
	minNameQuery = 2
	maxNameQuery = 100
	// memberSearchScan is the most memberships one request inspects: a
	// sparse match answers a short page with a cursor after the last
	// inspected row (queryCompanyGrantedStudents' pattern).
	memberSearchScan = 1000
	// memberSearchBatch is how many memberships one store read returns.
	memberSearchBatch = 100
)

// nameWords returns the folded words of a name query (textx.FoldTR): text
// of 2-100 characters whose words hold at least 2 characters together
// (422 body.q otherwise).
func nameWords(raw string) ([]string, error) {
	q, err := textx.NormalizeText(raw)
	words := strings.Fields(textx.FoldTR(q))
	if err != nil || utf8.RuneCountInString(q) > maxNameQuery ||
		utf8.RuneCountInString(strings.Join(words, "")) < minNameQuery {
		return nil, problem.Field("body.q", "must be 2-100 characters of a name")
	}
	return words, nil
}

// nameHolds reports whether the name the member list shows for u (none for
// an erased account, ok=false: no account) holds every word.
func nameHolds(u identity.UserSummary, ok bool, words []string) bool {
	if !ok || u.Status == identity.StatusErased {
		return false
	}
	name := textx.FoldTR(u.FirstName + " " + u.LastName)
	for _, w := range words {
		if !strings.Contains(name, w) {
			return false
		}
	}
	return true
}

// searchMembers reads the memberships of orgID matching f, in f.Sort order
// after after, and returns up to limit of them whose name holds every word,
// the accounts of those, and the position the next page starts from: after
// the last match when another one follows, after the last inspected row
// when memberSearchScan rows were read, nil at the end.
func (s *service) searchMembers(ctx context.Context, orgID uuid.UUID, f MemberFilter, after *MemberAfter, limit int,
	words []string) ([]Membership, map[uuid.UUID]identity.UserSummary, *MemberAfter, error) {
	hits := make([]Membership, 0, limit)
	users := map[uuid.UUID]identity.UserSummary{}
	pos, scanned := after, 0
	for scanned < memberSearchScan {
		n := min(memberSearchBatch, memberSearchScan-scanned)
		rows, err := s.members().ListMembers(ctx, orgID, f, pos, n)
		if err != nil {
			return nil, nil, nil, err
		}
		accounts, err := s.memberUsers(ctx, rows)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, m := range rows {
			scanned++
			pos = &MemberAfter{Since: m.since(), ID: m.ID}
			u, ok := accounts[m.UserID]
			if !nameHolds(u, ok, words) {
				continue
			}
			if len(hits) == limit {
				last := hits[limit-1]
				return hits, users, &MemberAfter{Since: last.since(), ID: last.ID}, nil
			}
			hits = append(hits, m)
			users[m.UserID] = u
		}
		if len(rows) < n {
			return hits, users, nil, nil
		}
	}
	return hits, users, pos, nil
}
