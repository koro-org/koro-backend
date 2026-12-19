package consent_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/consent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// BE-072: on an overloaded server identity cannot check a re-authentication
// proof within the request budget (httpx, 05 §10.6): the password hasher or
// a store call is still waiting when the request context ends, and Verify
// returns the bare context error (BE-070; identity's
// TestPasswordPaths_PastRequestDeadline_503NoLockout pins that answer).
// That is no verdict on the proof: consent audits nothing, logs nothing,
// writes nothing and returns the error unchanged, which httpx answers with
// 503 unavailable and one WARN line (BE-071). Before BE-072 consent wrote a
// denied reauth_failed row — with the ended context, so the write failed
// and logged ERROR "reauth failure not audited".

// overloadReauth is identity's verifier behind consent. While late is set
// it answers only once the request context has ended, with what the
// overloaded identity returns (the context error, or verdict when set);
// otherwise it is the test verifier. Use it inside a synctest bubble.
type overloadReauth struct {
	late    atomic.Bool
	verdict error // answered at the deadline instead of the context error
	fail    error // answered at once (late unset) instead of checking
	over    error // the proof accepted is over by the time the operation writes (BE-277)
}

func (r *overloadReauth) Verify(ctx context.Context, userID uuid.UUID, p consent.ReauthProof) (audit.Proven, error) {
	switch {
	case r.late.Load():
		<-ctx.Done()
		if r.verdict != nil {
			return audit.Proven{}, r.verdict
		}
		return audit.Proven{}, ctx.Err()
	case r.fail != nil:
		return audit.Proven{}, r.fail
	}
	if over := r.over; over != nil {
		return audittest.Over(userID, "password", over), nil
	}
	return fakeReauth{}.Verify(ctx, userID, p)
}

// pgAudit is the audit logger over PostgreSQL: an insert with an ended
// context fails as pgx's does. Every attempt is recorded, written or not.
type pgAudit struct {
	next  consent.AuditLogger
	mu    sync.Mutex
	tried []audit.Event
}

func (a *pgAudit) Log(ctx context.Context, e audit.Event) error {
	a.mu.Lock()
	a.tried = append(a.tried, e)
	a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("audit: insert: %w", err)
	}
	return a.next.Log(ctx, e)
}

func (a *pgAudit) attempts(action authz.Action) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.tried {
		if e.Action == string(action) {
			n++
		}
	}
	return n
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Reset drops what was logged so far (the setup's lines).
func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// overloadEnv is a consent module whose verifier can be overloaded, whose
// audit fails on an ended context and whose log is captured.
type overloadEnv struct {
	*env
	reauth *overloadReauth
	pg     *pgAudit
	logs   *syncBuffer
}

func newOverloadEnv(t *testing.T, r *overloadReauth) *overloadEnv {
	t.Helper()
	o := &overloadEnv{reauth: r, pg: &pgAudit{}, logs: &syncBuffer{}}
	o.env = newEnv(t, func(d *consent.Deps) {
		o.pg.next = d.Audit
		d.Audit, d.Reauth = o.pg, r
		d.Log = obs.NewLogger(o.logs, obs.LoggerOptions{Level: slog.LevelDebug})
	})
	return o
}

// request is a request context with the production budget.
func request(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), httpx.DefaultRequestTimeout)
	t.Cleanup(cancel)
	return ctx
}

// wantOverload asserts the answer to an overloaded request: the request
// deadline itself, after the whole budget, inside no *problem.Error (one
// would take precedence in httpx: T-315), so that httpx answers 503.
func wantOverload(t *testing.T, err error, start time.Time) {
	t.Helper()
	problemtest.WantErr(t, err, context.DeadlineExceeded)
	if _, code := problemtest.StatusCode(err); code != "" {
		t.Fatalf("overload became problem %q; httpx maps the bare deadline to 503", code)
	}
	if waited := time.Since(start); waited != httpx.DefaultRequestTimeout {
		t.Fatalf("answered after %v, want the whole budget %v", waited, httpx.DefaultRequestTimeout)
	}
}

// quiet asserts that the overloaded call neither tried an audit row of
// action (before: the rows of the setup) nor logged anything (httpx logs
// the 503 once, at WARN).
func (o *overloadEnv) quiet(t *testing.T, action authz.Action, before int) {
	t.Helper()
	if n := o.pg.attempts(action) - before; n != 0 {
		t.Fatalf("%s: %d audit rows tried; an overload is no verdict on the proof", action, n)
	}
	if out := o.logs.String(); out != "" {
		t.Fatalf("consent logged on an overload (httpx logs the 503 once): %s", out)
	}
}

// noticeFixture is one draft and one published notice (another key).
type noticeFixture struct{ draft, published consent.Notice }

// TestNoticeManage_ReauthPastRequestDeadline_NoAuditNoWrite reproduces
// BE-072 on every consent R operation: identity cannot answer within the
// budget, so the call fails with the bare deadline (503), tries no denied
// audit row (no ERROR "reauth failure not audited"), writes nothing, and
// the same call with a fresh budget goes through.
func TestNoticeManage_ReauthPastRequestDeadline_NoAuditNoWrite(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		action authz.Action
		call   func(ctx context.Context, o *overloadEnv, f noticeFixture) error
		check  func(t *testing.T, o *overloadEnv, f noticeFixture) // nothing written
	}{
		{name: "createNotice", action: authz.ConsentNoticeManage,
			// A stored draft would make the retry 409 notice_version_taken.
			call: func(ctx context.Context, o *overloadEnv, _ noticeFixture) error {
				_, err := o.svc.CreateNotice(ctx, dpoActor(), privacyDraft(consent.AudienceAll, consent.LocaleTR, "2026.10.02"), proof)
				return err
			}},
		{name: "publishNotice", action: authz.ConsentNoticeManage,
			call: func(ctx context.Context, o *overloadEnv, f noticeFixture) error {
				_, err := o.svc.PublishNotice(ctx, dpoActor(), f.draft.ID, proof)
				return err
			},
			check: func(t *testing.T, o *overloadEnv, f noticeFixture) {
				if n, _ := o.store.Notice(t.Context(), f.draft.ID); n.Status() != consent.StatusDraft {
					t.Fatalf("draft after the failed publish: %s", n.Status())
				}
			}},
		{name: "retireNotice", action: authz.ConsentNoticeManage,
			call: func(ctx context.Context, o *overloadEnv, f noticeFixture) error {
				_, err := o.svc.RetireNotice(ctx, dpoActor(), f.published.ID, proof)
				return err
			},
			check: func(t *testing.T, o *overloadEnv, f noticeFixture) {
				if n, _ := o.store.Notice(t.Context(), f.published.ID); n.Status() != consent.StatusPublished {
					t.Fatalf("notice after the failed retire: %s", n.Status())
				}
			}},
		{name: "updatePurpose", action: authz.ConsentPurposeManage,
			call: func(ctx context.Context, o *overloadEnv, _ noticeFixture) error {
				_, err := o.svc.UpdatePurpose(ctx, dpoActor(), consent.PurposeCommercialPush, consent.PurposePatch{Active: ptr(false)}, proof)
				return err
			},
			check: func(t *testing.T, o *overloadEnv, _ noticeFixture) {
				if p, _ := o.store.Purpose(t.Context(), consent.PurposeCommercialPush); !p.Active {
					t.Fatal("purpose switched off by the failed request")
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				o := newOverloadEnv(t, &overloadReauth{})
				var f noticeFixture
				var err error
				if f.draft, err = o.svc.CreateNotice(t.Context(), dpoActor(), privacyDraft(consent.AudienceAll, consent.LocaleTR, "2026.10.01"), proof); err != nil {
					t.Fatal(err)
				}
				f.published = o.publish(t, privacyDraft(consent.AudienceAll, consent.LocaleEN, "2026.10.01"))
				events, audited := len(o.out.Events()), o.pg.attempts(tc.action)
				o.logs.Reset()

				o.reauth.late.Store(true)
				start := time.Now()
				err = tc.call(request(t), o, f)
				wantOverload(t, err, start)
				o.quiet(t, tc.action, audited)
				if tc.check != nil {
					tc.check(t, o, f)
				}
				if n := len(o.out.Events()); n != events {
					t.Fatalf("%d outbox events written by the failed request", n-events)
				}

				// The account changed, or was locked out, before the write: refused
				// like a refused proof, one denied record, nothing written (BE-277).
				o.reauth.late.Store(false)
				for _, over := range []error{errBadProof, problem.ErrRateLimited} {
					n := o.pg.attempts(tc.action)
					o.reauth.over = over
					problemtest.WantErr(t, tc.call(request(t), o, f), over)
					denied := o.audit.of(string(tc.action))
					if last := denied[len(denied)-1]; o.pg.attempts(tc.action) != n+1 || last.Outcome != audit.Denied || last.Reason != audit.ReasonReauthFailed {
						t.Fatalf("%s, proof over (%v): %d audit rows, the last %+v", tc.action, over, o.pg.attempts(tc.action)-n, last)
					}
					if tc.check != nil {
						tc.check(t, o, f)
					}
				}
				o.reauth.over = nil

				// The same request with a fresh budget goes through.
				if err := tc.call(request(t), o, f); err != nil {
					t.Fatalf("retry: %v", err)
				}
			})
		})
	}
}

// TestReauth_OnlyVerdictsAreAudited (03 §6.2, BE-072): a refused proof —
// 403 (wrong or missing proof) or 429 (lockout, reauth class) — is audited
// as denied with reason reauth_failed, as before; an error that is no
// verdict (a dependency down: 503 or a bare error) is returned unchanged
// and audited not at all. Before BE-072 every error became a denied row.
func TestReauth_OnlyVerdictsAreAudited(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		err     error
		audited bool
	}{
		{"wrong proof 403", errBadProof, true},
		{"locked out 429", problem.ErrRateLimited, true},
		{"limiter down 503", problem.ErrUnavailable.Wrap(errors.New("redis: connection refused")), false},
		{"store fault", fmt.Errorf("identity: user: %w", errors.New("driver: bad connection")), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := newOverloadEnv(t, &overloadReauth{fail: tc.err})
			_, err := o.svc.UpdatePurpose(t.Context(), dpoActor(), consent.PurposeCommercialPush, consent.PurposePatch{Active: ptr(false)}, proof)
			problemtest.WantErr(t, err, tc.err)
			denied := o.audit.of(string(authz.ConsentPurposeManage))
			switch {
			case tc.audited && (len(denied) != 1 || denied[0].Outcome != audit.Denied || denied[0].Reason != "reauth_failed"):
				t.Fatalf("audit of the refused proof = %+v", denied)
			case !tc.audited && len(denied) != 0:
				t.Fatalf("audit of an error without a verdict = %+v", denied)
			}
			if p, _ := o.store.Purpose(t.Context(), consent.PurposeCommercialPush); !p.Active {
				t.Fatal("purpose switched off by the refused request")
			}
			if out := o.logs.String(); strings.Contains(out, `"level":"ERROR"`) {
				t.Fatalf("ERROR logged: %s", out)
			}
		})
	}
}

// TestReauth_VerdictAtDeadline_Audited (BE-276): a verdict that arrives
// as the request budget ends is audited like any other: the write does not
// depend on the request any more, and nothing is logged. ERROR "reauth
// failure not audited" stays for a real audit fault.
func TestReauth_VerdictAtDeadline_Audited(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOverloadEnv(t, &overloadReauth{verdict: errBadProof})
		o.reauth.late.Store(true)
		_, err := o.svc.UpdatePurpose(request(t), dpoActor(), consent.PurposeCommercialPush, consent.PurposePatch{Active: ptr(false)}, proof)
		problemtest.WantErr(t, err, errBadProof)
		if n, out := o.pg.attempts(authz.ConsentPurposeManage), o.logs.String(); n != 1 || out != "" {
			t.Fatalf("verdict at the deadline: %d audit rows tried, logs %s; want one row, written", n, out)
		}
	})

	// A live request whose audit write fails is a real fault: ERROR.
	o := newOverloadEnv(t, &overloadReauth{fail: errBadProof})
	o.pg.next = failingAudit{}
	_, err := o.svc.UpdatePurpose(t.Context(), dpoActor(), consent.PurposeCommercialPush, consent.PurposePatch{Active: ptr(false)}, proof)
	problemtest.WantErr(t, err, errBadProof)
	if out := o.logs.String(); !strings.Contains(out, `"level":"ERROR","msg":"reauth failure not audited"`) {
		t.Fatalf("audit fault on a live request must log ERROR; logs %s", out)
	}
}

// failingAudit is an audit store that is down.
type failingAudit struct{}

func (failingAudit) Log(context.Context, audit.Event) error {
	return errors.New("audit: insert: connection refused")
}

// dpoActor is the dpo persona (consent's R operations are DPO work).
func dpoActor() authz.Actor {
	p, _ := authztest.Get("dpo")
	return p.Actor
}
