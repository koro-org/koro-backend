//go:build integration

package messaging_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/messaging"
	"koro/internal/platform/db"
)

// heldAudit is the audit writer of transactions whose order a test decides.
// The record of an inquiry's write is the last statement of its transaction:
// the first record of the action in hold says so on held and waits for
// release, whose nil commits the transaction and whose error rolls it back.
type heldAudit struct {
	hold    chan authz.Action // of one: the action to hold next
	held    chan struct{}
	release chan error
}

func newHeldAudit() heldAudit {
	return heldAudit{hold: make(chan authz.Action, 1), held: make(chan struct{}), release: make(chan error)}
}

func (h heldAudit) Log(ctx context.Context, ev audit.Event) error {
	if err := (pgAudit{}).Log(ctx, ev); err != nil {
		return err
	}
	select {
	case act := <-h.hold:
		if string(act) != ev.Action {
			h.hold <- act
			return nil
		}
	default:
		return nil
	}
	select {
	case h.held <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-h.release:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pgWaitsForLock returns once a statement of d's database waits for a lock;
// done is the result of the second write of the case name, which should.
func pgWaitsForLock(t *testing.T, d *db.DB, name string, done <-chan error) {
	t.Helper()
	tick, limit := time.NewTicker(10*time.Millisecond), time.NewTimer(30*time.Second)
	defer tick.Stop()
	defer limit.Stop()
	for pgCount(t, d, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'`) == 0 {
		select {
		case err := <-done:
			t.Fatalf("%s: the second write ended (%v) without waiting for the first", name, err)
		case <-limit.C:
			t.Fatalf("%s: the second write neither waited nor ended", name)
		case <-tick.C:
		}
	}
}

// TestInquiry_Postgres_WriteOrder (BE-292): two writes of one inquiry, or of
// one company and host, in a fixed order. The first has written everything
// and not committed; the second waits for it and then decides on what the
// first left, whether it committed or rolled back: it neither misses an
// inquiry that is there (404 for a host that answers) nor passes over a
// decline, a block or a message it could not see yet. The other Postgres
// tests of the inquiries leave the order to chance.
func TestInquiry_Postgres_WriteOrder(t *testing.T) {
	t.Parallel()
	errRollback := errors.New("rolled back by the test")
	aud := newHeldAudit()
	type write struct {
		act authz.Action
		run func(ctx context.Context, club, id uuid.UUID) error
	}
	var e pgInquiryEnv
	respond := func(d messaging.Decision) write {
		return write{authz.MessagingClubInquiryRespond, func(ctx context.Context, club, id uuid.UUID) error {
			_, err := e.mod.Service.RespondInquiry(ctx, e.admin, club, id, messaging.InquiryAnswer{Decision: d})
			return err
		}}
	}
	decline, accept := respond(messaging.DecisionDeclined), respond(messaging.DecisionAccepted)
	create := write{authz.MessagingClubInquiryCreate, func(ctx context.Context, club, _ uuid.UUID) error {
		_, err := e.mod.Service.CreateInquiry(ctx, e.recruiter, e.company, toHost(club))
		return err
	}}
	// refused is the transaction of a create that finds the open inquiry: it
	// holds the inquiry's lock and writes nothing.
	refused := write{authz.MessagingClubInquiryCreate, func(ctx context.Context, club, _ uuid.UUID) error {
		return e.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			if _, err := messaging.NewGormStore(e.d.ORM).LockOpenInquiry(ctx, messaging.InquiryTarget{OrgID: e.company, HostOrgID: club}); err != nil {
				return err
			}
			return aud.Log(ctx, audit.Event{Action: string(authz.MessagingClubInquiryCreate)})
		})
	}}
	say := write{authz.MessagingClubInquiryMessageSend, func(ctx context.Context, _, id uuid.UUID) error {
		_, err := e.mod.Service.SendInquiryMessage(ctx, e.recruiter, messaging.InquiryFrom(e.company), id, "Ek bilgi")
		return err
	}}
	open := write{authz.MessagingClubInquiryRead, func(ctx context.Context, club, id uuid.UUID) error {
		_, err := e.mod.Service.GetInquiry(ctx, e.admin, messaging.InquiryTo(club), id, nil, 0)
		return err
	}}
	withdraw := write{authz.MessagingClubInquiryWithdraw, func(ctx context.Context, _, id uuid.UUID) error {
		_, err := e.mod.Service.WithdrawInquiry(ctx, e.recruiter, e.company, id)
		return err
	}}
	end := write{authz.MessagingClubInquiryEnd, func(ctx context.Context, _, id uuid.UUID) error {
		_, err := e.mod.Service.EndInquiry(ctx, e.recruiter, messaging.InquiryFrom(e.company), id)
		return err
	}}
	block := write{authz.MessagingClubInquiryBlockManage, func(ctx context.Context, club, _ uuid.UUID) error {
		return e.mod.Service.BlockInquiryCompany(ctx, e.admin, club, e.company)
	}}
	const none, sent, accepted = messaging.InquiryStatus(""), messaging.InquirySent, messaging.InquiryAccepted
	cases := []struct {
		name          string
		from          messaging.InquiryStatus // the inquiry before both
		first, second write
		rollback      bool  // the first one's end
		want          error // the second one's result
		// left is every inquiry of the club after both: status, open or
		// closed, the host's unread messages.
		left string
	}{
		{"a decline after a refused new inquiry", sent, refused, decline, true, nil, "declined closed 0"},
		{"a decline after a message", sent, say, decline, false, nil, "declined closed 0"},
		{"a decline after the first look", sent, open, decline, false, nil, "declined closed 0"},
		{"a decline after a withdrawal", sent, withdraw, decline, false, messaging.ErrInvalidState, "withdrawn closed 1"},
		{"an acceptance after a block", sent, block, accept, false, messaging.ErrInvalidState, "declined closed 0"},
		{"a new inquiry after a decline", sent, decline, create, false, messaging.ErrInquiryNotTaken, "declined closed 0"},
		{"a new inquiry after a decline that failed", sent, decline, create, true, messaging.ErrInquiryOpen, "sent open 1"},
		{"a new inquiry after an end", accepted, end, create, false, nil, "accepted closed 0, sent open 1"},
		{"a new inquiry after a block", sent, block, create, false, messaging.ErrInquiryNotTaken, "declined closed 0"},
		{"a block after a new inquiry", none, create, block, false, nil, "declined closed 0"},
		{"a message after a message", sent, say, say, false, nil, "sent open 3"},
		{"a message after a decline", sent, decline, say, false, messaging.ErrConversationClosed, "declined closed 0"},
		{"a message after an end", accepted, end, say, false, messaging.ErrConversationClosed, "accepted closed 0"},
		{"an end after a message", accepted, say, end, false, nil, "accepted closed 1"},
	}
	e = pgInquiries(t, len(cases), func(d *messaging.Deps) { d.Audit = aud })
	for i, c := range cases {
		ctx, club, id := t.Context(), e.clubs[i], uuid.Nil()
		if c.from != none {
			v, err := e.mod.Service.CreateInquiry(ctx, e.recruiter, e.company, toHost(club))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			id = v.Inquiry.ID
		}
		if c.from == accepted {
			if err := accept.run(ctx, club, id); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		firstDone, secondDone := make(chan error, 1), make(chan error, 1)
		aud.hold <- c.first.act
		go func() { firstDone <- c.first.run(ctx, club, id) }()
		select {
		case <-aud.held:
		case err := <-firstDone:
			t.Fatalf("%s: the first write ended before its record: %v", c.name, err)
		}
		go func() { secondDone <- c.second.run(ctx, club, id) }()
		pgWaitsForLock(t, e.d, c.name, secondDone)
		var result error
		if c.rollback {
			result = errRollback
		}
		aud.release <- result
		if err := <-firstDone; !errors.Is(err, result) {
			t.Fatalf("%s: the first write: %v, want %v", c.name, err, result)
		}
		if err := <-secondDone; !errors.Is(err, c.want) {
			t.Errorf("%s: the second write: %v, want %v", c.name, err, c.want)
		}
		var left string
		if err := e.d.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(concat_ws(' ', status,
			CASE WHEN closed_at IS NULL THEN 'open' ELSE 'closed' END, host_unread), ', ' ORDER BY id), '')
			FROM club_inquiries WHERE host_org_id = $1`, club).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != c.left {
			t.Errorf("%s: left %q, want %q", c.name, left, c.left)
		}
	}
}
