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

func TestInquiryStore_Contract_Gorm(t *testing.T) {
	t.Parallel()
	inquiryContract(t, func(t *testing.T) (messaging.Store, inquiryWorld) {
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
			}}
	})
}

// pgInquiries is messaging over PostgreSQL (READ COMMITTED transactions of
// the app_rw pool, the real outbox and idempotency stores) with the
// inquiries open: company_a and n claimed clubs run by club_admin.
func pgInquiries(t *testing.T, n int) (*db.DB, messaging.Module, []uuid.UUID) {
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
	var clubs []uuid.UUID
	for i := range n {
		id := uuid.NewV7()
		if i == 0 {
			id = authztest.ID("club_a")
		}
		pgOrg(t, d, id, "club")
		of.orgs[id] = orgs.OrgSummary{ID: id, Kind: orgs.KindClub, Name: "Kulüp", Status: orgs.StatusActive}
		of.members[id] = map[uuid.UUID]authz.MemberRole{authztest.ID("club_admin"): authz.MemberClubAdmin}
		claimed[id], clubs = true, append(clubs, id)
	}
	sf := &studentsFake{}
	mod, err := messaging.New(messaging.Deps{
		Store: messaging.NewGormStore(d.ORM), Tx: d.Tx, Audit: pgAudit{}, Clock: clk, Log: obs.Discard(),
		Outbox: outbox.New(outbox.Deps{Store: outbox.NewGormStore(d.ORM), Tx: d.Tx, Subs: outbox.NewRegistry(),
			Queue: queue.NewMem(), Clock: clk, Log: obs.Discard()}),
		Idempotency:  idempotency.New(idempotency.Deps{Tx: d.Tx, Store: idempotency.NewGormStore(d.ORM), Clock: clk, Log: obs.Discard()}),
		Entitlements: &entitlementsFake{}, Grants: sf, Contacts: sf, Students: sf, Orgs: of, Pseudonyms: pseudonymsFake{},
		ClubInquiries: true, Events: &eventsFake{rows: map[uuid.UUID]events.Event{}}, Clubs: clubsFake{claimed: claimed},
	})
	if err != nil {
		t.Fatal(err)
	}
	return d, mod, clubs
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
	d, mod, clubs := pgInquiries(t, messaging.MaxInquiriesPerDay+extra)
	ctx, a := t.Context(), actor(t, "company_member")
	company := authztest.ID("company_a")
	create := func(club uuid.UUID) error {
		_, err := mod.Service.CreateInquiry(ctx, a, company, toHost(club))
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
	d, mod, clubs := pgInquiries(t, 1)
	ctx, recruiter, admin := t.Context(), actor(t, "company_member"), actor(t, "club_admin")
	from, to := messaging.InquiryFrom(authztest.ID("company_a")), messaging.InquiryTo(clubs[0])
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
