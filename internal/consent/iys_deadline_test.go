package consent_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/consent"
	"koro/internal/platform/clock"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
)

// renewals returns the purposes listMyConsents asks the persona to grant
// again.
func (e *env) renewals(t *testing.T, persona string) []consent.Purpose {
	t.Helper()
	m, err := e.svc.ListMine(t.Context(), actor(t, persona), consent.PageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var out []consent.Purpose
	for _, c := range m.Current {
		if c.RenewalRequired {
			if c.Action != consent.Granted {
				t.Fatalf("a renewal of %+v", c)
			}
			out = append(out, c.PurposeCode)
		}
	}
	return out
}

// commercial reports whether user may get commercial e-mail, by both
// answers of the Checker.
func (e *env) commercial(t *testing.T, user uuid.UUID) bool {
	t.Helper()
	p := consent.PurposeCommercialEmail
	one, err := e.svc.HasActive(t.Context(), user, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	many, err := e.svc.FilterActive(t.Context(), []uuid.UUID{uuid.NewV7(), user}, p)
	if err != nil {
		t.Fatal(err)
	}
	if one != slices.Contains(many, user) || len(many) > 1 {
		t.Fatalf("HasActive = %v, FilterActive = %v: the gates disagree", one, many)
	}
	return one
}

func (e *env) reconcileNow(t *testing.T) {
	t.Helper()
	if err := e.job(t, consent.ReconcileJobName).Handle(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestIYSDeadline_LateVerificationIsNotSent (BE-271, T-471): a commercial
// consent given before the address was proven goes to İYS only when the
// address is verified within the three business days İYS has to register
// it; weekends do not count, a public holiday does (İYS would still take
// the consent: late in doubt). Past them the submission is cancelled
// instead of sent, whoever releases it (user.email_verified or
// consent.iys_reconcile), the ledger keeps the grant as it was, no gate
// counts it and the subject is asked to renew it.
func TestIYSDeadline_LateVerificationIsNotSent(t *testing.T) {
	t.Parallel()
	ist := clock.Istanbul()
	at := func(month time.Month, day, hour, minute, sec int) time.Time {
		return time.Date(2026, month, day, hour, minute, sec, 0, ist)
	}
	for _, tc := range []struct {
		name            string
		given, verified time.Time
		late            bool
	}{
		{"the third business day's last second", at(time.October, 5, 12, 0, 0), at(time.October, 8, 23, 59, 59), false},
		{"the fourth business day", at(time.October, 5, 12, 0, 0), at(time.October, 9, 0, 0, 0), true},
		{"over a weekend, five days later", at(time.October, 9, 12, 0, 0), at(time.October, 14, 23, 59, 59), false},
		{"over a weekend, six days later", at(time.October, 9, 12, 0, 0), at(time.October, 15, 0, 0, 0), true},
		{"over Republic Day, in time", at(time.October, 28, 10, 0, 0), at(time.November, 2, 18, 0, 0), false},
		{"over Republic Day, late in doubt", at(time.October, 28, 10, 0, 0), at(time.November, 3, 10, 0, 0), true},
	} {
		for _, by := range []string{consent.ReleaseIYSTaskName, consent.ReconcileJobName} {
			t.Run(tc.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				e.clk.Set(tc.given)
				text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
				user := actor(t, "student").UserID
				e.recipients.set(user, consent.RecipientUnverified)
				id := e.record(t, grant(user, text, consent.ChannelWeb))

				e.clk.Set(tc.verified)
				if e.commercial(t, user) {
					t.Fatal("an unverified address may get commercial e-mail")
				}
				if by == consent.ReleaseIYSTaskName {
					e.verified(t, user)
				} else {
					e.recipients.set(user, consent.RecipientVerified)
					e.reconcileNow(t)
					e.reconcileNow(t)
				}
				released, sub := e.deliverReleased(t), e.submission(t, id)
				if c := e.latestOf(t, user, consent.PurposeCommercialEmail); c.ID != id || c.Action != consent.Granted {
					t.Fatalf("the ledger changed: %+v", c)
				}
				if !tc.late {
					if released != 1 || sub.Status != consent.SubmissionSent || len(e.iys.Sent()) != 1 || !e.commercial(t, user) ||
						len(e.renewals(t, "student")) != 0 {
						t.Fatalf("verified in time: %d releases, submission %+v, İYS got %d", released, sub, len(e.iys.Sent()))
					}
					return
				}
				if released != 0 || len(e.iys.Sent()) != 0 {
					t.Fatalf("verified too late: %d releases, İYS got %+v", released, e.iys.Sent())
				}
				if sub.Status != consent.SubmissionCancelled || sub.LastError == nil || !strings.Contains(*sub.LastError, "three business days") ||
					sub.Attempts != 0 || sub.SentAt != nil {
					t.Fatalf("submission = %+v, want cancelled with the reason", sub)
				}
				if e.commercial(t, user) {
					t.Fatal("a late grant counts for commercial e-mail")
				}
				if got := e.renewals(t, "student"); !slices.Equal(got, []consent.Purpose{consent.PurposeCommercialEmail}) {
					t.Fatalf("purposes to renew = %v, want commercial_email", got)
				}
			})
		}
	}
}

// TestIYSDeadline_RenewalReachesIYS (BE-271): granting a lapsed consent
// again is an ordinary act with its own date: it goes to İYS at once,
// counts for commercial messages and ends the renewal. A withdrawal of the
// lapsed grant ends it too, and is sent.
func TestIYSDeadline_RenewalReachesIYS(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	renews, leaves := actor(t, "student"), actor(t, "student_b")
	for _, u := range []uuid.UUID{renews.UserID, leaves.UserID} {
		e.recipients.set(u, consent.RecipientUnverified)
		e.record(t, grant(u, text, consent.ChannelWeb))
	}
	e.clk.Advance(6 * 24 * time.Hour)
	e.verified(t, renews.UserID)
	e.verified(t, leaves.UserID)
	if len(e.renewals(t, "student")) != 1 || len(e.renewals(t, "student_b")) != 1 || len(e.iys.Sent()) != 0 {
		t.Fatal("the late grants are not up for renewal")
	}

	c, err := e.svc.RecordMine(ctx, renews, consent.MyConsent{Purpose: consent.PurposeCommercialEmail, Action: consent.Granted,
		NoticeVersionID: &text.ID, TextSHA256: text.BodySHA256, Channel: consent.ChannelWeb})
	if err != nil {
		t.Fatalf("renewal: %v", err)
	}
	w, err := e.svc.RecordMine(ctx, leaves, consent.MyConsent{Purpose: consent.PurposeCommercialEmail, Action: consent.Withdrawn,
		Channel: consent.ChannelWeb})
	if err != nil {
		t.Fatalf("withdrawal: %v", err)
	}
	for _, err := range e.deliverAll(t) {
		if err != nil {
			t.Fatal(err)
		}
	}
	sent := e.iys.Sent()
	if len(sent) != 2 || sent[0].ConsentID != c.ID || sent[0].Action != consent.Granted || !sent[0].OccurredAt.Equal(c.OccurredAt) ||
		sent[1].ConsentID != w.ID || sent[1].Action != consent.Withdrawn {
		t.Fatalf("İYS got %+v, want the renewal and the withdrawal only", sent)
	}
	if !e.commercial(t, renews.UserID) || e.commercial(t, leaves.UserID) {
		t.Fatal("the renewed grant must count and the withdrawn one must not")
	}
	if a, b := e.renewals(t, "student"), e.renewals(t, "student_b"); len(a)+len(b) != 0 {
		t.Fatalf("still to renew: %v, %v", a, b)
	}
}

// TestListMyConsents_RenewalRequired (BE-271): the client reads from
// listMyConsents which grant has lapsed; the state stays the ledger's.
func TestListMyConsents_RenewalRequired(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: authztest.NewResolver(authztest.Personas()...)})
	if err != nil {
		t.Fatal(err)
	}
	consent.Register(app.V1, e.svc)
	student, _ := authztest.Get("student")
	current := func() map[string][2]any {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/me/consents", nil)
		req.Header.Set("Authorization", "Bearer "+student.Token)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		var body struct {
			Current []map[string]any `json:"current"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("listMyConsents = %d %s", rec.Code, rec.Body)
		}
		out := map[string][2]any{}
		for _, c := range body.Current {
			code, _ := c["purpose_code"].(string)
			out[code] = [2]any{c["state"], c["renewal_required"]}
		}
		return out
	}

	user := student.Actor.UserID
	e.recipients.set(user, consent.RecipientUnverified)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	e.record(t, grant(user, text, consent.ChannelWeb))
	e.record(t, grant(user, e.consentText(t, consent.PurposeDiscoveryProfile, "2026.10.01"), consent.ChannelWeb))
	e.clk.Advance(6 * 24 * time.Hour)
	e.verified(t, user)
	if got := current(); len(got) != 2 || got["commercial_email"] != [2]any{"granted", true} || got["discovery_profile"] != [2]any{"granted", false} {
		t.Fatalf("current = %v", got)
	}
	e.record(t, grant(user, text, consent.ChannelWeb))
	if got := current(); got["commercial_email"] != [2]any{"granted", false} {
		t.Fatalf("current after the renewal = %v", got)
	}
}

// TestIYSDeadline_LateWithdrawalIsStillSent (BE-271): only an approval can
// be too late. A refusal that waited for the address goes to İYS however
// late it is; İYS's answer decides.
func TestIYSDeadline_LateWithdrawalIsStillSent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	id := e.record(t, withdraw(user, consent.PurposeCommercialEmail))
	e.clk.Advance(6 * 24 * time.Hour)
	e.verified(t, user)
	if n := e.deliverReleased(t); n != 1 {
		t.Fatalf("%d releases, want the withdrawal", n)
	}
	if sent := e.iys.Sent(); len(sent) != 1 || sent[0].ConsentID != id || sent[0].Action != consent.Withdrawn {
		t.Fatalf("İYS got %+v, want the withdrawal", sent)
	}
}

// TestIYSDeadline_WhatCounts (BE-271): a commercial grant counts while İYS
// has it or can still take it in time, whatever stopped it; everything else
// has to be granted again, but a grant that only waits for its address.
// A purpose without İYS is the ledger's answer alone.
func TestIYSDeadline_WhatCounts(t *testing.T) {
	t.Parallel()
	const late = 6 * 24 * time.Hour
	for _, tc := range []struct {
		status        consent.SubmissionStatus
		age           time.Duration
		counts, renew bool
	}{
		{consent.SubmissionSent, 0, true, false},
		{consent.SubmissionSent, 400 * 24 * time.Hour, true, false},
		{consent.SubmissionPending, 0, true, false},
		{consent.SubmissionFailed, 0, true, false},
		{consent.SubmissionPending, late, false, true}, // İYS unreachable for the whole period
		{consent.SubmissionFailed, late, false, true},
		{consent.SubmissionHeld, 0, false, false},
		{consent.SubmissionHeld, late, false, true}, // verified, the release still to run
		{consent.SubmissionCancelled, 0, false, true},
		{consent.SubmissionSkipped, 0, false, true},
		{"", 0, false, true}, // no submission: İYS never heard of it
	} {
		t.Run(string(tc.status)+"/"+tc.age.String(), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
			push := e.consentText(t, consent.PurposeCommercialPush, "2026.10.01")
			user := actor(t, "student").UserID
			e.record(t, grant(user, push, consent.ChannelWeb)) // needs no İYS
			c := consent.Consent{ID: uuid.NewV7(), UserID: user, PurposeCode: consent.PurposeCommercialEmail, Action: consent.Granted,
				NoticeVersionID: &text.ID, TextSHA256: text.BodySHA256, ScopeType: consent.ScopeNone, Channel: consent.ChannelWeb,
				OccurredAt: e.clk.Now()}
			if err := e.store.InsertConsent(ctx, c); err != nil {
				t.Fatal(err)
			}
			if tc.status != "" {
				sub := consent.Submission{ID: uuid.NewV7(), ConsentID: c.ID, Channel: consent.IYSEmail, Status: tc.status}
				if tc.status == consent.SubmissionSent {
					sub.SentAt = &c.OccurredAt
				}
				if err := e.store.InsertSubmission(ctx, sub); err != nil {
					t.Fatal(err)
				}
			}
			e.clk.Advance(tc.age)
			if got := e.commercial(t, user); got != tc.counts {
				t.Errorf("counts = %v, want %v", got, tc.counts)
			}
			if got := len(e.renewals(t, "student")) == 1; got != tc.renew {
				t.Errorf("renewal required = %v, want %v", got, tc.renew)
			}
			if ok, err := e.svc.HasActive(ctx, user, consent.PurposeCommercialPush, nil); err != nil || !ok {
				t.Errorf("commercial push = %v, %v; want in force (no İYS)", ok, err)
			}
		})
	}
}

// TestIYSDeadline_NotReconciledWithIYS (BE-267, BE-271): İYS never got a
// held or cancelled grant, so the full reconciliation neither asks İYS
// about the address nor withdraws the grant over an older refusal (which
// would raise the conflict alarm).
func TestIYSDeadline_NotReconciledWithIYS(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.iys.SetStatus(user, consent.IYSEmail, consent.IYSState{Status: consent.IYSRefused, At: e.clk.Now().Add(-48 * time.Hour), Source: "HS_WEB"})
	e.recipients.set(user, consent.RecipientUnverified)
	id := e.record(t, grant(user, text, consent.ChannelWeb))
	e.clk.Advance(6 * 24 * time.Hour)
	for _, step := range []string{"held", "cancelled"} {
		if err := e.syncNow(t); err != nil {
			t.Fatal(err)
		}
		if n := e.iys.StatusCalls(); n != 0 {
			t.Fatalf("%s: %d İYS status reads of a grant İYS never got", step, n)
		}
		if c := e.latestOf(t, user, consent.PurposeCommercialEmail); c.ID != id {
			t.Fatalf("%s: the reconciliation wrote %+v", step, c)
		}
		e.verified(t, user)
		if sub := e.submission(t, id); sub.Status != consent.SubmissionCancelled {
			t.Fatalf("submission = %+v, want cancelled", sub)
		}
	}
	if got := alarmCount(e, consent.IYSAlarmConflict); got != 0 {
		t.Fatalf("conflict alarms = %d, want 0", got)
	}
}
