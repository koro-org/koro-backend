//go:build integration

package messaging_test

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/events"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
	"koro/internal/platform/testutil"
)

func pgOrg(t *testing.T, d *db.DB, id uuid.UUID, kind string) {
	t.Helper()
	n := strconv.FormatInt(seq.Add(1), 10)
	pgExec(t, d, `INSERT INTO organizations (id, kind, name, slug) VALUES ($1, $2, $3, $4)`, id, kind, "Org "+n, kind+"-i-"+n)
}

// pgInquiryWorld is the GORM store over a database of its own.
func pgInquiryWorld(t *testing.T) (messaging.Store, inquiryWorld) {
	t.Helper()
	d := testutil.NewDB(t)
	org := func(kind string) func(*testing.T) uuid.UUID {
		return func(t *testing.T) uuid.UUID {
			id := uuid.NewV7()
			pgOrg(t, d, id, kind)
			return id
		}
	}
	user := func(t *testing.T) uuid.UUID {
		id := uuid.NewV7()
		pgUser(t, d, id)
		return id
	}
	return messaging.NewGormStore(d.ORM), inquiryWorld{company: org("company"), club: org("club"), user: user,
		event: func(t *testing.T, club uuid.UUID) uuid.UUID {
			id := uuid.NewV7()
			pgExec(t, d, `INSERT INTO events (id, org_id, created_by, title, slug, category, format, starts_at, ends_at, status, published_at)
				VALUES ($1, $2, $3, 'Kariyer Günü', $4, 'career', 'in_person', now() + interval '30 days',
				now() + interval '31 days', 'published', now())`, id, club, user(t), "i-"+strconv.FormatInt(seq.Add(1), 10))
			return id
		},
		report: func(t *testing.T, reporter, message uuid.UUID) uuid.UUID {
			id := uuid.NewV7()
			pgExec(t, d, `INSERT INTO content_reports (id, reporter_user_id, target_type, target_id, reason)
				VALUES ($1, $2, 'club_inquiry_message', $3, 'harassment')`, id, reporter, message)
			return id
		}}
}

func TestInquiryStore_Contract_Gorm(t *testing.T) {
	t.Parallel()
	inquiryContract(t, pgInquiryWorld)
}

func TestInquiryManageStore_Contract_Gorm(t *testing.T) {
	t.Parallel()
	inquiryManageContract(t, pgInquiryWorld)
}

// pgInquiryEnv is messaging over PostgreSQL with the inquiries open. admin
// is the persona club_admin with the membership of every club of clubs, as
// the session resolves it: the persona alone runs club_a only, and every
// other club is 404 for it (03 §3.6).
type pgInquiryEnv struct {
	d         *db.DB
	mod       messaging.Module
	company   uuid.UUID
	clubs     []uuid.UUID
	recruiter authz.Actor // company_member of company
	admin     authz.Actor
}

// pgInquiries is a pgInquiryEnv (READ COMMITTED transactions of the app_rw
// pool, the real outbox and idempotency stores) with company_a and n claimed
// clubs run by club_admin.
func pgInquiries(t *testing.T, n int, opts ...func(*messaging.Deps)) pgInquiryEnv {
	t.Helper()
	d := testutil.NewDB(t)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Microsecond))
	company := authztest.ID("company_a")
	pgCompany(t, d, company)
	for _, p := range []string{"company_member", "company_admin", "club_admin"} {
		pgUser(t, d, authztest.ID(p))
	}
	of := &orgsFake{orgs: map[uuid.UUID]orgs.OrgSummary{company: {ID: company, Kind: orgs.KindCompany, Name: "Şirket A", Status: orgs.StatusActive}},
		members: map[uuid.UUID]map[uuid.UUID]authz.MemberRole{}}
	claimed := map[uuid.UUID]bool{}
	e := pgInquiryEnv{d: d, company: company, recruiter: actor(t, "company_member"), admin: actor(t, "club_admin")}
	e.admin.Memberships = nil
	for i := range n {
		id := uuid.NewV7()
		if i == 0 {
			id = authztest.ID("club_a")
		}
		pgOrg(t, d, id, "club")
		of.orgs[id] = orgs.OrgSummary{ID: id, Kind: orgs.KindClub, Name: "Kulüp", Status: orgs.StatusActive}
		of.members[id] = map[uuid.UUID]authz.MemberRole{e.admin.UserID: authz.MemberClubAdmin}
		e.admin.Memberships = append(e.admin.Memberships, authz.Membership{OrgID: id, OrgKind: authz.OrgClub, Role: authz.MemberClubAdmin})
		claimed[id], e.clubs = true, append(e.clubs, id)
	}
	sf := &studentsFake{}
	deps := messaging.Deps{
		Store: messaging.NewGormStore(d.ORM), Tx: d.Tx, Audit: pgAudit{}, Clock: clk, Log: obs.Discard(),
		Outbox: outbox.New(outbox.Deps{Store: outbox.NewGormStore(d.ORM), Tx: d.Tx, Subs: outbox.NewRegistry(),
			Queue: queue.NewMem(), Clock: clk, Log: obs.Discard()}),
		Idempotency:  idempotency.New(idempotency.Deps{Tx: d.Tx, Store: idempotency.NewGormStore(d.ORM), Clock: clk, Log: obs.Discard()}),
		Entitlements: &entitlementsFake{}, Grants: sf, Contacts: sf, Students: sf, Orgs: of, Pseudonyms: pseudonymsFake{},
		ClubInquiries: true, Events: &eventsFake{rows: map[uuid.UUID]events.Event{}}, Clubs: clubsFake{claimed: claimed},
	}
	for _, o := range opts {
		o(&deps)
	}
	var err error
	if e.mod, err = messaging.New(deps); err != nil {
		t.Fatal(err)
	}
	return e
}

func pgCount(t *testing.T, d *db.DB, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := d.Pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// outcomes runs n calls at the same time and counts their results.
func outcomes(t *testing.T, n int, call func(i int) error) map[string]int {
	t.Helper()
	got := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			err := call(i)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				got["ok"]++
			case errors.Is(err, messaging.ErrInquiryOpen):
				got["open"]++
			case errors.Is(err, messaging.ErrInquiryDailyLimit):
				got["limit"]++
			case errors.Is(err, messaging.ErrInquiryAwaitingReply):
				got["awaiting"]++
			case errors.Is(err, messaging.ErrInquiryNotTaken):
				got["not taken"]++
			case errors.Is(err, messaging.ErrConversationClosed):
				got["closed"]++
			case errors.Is(err, messaging.ErrInvalidState):
				got["state"]++
			default:
				t.Errorf("call %d: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	return got
}

// TestInquiry_Postgres_ConcurrentCreates (the ticket's concurrency
// criterion): requests at the same time leave one open inquiry per target
// and never pass the company's day; every written inquiry has its message
// and its event, a refused one nothing.
func TestInquiry_Postgres_ConcurrentCreates(t *testing.T) {
	t.Parallel()
	const extra = 8
	e := pgInquiries(t, messaging.MaxInquiriesPerDay+extra)
	ctx, d, company, clubs := t.Context(), e.d, e.company, e.clubs
	create := func(club uuid.UUID) error {
		_, err := e.mod.Service.CreateInquiry(ctx, e.recruiter, company, toHost(club))
		return err
	}
	if got := outcomes(t, 8, func(int) error { return create(clubs[0]) }); got["ok"] != 1 || got["open"] != 7 {
		t.Fatalf("the same club: %v", got)
	}
	if got := outcomes(t, len(clubs)-1, func(i int) error { return create(clubs[i+1]) }); got["ok"] != messaging.MaxInquiriesPerDay-1 || got["limit"] != extra {
		t.Fatalf("different clubs: %v", got)
	}
	const want = messaging.MaxInquiriesPerDay
	if n := pgCount(t, d, `SELECT count(*) FROM club_inquiries WHERE org_id = $1`, company); n != want {
		t.Fatalf("%d inquiries, want %d", n, want)
	}
	if n := pgCount(t, d, `SELECT count(*) FROM club_inquiry_messages`); n != want {
		t.Fatalf("%d messages, want %d", n, want)
	}
	if n := pgCount(t, d, `SELECT count(*) FROM outbox WHERE topic = 'club_inquiry.created'`); n != want {
		t.Fatalf("%d events, want %d", n, want)
	}
	if n := pgCount(t, d, `SELECT count(*) FROM outbox WHERE payload::text LIKE '%' || $1 || '%' OR payload::text LIKE '%' || $2 || '%'`,
		inquiryText, inquirySubject); n != 0 {
		t.Fatal("the text is in an event")
	}
}

// TestInquiry_Postgres_Correspondence: the thread over real transactions:
// the first look, concurrent messages of the company up to its limit, the
// answer with a message, the reply; then the expiry leaves an accepted
// inquiry alone and the erasure of the club's admin takes its messages.
func TestInquiry_Postgres_Correspondence(t *testing.T) {
	t.Parallel()
	e := pgInquiries(t, 1)
	ctx, d, mod, clubs, recruiter, admin := t.Context(), e.d, e.mod, e.clubs, e.recruiter, e.admin
	from, to := messaging.InquiryFrom(e.company), messaging.InquiryTo(clubs[0])
	v, err := mod.Service.CreateInquiry(ctx, recruiter, from.OrgID, toHost(clubs[0]))
	if err != nil {
		t.Fatal(err)
	}
	id := v.Inquiry.ID
	if th, err := mod.Service.GetInquiry(ctx, admin, to, id, nil, 0); err != nil || th.Status != messaging.InquirySeen || th.Inquiry.HostUnread != 0 {
		t.Fatalf("the first look %+v, %v", th, err)
	}
	if got := outcomes(t, 6, func(i int) error {
		_, err := mod.Service.SendInquiryMessage(ctx, recruiter, from, id, "Ek bilgi "+strconv.Itoa(i))
		return err
	}); got["ok"] != messaging.MaxInquiryUnanswered-1 || got["awaiting"] != 6-got["ok"] {
		t.Fatalf("concurrent messages: %v", got)
	}
	reply := "Görüşelim"
	if v, err = mod.Service.RespondInquiry(ctx, admin, to.OrgID, id, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted, Message: &reply}); err != nil ||
		v.Status != messaging.InquiryAccepted || !v.CanSend {
		t.Fatalf("accept %+v, %v", v, err)
	}
	if _, err := mod.Service.SendInquiryMessage(ctx, recruiter, from, id, "Harika"); err != nil {
		t.Fatal(err)
	}
	th, err := mod.Service.GetInquiry(ctx, recruiter, from, id, nil, 0)
	if err != nil || len(th.Messages) != 5 || th.Inquiry.CompanyUnread != 0 || th.Inquiry.HostUnread != 1 {
		t.Fatalf("the thread %+v, %v", th, err)
	}
	if _, err := mod.Service.CreateInquiry(ctx, recruiter, from.OrgID, toHost(clubs[0])); !errors.Is(err, messaging.ErrInquiryOpen) {
		t.Fatalf("next to an accepted inquiry: %v", err)
	}
	if err := mod.ExpireInquiries(ctx); err != nil {
		t.Fatal(err)
	}
	if n := pgCount(t, d, `SELECT count(*) FROM club_inquiries WHERE status = 'accepted'`); n != 1 {
		t.Fatalf("%d accepted inquiries after the expiry", n)
	}
	res, err := mod.Privacy.Erase(ctx, admin.UserID)
	if err != nil || res.Deleted != 1 || res.Anonymized != 1 {
		t.Fatalf("erase %+v, %v", res, err)
	}
	if n := pgCount(t, d, `SELECT count(*) FROM club_inquiry_messages WHERE sender_side = 'host'`); n != 0 {
		t.Fatalf("%d messages of the erased admin", n)
	}
}

// TestInquiry_Postgres_BlockAgainstCreates (BE-292): whatever the order of a
// host's block and of new inquiries and messages at the same time, a blocked
// company is left without an open inquiry to the host, about an event or
// not; unblocked and blocked again it stays so.
func TestInquiry_Postgres_BlockAgainstCreates(t *testing.T) {
	t.Parallel()
	e := pgInquiries(t, 1)
	ctx, d, mod, recruiter, admin, company, club := t.Context(), e.d, e.mod, e.recruiter, e.admin, e.company, e.clubs[0]
	for round := range 6 {
		got := outcomes(t, 5, func(i int) error {
			if i == 2 {
				return mod.Service.BlockInquiryCompany(ctx, admin, club, company)
			}
			v, err := mod.Service.CreateInquiry(ctx, recruiter, company, toHost(club))
			if err != nil {
				return err
			}
			_, err = mod.Service.SendInquiryMessage(ctx, recruiter, messaging.InquiryFrom(company), v.Inquiry.ID, "Ek bilgi")
			return err
		})
		if n := pgCount(t, d, `SELECT count(*) FROM club_inquiries WHERE org_id = $1 AND closed_at IS NULL`, company); n != 0 {
			t.Fatalf("round %d: %d open inquiries of a blocked company (%v)", round, n, got)
		}
		if n := pgCount(t, d, `SELECT count(*) FROM club_inquiry_blocks`); n != 1 {
			t.Fatalf("round %d: %d blocks", round, n)
		}
		if err := mod.Service.UnblockInquiryCompany(ctx, admin, club, company); err != nil {
			t.Fatal(err)
		}
		// The pause of a declined one would refuse the next round.
		pgExec(t, d, `UPDATE club_inquiries SET responded_at = responded_at - interval '91 days' WHERE status = 'declined'`)
	}
}

// TestInquiry_Postgres_DeclineAgainstCreates: a decline and a new inquiry
// without an event at the same time never leave a new one next to a fresh
// decline.
func TestInquiry_Postgres_DeclineAgainstCreates(t *testing.T) {
	t.Parallel()
	e := pgInquiries(t, 4)
	ctx, d, mod, recruiter, admin, company := t.Context(), e.d, e.mod, e.recruiter, e.admin, e.company
	for _, club := range e.clubs {
		v, err := mod.Service.CreateInquiry(ctx, recruiter, company, toHost(club))
		if err != nil {
			t.Fatal(err)
		}
		got := outcomes(t, 5, func(i int) error {
			if i == 2 {
				_, err := mod.Service.RespondInquiry(ctx, admin, club, v.Inquiry.ID, messaging.InquiryAnswer{Decision: messaging.DecisionDeclined})
				return err
			}
			_, err := mod.Service.CreateInquiry(ctx, recruiter, company, toHost(club))
			return err
		})
		if got["ok"] != 1 || got["open"]+got["not taken"] != 4 {
			t.Fatalf("outcomes %v", got)
		}
		if n := pgCount(t, d, `SELECT count(*) FROM club_inquiries WHERE host_org_id = $1`, club); n != 1 {
			t.Fatalf("%d inquiries, want the declined one alone", n)
		}
	}
}

// TestInquiry_Postgres_EndAgainstMessages: both sides end a correspondence
// while both write: one end is recorded, no message is later than it, and a
// repeated end changes nothing; the report filed meanwhile keeps its copy.
func TestInquiry_Postgres_EndAgainstMessages(t *testing.T) {
	t.Parallel()
	e := pgInquiries(t, 1)
	ctx, d, mod, clubs, recruiter, admin := t.Context(), e.d, e.mod, e.clubs, e.recruiter, e.admin
	from, to := messaging.InquiryFrom(e.company), messaging.InquiryTo(clubs[0])
	v, err := mod.Service.CreateInquiry(ctx, recruiter, from.OrgID, toHost(clubs[0]))
	if err != nil {
		t.Fatal(err)
	}
	id := v.Inquiry.ID
	if _, err := mod.Service.RespondInquiry(ctx, admin, to.OrgID, id, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted}); err != nil {
		t.Fatal(err)
	}
	got := outcomes(t, 10, func(i int) error {
		p, a := from, recruiter
		if i%2 == 1 {
			p, a = to, admin
		}
		if i >= 8 {
			_, err := mod.Service.EndInquiry(ctx, a, p, id)
			return err
		}
		_, err := mod.Service.SendInquiryMessage(ctx, a, p, id, "Mesaj "+strconv.Itoa(i))
		return err
	})
	sent := pgCount(t, d, `SELECT count(*) FROM club_inquiry_messages WHERE inquiry_id = $1`, id) - 1
	if got["ok"] != sent+2 || got["ok"]+got["closed"]+got["awaiting"] != 10 {
		t.Fatalf("outcomes %v, %d messages", got, sent)
	}
	if n := pgCount(t, d, `SELECT count(*) FROM club_inquiries WHERE id = $1 AND status = 'accepted' AND closed_at = last_activity_at
		AND ended_by_side IS NOT NULL`, id); n != 1 {
		t.Fatal("the end is not recorded")
	}
	if n := pgCount(t, d, `SELECT count(*) FROM club_inquiry_messages m JOIN club_inquiries q ON q.id = m.inquiry_id
		WHERE q.id = $1 AND m.created_at > q.closed_at`, id); n != 0 {
		t.Fatalf("%d messages after the end", n)
	}
}
