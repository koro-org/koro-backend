package students_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/domainevent"
	"koro/internal/students"
)

const auditReconcile = "students.privacy.reconcile"

// withdrawal is the consent.recorded event of s withdrawing purpose.
func withdrawal(s authz.Actor, purpose consent.Purpose) domainevent.ConsentRecorded {
	return domainevent.ConsentRecorded{ConsentID: uuid.NewV7(), UserID: s.UserID, Purpose: string(purpose),
		Action: string(consent.Withdrawn)}
}

// ledger records action on purpose in the consent ledger alone, as
// recordMyConsent does: the privacy setting does not move with it.
func (e *env) ledger(t *testing.T, s authz.Actor, purpose consent.Purpose, action consent.Action) {
	t.Helper()
	in := consent.RecordInput{UserID: s.UserID, Purpose: purpose, Action: action, Channel: consent.ChannelWeb}
	if action == consent.Granted {
		p := proof()
		in.NoticeVersionID, in.TextSHA256 = &p.NoticeVersionID, p.TextSHA256
	}
	if _, err := e.consent.Record(t.Context(), in); err != nil {
		t.Fatal(err)
	}
}

// mirrored turns both mirrored settings of s on.
func (e *env) mirrored(t *testing.T, s authz.Actor) {
	t.Helper()
	if _, err := e.svc.UpdateMyPrivacy(t.Context(), s, students.PrivacyPatch{Discoverable: ptr(true), DiscoveryConsent: proof(),
		ShowContactOnGrant: ptr(true), ContactConsent: proof(), ShowClubsOnGrant: ptr(true)}); err != nil {
		t.Fatal(err)
	}
}

// wantFlags fails unless the stored settings of s are as given; the
// settings that mirror no consent never change.
func (e *env) wantFlags(t *testing.T, step string, s authz.Actor, discoverable, contact bool) {
	t.Helper()
	p, err := e.store.GetPrivacy(t.Context(), s.UserID)
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
	if p.Discoverable != discoverable || p.ShowContactOnGrant != contact || !p.ShowClubsOnGrant {
		t.Fatalf("%s: settings %+v, want discoverable %v, contact %v, clubs on", step, p, discoverable, contact)
	}
}

// TestConsentWithdrawn_TurnsTheSettingOff (BE-246): a withdrawal recorded
// in the consent module turns the setting that mirrors it off through
// consent.recorded, not at the nightly refresh, and only that one, with
// the nightly refresh's audit record; a redelivery and the nightly refresh
// find nothing left to do. The same for a student whose verification has
// lapsed (withdrawing needs none).
func TestConsentWithdrawn_TurnsTheSettingOff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		purpose               consent.Purpose
		flag                  string
		discoverable, contact bool // left on
	}{
		{consent.PurposeDiscoveryProfile, "discoverable", false, true},
		{consent.PurposeContactInfoShare, "show_contact_on_grant", true, false},
	} {
		for _, lapsed := range []bool{false, true} {
			name := string(tc.purpose)
			if lapsed {
				name += "/lapsed"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				s := e.profiled(t)
				e.mirrored(t, s)
				if lapsed {
					e.lapse(t, s)
				}
				e.ledger(t, s, tc.purpose, consent.Withdrawn)
				w := withdrawal(s, tc.purpose)
				for range 2 { // at least once
					e.deliverAt(t, w, e.clk.Now())
					e.wantFlags(t, "after the withdrawal", s, tc.discoverable, tc.contact)
				}
				e.job(t, students.AudienceRefreshJobName)
				ev := e.audit.Of(auditReconcile)
				if len(ev) != 1 || ev[0].SystemJob != students.ClearContactSharesTaskName || *ev[0].ResourceID != s.UserID ||
					ev[0].Metadata["reason"] != "consent_withdrawn" || ev[0].Metadata[tc.flag] != false || len(ev[0].Metadata) != 3 {
					t.Fatalf("audit = %+v, want one record of %s", ev, tc.flag)
				}
			})
		}
	}
}

// TestConsentWithdrawn_GivenAgain (BE-246): the consent in force when the
// task runs decides, not the event. Given again before it, or before a
// late redelivery, the setting stays on; a grant event and another
// purpose's withdrawal turn nothing off.
func TestConsentWithdrawn_GivenAgain(t *testing.T) {
	t.Parallel()
	for _, purpose := range []consent.Purpose{consent.PurposeDiscoveryProfile, consent.PurposeContactInfoShare} {
		t.Run(string(purpose), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			s := e.profiled(t)
			e.mirrored(t, s)

			// Withdrawn and given again in the consent module.
			e.ledger(t, s, purpose, consent.Withdrawn)
			first, at := withdrawal(s, purpose), e.clk.Now()
			e.clk.Advance(time.Second)
			e.ledger(t, s, purpose, consent.Granted)
			e.deliverAt(t, first, at)
			e.wantFlags(t, "given again", s, true, true)

			// The setting turned off and on again by the student: the
			// withdrawal of the first act arrives last.
			off, on := students.PrivacyPatch{Discoverable: ptr(false)}, students.PrivacyPatch{Discoverable: ptr(true), DiscoveryConsent: proof()}
			if purpose == consent.PurposeContactInfoShare {
				off, on = students.PrivacyPatch{ShowContactOnGrant: ptr(false)},
					students.PrivacyPatch{ShowContactOnGrant: ptr(true), ContactConsent: proof()}
			}
			at = e.clk.Now()
			for _, p := range []students.PrivacyPatch{off, on} {
				if _, err := e.svc.UpdateMyPrivacy(ctx, s, p); err != nil {
					t.Fatal(err)
				}
				e.clk.Advance(time.Second)
			}
			e.deliverAt(t, withdrawal(s, purpose), at)
			e.deliverAt(t, first, at.Add(-time.Second))
			e.wantFlags(t, "turned on again", s, true, true)

			// Not a withdrawal of a mirrored consent.
			e.setConsent(s, false)
			granted := withdrawal(s, purpose)
			granted.Action = string(consent.Granted)
			e.deliverAt(t, granted, e.clk.Now())
			e.deliverAt(t, withdrawal(s, consent.PurposeCommercialEmail), e.clk.Now())
			e.wantFlags(t, "ignored events", s, true, true)
			if ev := e.audit.Of(auditReconcile); len(ev) != 0 {
				t.Fatalf("audit = %+v, want none", ev)
			}
		})
	}
}

// TestConsentWithdrawn_WritesNoSettingsRow (BE-246, KVKK): a withdrawal
// creates no settings row: not for a student who never changed a setting,
// and not for an erased one (the erasure's own withdrawals arrive after
// the row is gone).
func TestConsentWithdrawn_WritesNoSettingsRow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	never, erased := e.profiled(t), e.profiled(t)
	e.mirrored(t, erased)
	if _, err := e.mod.Privacy.Erase(ctx, erased.UserID); err != nil {
		t.Fatal(err)
	}
	for _, s := range []authz.Actor{never, erased} {
		for _, purpose := range []consent.Purpose{consent.PurposeDiscoveryProfile, consent.PurposeContactInfoShare} {
			e.ledger(t, s, purpose, consent.Withdrawn)
			e.deliverAt(t, withdrawal(s, purpose), e.clk.Now())
		}
		if p, err := e.store.GetPrivacy(ctx, s.UserID); !errors.Is(err, students.ErrNotFound) {
			t.Fatalf("settings row = %+v, %v; want none", p, err)
		}
	}
	if ev := e.audit.Of(auditReconcile); len(ev) != 0 {
		t.Fatalf("audit = %+v, want none", ev)
	}
}

// TestReconcilePrivacy_ReadsTheConsentUnderTheLock (BE-248): the nightly
// refresh decides on the consent in force once it holds the settings row. A
// student who withdrew and turned the setting on again while it waited for
// the row keeps it, shares included; another student of the same batch
// whose consent is gone loses the setting.
func TestReconcilePrivacy_ReadsTheConsentUnderTheLock(t *testing.T) {
	t.Parallel()
	for _, purpose := range []consent.Purpose{consent.PurposeDiscoveryProfile, consent.PurposeContactInfoShare} {
		t.Run(string(purpose), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			back, gone := e.profiled(t), e.profiled(t)
			for _, s := range []authz.Actor{back, gone} {
				e.mirrored(t, s)
				e.ledger(t, s, purpose, consent.Withdrawn)
			}
			e.store.beforeLock = func() { e.ledger(t, back, purpose, consent.Granted) }
			e.job(t, students.AudienceRefreshJobName)
			if e.store.beforeLock != nil {
				t.Fatal("the job locked no settings row")
			}
			e.wantFlags(t, "given again", back, true, true)
			e.wantFlags(t, "withdrawn", gone, purpose != consent.PurposeDiscoveryProfile, purpose != consent.PurposeContactInfoShare)
			if ev := e.audit.Of(auditReconcile); len(ev) != 1 || *ev[0].ResourceID != gone.UserID {
				t.Fatalf("audit = %+v, want one record of the withdrawn consent", ev)
			}
		})
	}
}

// TestReconcilePrivacy_ErasedMeanwhile (BE-248, KVKK): a student erased
// between the nightly refresh's read and its lock gets no settings row back.
func TestReconcilePrivacy_ErasedMeanwhile(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.profiled(t)
	e.mirrored(t, s)
	e.store.beforeLock = func() {
		if _, err := e.mod.Privacy.Erase(t.Context(), s.UserID); err != nil {
			t.Error(err)
		}
	}
	e.job(t, students.AudienceRefreshJobName)
	if p, err := e.store.GetPrivacy(t.Context(), s.UserID); !errors.Is(err, students.ErrNotFound) {
		t.Fatalf("settings row = %+v, %v; want none", p, err)
	}
	if ev := e.audit.Of(auditReconcile); len(ev) != 0 {
		t.Fatalf("audit = %+v, want none", ev)
	}
}
