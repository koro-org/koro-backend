package audit_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz/authztest"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
)

// recordingLogger is an audit.Logger that keeps what it was handed and
// fails like a PostgreSQL insert when the context has ended (or always,
// with fail set). stuck: it answers only then, like a database that hangs.
type recordingLogger struct {
	rows  []audit.Event
	fail  error
	stuck bool
}

func (l *recordingLogger) Log(ctx context.Context, e audit.Event) error {
	l.rows = append(l.rows, e)
	if l.fail != nil {
		return l.fail
	}
	if l.stuck {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("audit: insert: %w", err)
	}
	return nil
}

// TestReauthFailed_OnlyVerdictsAreDenied (03 §6.2, BE-072, BE-074): the
// shared step every R module runs on a failed proof check. A verdict (a
// 4xx: missing or wrong proof 403, lockout 429) becomes the operation's
// record with outcome denied and reason reauth_failed — whatever the
// caller set there — and keeps its action, resource, org and actor; an
// error without a verdict (the request budget ran out, a dependency down,
// a bare store error, a session that ended meanwhile: BE-322) writes nothing. The error always comes back as it
// was, so httpx answers the same status.
func TestReauthFailed_OnlyVerdictsAreDenied(t *testing.T) {
	t.Parallel()
	required := problem.ErrForbidden.Wrap(errors.New("fake reauth: no proof"))
	wrong := problem.ErrForbidden.Wrap(errors.New("fake reauth: wrong proof"))
	cases := []struct {
		name    string
		err     error
		audited bool
	}{
		{"no proof 403", required, true},
		{"wrong proof 403", wrong, true},
		{"wrapped wrong proof 403", fmt.Errorf("payments: %w", wrong), true},
		{"locked out 429", problem.ErrRateLimited, true},
		{"session ended 401", problem.ErrUnauthenticated, false},
		{"wrapped session ended 401", fmt.Errorf("payments: %w", problem.ErrUnauthenticated), false},
		{"request budget ran out", context.DeadlineExceeded, false},
		{"budget ran out in a store call", fmt.Errorf("identity: totp: %w", context.DeadlineExceeded), false},
		{"request cancelled", context.Canceled, false},
		{"limiter down 503", problem.ErrUnavailable.Wrap(errors.New("redis: connection refused")), false},
		{"store fault", fmt.Errorf("identity: user: %w", errors.New("driver: bad connection")), false},
		{"no error", nil, false},
	}
	user := authztest.ID("finance_admin")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l, logs := &recordingLogger{}, &bytes.Buffer{}
			res, org := uuid.NewV7(), uuid.NewV7()
			denied := audit.Event{
				Action: "ledger.payout.approve", Outcome: audit.Success, Reason: "set by mistake", OrgID: &org,
				ResourceType: "payout", ResourceID: &res, ActorUserID: &user, Metadata: map[string]any{"step": "approve"},
			}
			got := audit.ReauthFailed(t.Context(), l, obs.NewLogger(logs, obs.LoggerOptions{Level: slog.LevelDebug}), denied, tc.err)
			if got != tc.err { //nolint:errorlint // the very same error must come back
				t.Fatalf("returned %v, want the error unchanged: %v", got, tc.err)
			}
			if logs.Len() != 0 {
				t.Fatalf("logged: %s", logs)
			}
			if !tc.audited {
				if len(l.rows) != 0 {
					t.Fatalf("an error without a verdict was audited: %+v", l.rows)
				}
				return
			}
			if len(l.rows) != 1 {
				t.Fatalf("%d rows for a refused proof, want 1", len(l.rows))
			}
			r := l.rows[0]
			switch {
			case r.Outcome != audit.Denied || r.Reason != audit.ReasonReauthFailed:
				t.Fatalf("outcome %q reason %q, want denied reauth_failed", r.Outcome, r.Reason)
			case r.Action != denied.Action || r.ResourceType != "payout" || r.ResourceID == nil || *r.ResourceID != res:
				t.Fatalf("resource lost: %+v", r)
			case r.OrgID == nil || *r.OrgID != org || r.ActorUserID == nil || *r.ActorUserID != user || r.Metadata["step"] != "approve":
				t.Fatalf("org, actor or step lost: %+v", r)
			}
		})
	}
}

// TestReauthFailed_OutlivesTheRequest (BE-276): the client hung up, or the
// request's deadline passed, after the verdict: the record is written all
// the same, with the values of the request's context, and nothing is logged.
func TestReauthFailed_OutlivesTheRequest(t *testing.T) {
	t.Parallel()
	wrong := problem.ErrForbidden.Wrap(errors.New("fake reauth: wrong proof"))
	denied := audit.Event{Action: "catalog.policy.manage", ResourceType: "commerce_policy"}
	gone, hangUp := context.WithCancel(t.Context())
	hangUp()
	late, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for name, ctx := range map[string]context.Context{"client gone": gone, "deadline passed": late} {
		l, logs := &recordingLogger{}, &bytes.Buffer{}
		err := audit.ReauthFailed(ctx, l, obs.NewLogger(logs, obs.LoggerOptions{Level: slog.LevelDebug}), denied, wrong)
		if !errors.Is(err, wrong) || len(l.rows) != 1 || l.rows[0].Outcome != audit.Denied || logs.Len() != 0 {
			t.Errorf("%s: err %v, rows %+v, logs %s; want the denied record and no log", name, err, l.rows, logs)
		}
	}
}

// TestVerdictContext (BE-276): it carries the request's values, survives its
// end, and lasts as long as the request may, but never under five seconds.
func TestVerdictContext(t *testing.T) {
	t.Parallel()
	type key struct{}
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct{ left, want time.Duration }{
			{0, 5 * time.Second}, {time.Second, 5 * time.Second}, {15 * time.Second, 15 * time.Second},
		} {
			budget := context.WithValue(t.Context(), key{}, "request")
			if tc.left > 0 {
				limited, stop := context.WithTimeout(budget, tc.left)
				t.Cleanup(stop)
				budget = limited
			}
			req, hangUp := context.WithCancel(budget)
			ctx, cancel := audit.VerdictContext(req)
			hangUp()
			if ctx.Err() != nil || ctx.Value(key{}) != "request" {
				t.Errorf("%v left: err %v, value %v after the hang-up", tc.left, ctx.Err(), ctx.Value(key{}))
			}
			if end, ok := ctx.Deadline(); !ok || time.Until(end) != tc.want {
				t.Errorf("%v left: ends in %v (%v), want %v", tc.left, time.Until(end), ok, tc.want)
			}
			cancel()
		}
	})
}

// TestReauthFailed_UnwrittenRowLogLevel: a refused proof whose row cannot
// be written keeps its answer. A write that ran out of time, which the
// audit store gets after the request too, is an overload signal, WARN like
// httpx's 503; any other failure is an audit fault, ERROR, whether the
// request is live or gone. A nil slog logger falls back to the default one
// instead of panicking.
func TestReauthFailed_UnwrittenRowLogLevel(t *testing.T) {
	t.Parallel()
	wrong := problem.ErrForbidden.Wrap(errors.New("fake reauth: wrong proof"))
	denied := audit.Event{Action: "catalog.policy.manage", ResourceType: "commerce_policy"}

	synctest.Test(t, func(t *testing.T) {
		gone, hangUp := context.WithCancel(t.Context())
		hangUp()
		logs, start := &bytes.Buffer{}, time.Now()
		err := audit.ReauthFailed(gone, &recordingLogger{stuck: true}, obs.NewLogger(logs, obs.LoggerOptions{Level: slog.LevelDebug}), denied, wrong)
		if !errors.Is(err, wrong) || !strings.Contains(logs.String(), `"level":"WARN","msg":"reauth failure not audited"`) ||
			strings.Contains(logs.String(), `"level":"ERROR"`) {
			t.Fatalf("stuck store: err %v, logs %s", err, logs)
		}
		if took := time.Since(start); took != 5*time.Second {
			t.Fatalf("the write of a request that is gone took %v, want it given up after 5s", took)
		}
	})

	down := &recordingLogger{fail: errors.New("audit: insert: connection refused")}
	gone, hangUp := context.WithCancel(t.Context())
	hangUp()
	for name, ctx := range map[string]context.Context{"live": t.Context(), "gone": gone} {
		logs := &bytes.Buffer{}
		err := audit.ReauthFailed(ctx, down, obs.NewLogger(logs, obs.LoggerOptions{Level: slog.LevelDebug}), denied, wrong)
		if !errors.Is(err, wrong) || !strings.Contains(logs.String(), `"level":"ERROR","msg":"reauth failure not audited"`) ||
			!strings.Contains(logs.String(), `"action":"catalog.policy.manage"`) {
			t.Fatalf("%s request: err %v, logs %s", name, err, logs)
		}
	}

	if err := audit.ReauthFailed(t.Context(), down, nil, denied, wrong); !errors.Is(err, wrong) {
		t.Fatalf("nil slog logger: %v", err)
	}
}

// TestAuditTest_ValuesMatchAudit: audittest (which cannot import audit)
// compares the values audit writes.
func TestAuditTest_ValuesMatchAudit(t *testing.T) {
	t.Parallel()
	if audittest.Denied != string(audit.Denied) || audittest.Success != string(audit.Success) ||
		audittest.ReasonReauthFailed != audit.ReasonReauthFailed || audittest.MetaReauth != audit.MetaReauth {
		t.Fatal("audittest's values drifted from audit's")
	}
}
