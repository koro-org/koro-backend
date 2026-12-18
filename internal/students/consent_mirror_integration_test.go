//go:build integration

package students_test

import (
	"errors"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/outbox"
	"koro/internal/students"
)

// TestConsentWithdrawn_Postgres (BE-246): over PostgreSQL and the real
// consent module a discovery_profile withdrawal of recordMyConsent turns
// the settings row off through consent.recorded; given again, a
// redelivered withdrawal leaves it on; after the erasure of the student
// the late event inserts no settings row (the account row still exists, so
// no foreign key would stop it).
func TestConsentWithdrawn_Postgres(t *testing.T) {
	t.Parallel()
	e := newPgEnv(t)
	e.subs = outbox.NewRegistry() // the PostgreSQL module's consumers, not the fakes'
	e.mod.Subscribe(e.subs)
	if err := e.subs.Err(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	a := e.pgStudent(t)
	gs := students.NewGormStore(e.d.ORM)
	turnOn := func() {
		t.Helper()
		if _, err := e.svc.UpdateMyPrivacy(ctx, a, students.PrivacyPatch{Discoverable: ptr(true), Channel: consent.ChannelWeb,
			DiscoveryConsent: &students.ConsentProof{NoticeVersionID: e.notice.ID, TextSHA256: e.notice.BodySHA256}}); err != nil {
			t.Fatal(err)
		}
	}
	turnOn()
	if _, err := e.consent.RecordMine(ctx, authz.Actor{Kind: authz.KindUser, UserID: a.UserID, StudentStatus: authz.StudentLapsed},
		consent.MyConsent{Purpose: consent.PurposeDiscoveryProfile, Action: consent.Withdrawn, Channel: consent.ChannelWeb}); err != nil {
		t.Fatal(err)
	}
	if p, err := gs.GetPrivacy(ctx, a.UserID); err != nil || !p.Discoverable {
		t.Fatalf("before the event: %+v, %v (the consent module does not write the setting)", p, err)
	}
	ev, at := withdrawal(a, consent.PurposeDiscoveryProfile), t0
	e.deliverAt(t, ev, at)
	if p, err := gs.GetPrivacy(ctx, a.UserID); err != nil || p.Discoverable {
		t.Fatalf("after the event: %+v, %v", p, err)
	}
	turnOn()
	e.deliverAt(t, ev, at)
	if p, err := gs.GetPrivacy(ctx, a.UserID); err != nil || !p.Discoverable {
		t.Fatalf("a redelivered withdrawal turned the new consent's setting off: %+v, %v", p, err)
	}

	if _, err := e.mod.Privacy.Erase(ctx, a.UserID); err != nil {
		t.Fatal(err)
	}
	for _, purpose := range []consent.Purpose{consent.PurposeDiscoveryProfile, consent.PurposeContactInfoShare} {
		e.deliverAt(t, withdrawal(a, purpose), at.Add(time.Second))
	}
	if p, err := gs.GetPrivacy(ctx, a.UserID); !errors.Is(err, students.ErrNotFound) {
		t.Fatalf("settings row after the erasure = %+v, %v; want none", p, err)
	}
}
