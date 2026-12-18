package ledger_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/files"
	"koro/internal/ledger"
)

// TestPayout_ReceiptDownloadable (BE-258): on the list and the detail of both
// surfaces a payout says whether the reader can download its receipt now, and
// says what downloadOrgPayoutReceipt then does, whoever asks: the club's
// people, staff, staff of the university the money lands in. A payout without
// a receipt says nothing; a receipt that is not served is false for everyone.
// A list reads the payees once, for staff only, and no read is audited.
func TestPayout_ReceiptDownloadable(t *testing.T) {
	t.Parallel()
	e := newPayoutEnv(t)
	club := authztest.ID("club_a")
	// Two payees of the club: one is paid into the university's account.
	viaUni, own := e.seller(t, "club_a"), e.seller(t, "club_a")
	e.payees.payInto(viaUni, authztest.ID("uni_a"))
	pay := func(payee uuid.UUID) ledger.PayoutView {
		e.payable(t, payee)
		p := e.create(t, "finance_admin_2", payee)
		e.approve(t, "finance_admin", p.ID)
		return e.markPaid(t, "finance_admin", p.ID)
	}
	toUni, toClub, broken := pay(viaUni), pay(own), pay(own)
	if d := toUni.ReceiptDownloadable; d == nil || !*d {
		t.Errorf("the payout just marked paid: downloadable = %v, want true", d)
	}
	e.files.reject(*broken.ReceiptFileID, files.RejectUnprocessable)
	e.payable(t, viaUni)
	unpaid := e.create(t, "finance_admin_2", viaUni)

	fin, pad := actor(t, "finance_admin"), actor(t, "platform_admin")
	for _, tc := range []struct {
		name  string
		a     authz.Actor
		toUni bool
		reads int // of the payees, per list
	}{
		{"the club's admin", actor(t, "club_admin"), true, 0},
		{"finance admin of no org", fin, true, 1},
		{"platform admin of the platform org", authztest.Join(pad, "platform_org", authz.MemberStaff), true, 1},
		{"finance admin of another university", authztest.Join(fin, "uni_b", authz.MemberCareerStaff), true, 1},
		{"finance admin at the university paid", authztest.Join(fin, "uni_a", authz.MemberCareerStaff), false, 1},
		{"platform admin, rep of the university paid", authztest.Join(pad, "uni_a", authz.MemberUniversityRep), false, 1},
		// The membership opens the receipt, also where adminGetPayout drops its link.
		{"the club's admin, finance too", authztest.Join(fin, "club_a", authz.MemberClubAdmin), true, 0},
	} {
		ctx, staff := ctxOf(t, tc.a), tc.a.HasAnyPlatformRole()
		want := map[uuid.UUID]*bool{toUni.ID: &tc.toUni, toClub.ID: ptr(true), broken.ID: ptr(false), unpaid.ID: nil}
		for id, w := range want { // the flag is the download's own answer
			d, err := e.svc.OrgPayoutReceipt(ctx, tc.a, club, id)
			if (err == nil && d.URL != "") != (w != nil && *w) {
				t.Fatalf("%s: download of %s: %v; want it served: %s", tc.name, id, err, show(w))
			}
		}
		check := func(surface string, id uuid.UUID, got *bool) {
			t.Helper()
			if w := want[id]; (got == nil) != (w == nil) || got != nil && *got != *w {
				t.Errorf("%s: %s: downloadable = %s, want %s", tc.name, surface, show(got), show(w))
			}
		}
		list := func(surface string, read func() (ledger.PayoutPage, error)) {
			t.Helper()
			before := e.payees.stakes
			p, err := read()
			if err != nil || len(p.Items) != len(want) {
				t.Fatalf("%s: %s: %d payouts, %v", tc.name, surface, len(p.Items), err)
			}
			if n := e.payees.stakes - before; n != tc.reads {
				t.Errorf("%s: %s read the payees %d times, want %d", tc.name, surface, n, tc.reads)
			}
			for _, po := range p.Items {
				check(surface, po.ID, ledger.PageView(p, po).ReceiptDownloadable)
			}
		}
		records := len(e.audit.All())
		list("listOrgPayouts", func() (ledger.PayoutPage, error) {
			return e.svc.ListOrgPayouts(ctx, tc.a, club, ledger.PayoutQuery{})
		})
		if staff {
			list("adminListPayouts", func() (ledger.PayoutPage, error) {
				return e.svc.AdminListPayouts(ctx, tc.a, ledger.PayoutQuery{})
			})
		}
		for id := range want {
			v, err := e.svc.GetOrgPayout(ctx, tc.a, club, id)
			if err != nil {
				t.Fatal(err)
			}
			check("getOrgPayout", id, v.ReceiptDownloadable)
			if !staff {
				continue
			}
			if v, err = e.svc.AdminGetPayout(ctx, tc.a, id); err != nil {
				t.Fatal(err)
			}
			check("adminGetPayout", id, v.ReceiptDownloadable)
		}
		if n := len(e.audit.All()); n != records {
			t.Errorf("%s: the reads wrote %d audit records", tc.name, n-records)
		}
	}

	// A plain member of the club who is staff reads it on /admin only, and
	// downloads nothing (BE-214).
	member := authztest.Join(fin, "club_a", authz.MemberMember)
	if _, err := e.svc.OrgPayoutReceipt(ctxOf(t, member), member, club, toClub.ID); !errors.Is(err, authz.ErrForbidden) {
		t.Errorf("a member of the club who is staff downloads: %v", err)
	}
	if v, err := e.svc.AdminGetPayout(ctxOf(t, member), member, toClub.ID); err != nil || v.ReceiptDownloadable == nil || *v.ReceiptDownloadable {
		t.Errorf("a member of the club who is staff: downloadable = %s, %v; want false", show(v.ReceiptDownloadable), err)
	}
}

func show(b *bool) string {
	switch {
	case b == nil:
		return "absent"
	case *b:
		return "true"
	}
	return "false"
}

// TestHTTP_PayoutReceiptDownloadable (BE-258): receipt_downloadable is in the
// list and the detail of both surfaces, and absent (not null) without a
// receipt.
func TestHTTP_PayoutReceiptDownloadable(t *testing.T) {
	t.Parallel()
	e := newPayoutEnv(t)
	p, _, _ := e.approved(t)
	app, club := newHTTP(t, e.env), authztest.ID("club_a").String()
	get := func(persona, path string) map[string]any {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+path, nil)
		pp, _ := authztest.Get(persona)
		req.Header.Set("Authorization", "Bearer "+pp.Token)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		if items, ok := out["items"].([]any); ok && len(items) == 1 && out["payout_id"] == nil {
			out, _ = items[0].(map[string]any)
		}
		return out
	}
	check := func(want any, present bool) {
		t.Helper()
		for path, persona := range map[string]string{
			"/orgs/" + club + "/payouts": "club_admin", "/orgs/" + club + "/payouts/" + p.ID.String(): "club_admin",
			"/admin/payouts": "finance_admin", "/admin/payouts/" + p.ID.String(): "finance_admin",
		} {
			if got, ok := get(persona, path)["receipt_downloadable"]; ok != present || got != want {
				t.Errorf("%s: receipt_downloadable = %v (present: %v), want %v (present: %v)", path, got, ok, want, present)
			}
		}
	}
	check(nil, false)
	paid := e.markPaid(t, "finance_admin_2", p.ID)
	check(true, true)
	e.files.reject(*paid.ReceiptFileID, files.RejectInfected)
	check(false, true)
}
