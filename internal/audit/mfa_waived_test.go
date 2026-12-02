package audit_test

import (
	"strings"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
)

// TestEventBy_MarksMFAWaived (BE-236): while AUTHZ_PLATFORM_MFA_REQUIRED is
// off, By marks the records of platform staff without an MFA-verified
// session (mfa_waived) and leaves the caller's metadata map alone; nothing
// else is marked, and nothing while the setting is on.
func TestEventBy_MarksMFAWaived(t *testing.T) { //nolint:paralleltest // toggles the process-wide setting (authz.SetPlatformMFARequired)
	staff := authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7(), PlatformRoles: []authz.PlatformRole{authz.PlatformAdmin}}
	in := audit.Event{Action: "orgs.org.verify", Outcome: audit.Success, Metadata: map[string]any{"k": 1}}
	if _, ok := in.By(staff).Metadata[audit.MetaMFAWaived]; ok {
		t.Fatal("marked while the setting is on")
	}

	authz.SetPlatformMFARequired(false)
	t.Cleanup(func() { authz.SetPlatformMFARequired(true) })
	got := in.By(staff)
	if got.Metadata[audit.MetaMFAWaived] != true || got.Metadata["k"] != 1 {
		t.Fatalf("metadata = %v", got.Metadata)
	}
	if _, ok := in.Metadata[audit.MetaMFAWaived]; ok {
		t.Fatal("By changed the caller's metadata map")
	}
	if m := (audit.Event{Action: "orgs.org.verify", Outcome: audit.Success}).By(staff).Metadata; m[audit.MetaMFAWaived] != true {
		t.Fatalf("metadata without a map = %v", m)
	}
	verified := staff
	verified.MFAVerified = true
	student := authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7()}
	for _, a := range []authz.Actor{verified, student, authz.SystemActor("audit.verify_chain")} {
		if _, ok := in.By(a).Metadata[audit.MetaMFAWaived]; ok {
			t.Fatalf("By(%v) marked", a)
		}
	}

	// The mark is a valid conventional key and reaches the stored row.
	e := newEnv(t, nil)
	if err := e.svc.Log(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	e.chain(t)
	rows := e.chained(t)
	if len(rows) != 1 || !strings.Contains(string(rows[0].Metadata), `"mfa_waived":true`) {
		t.Fatalf("rows = %+v", rows)
	}
}
