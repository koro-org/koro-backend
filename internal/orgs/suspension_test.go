package orgs_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// The two texts of a suspension: the note must never reach the org.
const (
	internalNote = "Moderasyon dosyası 41, ikinci uyarı"
	orgReason    = "Etkinlik sayfalarınızda yanıltıcı bilgi var"
)

// suspend suspends id as a platform admin with both texts.
func (e *env) suspend(t *testing.T, id uuid.UUID) orgs.OrgView {
	t.Helper()
	v, err := e.svc.AdminSuspendOrg(t.Context(), pad(t), id, orgs.Suspension{Reason: internalNote, OrgReason: orgReason},
		proof(goodPassword))
	if err != nil || v.Org.Status != orgs.StatusSuspended {
		t.Fatalf("AdminSuspendOrg = %+v, %v", v.Org, err)
	}
	return v
}

// reactivate ends the suspension of id as a platform admin.
func (e *env) reactivate(t *testing.T, id uuid.UUID) orgs.OrgView {
	t.Helper()
	v, err := e.svc.AdminReactivateOrg(t.Context(), pad(t), id, internalNote, proof(goodPassword))
	if err != nil || v.Org.Status != orgs.StatusActive {
		t.Fatalf("AdminReactivateOrg = %+v, %v", v.Org, err)
	}
	return v
}

// account gives the users accounts with an address.
func (e *env) account(as ...authz.Actor) {
	for _, a := range as {
		e.users.add(a.UserID, a.UserID.String()+"@kurum.example.test", false)
	}
}

// setStatus changes the account status of id.
func (u *users) setStatus(id uuid.UUID, s identity.Status) {
	u.mu.Lock()
	defer u.mu.Unlock()
	x := u.sum[id]
	x.Status = s
	u.sum[id] = x
}

// activeOrg opens an active org of kind with one admin of each admin role.
func (e *env) activeOrg(t *testing.T, kind orgs.Kind, name string) (uuid.UUID, []authz.Actor) {
	t.Helper()
	roles := map[orgs.Kind][]authz.MemberRole{
		orgs.KindCompany: {authz.MemberCompanyOwner, authz.MemberCompanyAdmin}, orgs.KindClub: {authz.MemberClubAdmin},
		orgs.KindUniversity: {authz.MemberUniversityRep},
	}[kind]
	id, err := e.svc.Create(t.Context(), orgs.CreateOrg{Kind: kind, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	var admins []authz.Actor
	for _, r := range roles {
		admins = append(admins, e.member(t, id, r))
	}
	e.account(admins...)
	return id, admins
}

// noLeak fails when the internal note is in an event, a message, or body.
func (e *env) noLeak(t *testing.T, body ...any) {
	t.Helper()
	for _, ev := range e.out.Events() {
		if s := string(ev.Payload); strings.Contains(s, internalNote) || strings.Contains(s, orgReason) {
			t.Fatalf("a reason entered %s: %s", ev.Topic, s)
		}
	}
	for _, m := range e.mailer.messages() {
		if strings.Contains(string(mustJSON(t, m)), internalNote) {
			t.Fatalf("the internal note was sent: %+v", m)
		}
	}
	for _, b := range body {
		if s := string(mustJSON(t, b)); strings.Contains(s, internalNote) {
			t.Fatalf("the internal note is shown: %s", s)
		}
	}
}

func recipients(ms []notify.Message) []uuid.UUID {
	var out []uuid.UUID
	for _, m := range ms {
		out = append(out, *m.UserID)
	}
	slices.SortFunc(out, uuid.UUID.Compare)
	return out
}

func idsOf(as []authz.Actor) []uuid.UUID {
	var out []uuid.UUID
	for _, a := range as {
		out = append(out, a.UserID)
	}
	slices.SortFunc(out, uuid.UUID.Compare)
	return out
}

// TestSuspension_TellsTheOrgAdmins (BE-252, Q-111): suspending an org of any
// kind and reactivating it tell its current admins once each, in-app (a fixed
// text) and by e-mail, under at-least-once delivery. The suspension's e-mail
// carries the reason written for the org, never the internal note. A plain
// member, a former admin and an admin whose account is suspended or erased
// are told nothing.
func TestSuspension_TellsTheOrgAdmins(t *testing.T) {
	t.Parallel()
	for kind, plain := range map[orgs.Kind]authz.MemberRole{
		orgs.KindCompany: authz.MemberRecruiter, orgs.KindClub: authz.MemberMember, orgs.KindUniversity: authz.MemberCareerStaff,
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			id, admins := e.activeOrg(t, kind, "Askı Kurumu")
			role := admins[len(admins)-1].Memberships[0].Role
			former, blocked, erased := e.member(t, id, role), e.member(t, id, role), e.member(t, id, role)
			e.account(e.member(t, id, plain), former, blocked, erased)
			e.users.setStatus(blocked.UserID, identity.StatusSuspended)
			e.users.setStatus(erased.UserID, identity.StatusErased)
			rows, err := e.store.MembershipsOfUser(ctx, former.UserID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("former admin = %+v, %v", rows, err)
			}
			if _, err := e.store.EndMember(ctx, id, rows[0].ID, e.clk.Now(), orgs.EndLeft); err != nil {
				t.Fatal(err)
			}

			v := e.suspend(t, id)
			evs := eventsOf[domainevent.OrgSuspensionChanged](t, e, domainevent.TopicOrgSuspensionChanged)
			if len(evs) != 1 || evs[0].OrgID != id || evs[0].OrgKind != string(kind) || evs[0].Outcome != domainevent.OrgSuspended ||
				v.Org.SuspendedAt == nil || !evs[0].At.Equal(*v.Org.SuspendedAt) {
				t.Fatalf("org.suspension_changed = %+v", evs)
			}
			e.deliver(t, domainevent.TopicOrgSuspensionChanged)
			e.deliver(t, domainevent.TopicOrgSuspensionChanged)
			inApp, mails := e.sentOf("orgs.org_suspended", notify.ChannelInApp), e.sentOf("orgs.org_suspended", notify.ChannelEmail)
			if want := idsOf(admins); !slices.Equal(recipients(inApp), want) || !slices.Equal(recipients(mails), want) {
				t.Fatalf("told in-app %v, by e-mail %v; want %v each", recipients(inApp), recipients(mails), want)
			}
			for _, m := range inApp {
				if m.LinkPath != notify.OrgLink(id) || len(m.Data) != 1 || m.Data["org_id"] != id.String() {
					t.Fatalf("in-app %+v", m)
				}
			}
			for _, m := range mails {
				if m.Data["reason"] != orgReason || m.Data["org_name"] != "Askı Kurumu" ||
					m.Data["link"] != "https://app.koro.test/orgs/"+id.String() || m.ToEmail != m.UserID.String()+"@kurum.example.test" {
					t.Fatalf("e-mail %+v", m)
				}
			}
			// The trail keeps the note as before and says only whether the org got a reason.
			rec := e.audit.OfOutcome(authz.OrgsOrgSuspend, audit.Success)
			if len(rec) != 1 || rec[0].Reason != internalNote || rec[0].Metadata["org_reason_given"] != true ||
				strings.Contains(string(mustJSON(t, rec[0].Metadata)), orgReason) {
				t.Fatalf("audit = %+v", rec)
			}

			back := e.reactivate(t, id)
			if back.Org.SuspendedAt != nil || back.Org.SuspensionReason != nil {
				t.Fatalf("reactivated org = %+v", back.Org)
			}
			e.deliver(t, domainevent.TopicOrgSuspensionChanged)
			e.deliver(t, domainevent.TopicOrgSuspensionChanged)
			for _, ch := range []notify.Channel{notify.ChannelInApp, notify.ChannelEmail} {
				if got := e.sentOf("orgs.org_reactivated", ch); !slices.Equal(recipients(got), idsOf(admins)) {
					t.Fatalf("reactivation on %s told %v", ch, recipients(got))
				}
			}
			if n := len(e.mailer.messages()); n != 4*len(admins) {
				t.Fatalf("%d messages, want %d", n, 4*len(admins))
			}
			e.noLeak(t, orgs.ToOrgDTO(v), orgs.ToPublicDTO(v))
		})
	}
}

// TestSuspension_WithoutOrgReason (BE-252): a client that sends only reason
// (from before the field) still suspends; the org is told without a reason
// and the internal note never takes its place.
func TestSuspension_WithoutOrgReason(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, admins := e.activeOrg(t, orgs.KindClub, "Gerekçesiz Kulüp")
	v, err := e.svc.AdminSuspendOrg(t.Context(), pad(t), id, orgs.Suspension{Reason: internalNote}, proof(goodPassword))
	if err != nil || v.Org.SuspendedAt == nil || v.Org.SuspensionReason != nil {
		t.Fatalf("suspended = %+v, %v", v.Org, err)
	}
	e.deliver(t, domainevent.TopicOrgSuspensionChanged)
	mails := e.sentOf("orgs.org_suspended", notify.ChannelEmail)
	if len(mails) != 1 || mails[0].Data["reason"] != "" {
		t.Fatalf("e-mails = %+v", mails)
	}
	if rec := e.audit.OfOutcome(authz.OrgsOrgSuspend, audit.Success); rec[0].Metadata["org_reason_given"] != false {
		t.Fatalf("audit = %+v", rec)
	}
	cur, err := e.svc.GetOrg(t.Context(), admins[0], id)
	if err != nil {
		t.Fatal(err)
	}
	e.noLeak(t, orgs.ToOrgDTO(v), orgs.ToPublicDTO(cur))
}

// TestSuspension_TaxRejectionIsToldOnce (BE-252): the rejection of a tax
// identifier suspends the company and has its own notice; no suspension
// notice follows. A late event of an earlier suspension does not speak of
// this one. Its reactivation is told like any other.
func TestSuspension_TaxRejectionIsToldOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v, owner, _ := e.flaggedCompany(t, "Reddedilen Askı")
	id := v.Org.ID
	e.account(owner)
	first := e.suspend(t, id) // an earlier suspension, its task still waiting
	e.reactivate(t, id)
	e.clk.Advance(time.Hour)
	const why = "VKN şirket unvanıyla eşleşmiyor"
	got, err := e.svc.AdminRejectTaxIDChange(t.Context(), pad(t), id, e.adminETag(t, id), why, proof(goodPassword))
	if err != nil || got.Org.SuspendedAt == nil || got.Org.SuspendedAt.Equal(*first.Org.SuspendedAt) || got.Org.SuspensionReason != nil {
		t.Fatalf("rejected = %+v, %v", got.Org, err)
	}
	if n := len(eventsOf[domainevent.OrgSuspensionChanged](t, e, domainevent.TopicOrgSuspensionChanged)); n != 2 {
		t.Fatalf("%d org.suspension_changed, want the first suspension's two", n)
	}
	e.deliver(t, domainevent.TopicOrgSuspensionChanged)
	e.deliver(t, domainevent.TopicOrgReviewDecided)
	if n := len(e.sentOf("orgs.tax_id_rejected", notify.ChannelEmail)); n != 1 {
		t.Fatalf("%d rejection e-mails", n)
	}
	for _, tmpl := range []string{"orgs.org_suspended", "orgs.org_reactivated"} {
		if n := len(e.sentOf(tmpl, notify.ChannelEmail)) + len(e.sentOf(tmpl, notify.ChannelInApp)); n != 0 {
			t.Fatalf("%d %s notices beside the rejection's", n, tmpl)
		}
	}
	e.reactivate(t, id)
	e.deliver(t, domainevent.TopicOrgSuspensionChanged)
	// Both reactivations are told now: the org is active again when they run.
	if n := len(e.sentOf("orgs.org_suspended", notify.ChannelEmail)); n != 0 {
		t.Fatalf("%d suspension e-mails after the reactivation", n)
	}
	if len(e.sentOf("orgs.org_reactivated", notify.ChannelEmail)) == 0 {
		t.Fatal("the reactivation was not told")
	}
}

// TestSuspension_StaleEvents (BE-252): a suspension that ended before its
// task ran is not told; a closed org's neither; an unknown outcome never
// retries and an unknown org is skipped.
func TestSuspension_StaleEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _ := e.activeOrg(t, orgs.KindClub, "Kısa Askı")
	e.suspend(t, id)
	e.reactivate(t, id)
	e.deliver(t, domainevent.TopicOrgSuspensionChanged)
	if n := len(e.sentOf("orgs.org_suspended", notify.ChannelInApp)); n != 0 {
		t.Fatalf("%d notices of an ended suspension", n)
	}

	e2 := newEnv(t)
	id2, _ := e2.activeOrg(t, orgs.KindClub, "Kapanan Kulüp")
	e2.suspend(t, id2)
	if _, err := e2.svc.CloseOrg(t.Context(), pad(t), id2, "Faaliyet bitti", proof(goodPassword)); err != nil {
		t.Fatal(err)
	}
	if o, err := e2.store.GetOrg(t.Context(), id2); err != nil || o.SuspendedAt != nil || o.SuspensionReason != nil {
		t.Fatalf("a closed org keeps its suspension: %+v, %v", o, err)
	}
	e2.deliver(t, domainevent.TopicOrgSuspensionChanged)
	if n := len(e2.mailer.messages()); n != 0 {
		t.Fatalf("%d notices for a closed org", n)
	}
	err := e2.publish(t, domainevent.OrgSuspensionChanged{OrgID: id2, OrgKind: "club", Outcome: "maybe", At: t0})
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("unknown outcome: %v", err)
	}
	if err := e2.publish(t, domainevent.OrgSuspensionChanged{OrgID: uuid.NewV7(), OrgKind: "club", Outcome: domainevent.OrgSuspended,
		At: t0}); err != nil {
		t.Fatalf("unknown org: %v", err)
	}
}

// TestSuspension_ReasonShownToEditors (BE-252): while the suspension lasts
// the org's admins and platform admins read its time and the reason written
// for the org; members without the role, outsiders, other staff and the
// admin list never do.
func TestSuspension_ReasonShownToEditors(t *testing.T) {
	t.Parallel()
	for kind, plain := range map[orgs.Kind]authz.MemberRole{
		orgs.KindCompany: authz.MemberRecruiter, orgs.KindClub: authz.MemberMember, orgs.KindUniversity: authz.MemberCareerStaff,
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id, admins := e.activeOrg(t, kind, "Gerekçeli Kurum")
			member := e.member(t, id, plain)
			read := func(a authz.Actor) orgs.OrgPublicDTO {
				t.Helper()
				v, err := e.svc.GetOrg(t.Context(), a, id)
				if err != nil {
					t.Fatal(err)
				}
				return orgs.ToPublicDTO(v)
			}
			if d := orgs.ToOrgDTO(e.suspend(t, id)); d.SuspensionReason != orgReason || d.SuspendedAt == nil {
				t.Fatalf("OrgDTO = %+v", d)
			}
			for _, a := range append(slices.Clone(admins), pad(t)) {
				if d := read(a); d.SuspensionReason != orgReason || d.SuspendedAt == nil || !d.SuspendedAt.Equal(t0) {
					t.Fatalf("an editor reads %+v", d)
				}
			}
			for name, a := range map[string]authz.Actor{"member": member, "outsider": user(), "anonymous": authz.Anonymous(),
				"moderator": persona(t, "moderator"), "support": persona(t, "support"),
				"a platform admin who is a plain member": as(pad(t), id, kind, plain)} {
				if b := string(mustJSON(t, read(a))); strings.Contains(b, "suspension_reason") || strings.Contains(b, "suspended_at") {
					t.Fatalf("%s reads the suspension: %s", name, b)
				}
			}
			page, err := e.svc.AdminListOrgs(t.Context(), pad(t), orgs.AdminQuery{Kind: kind})
			if err != nil || len(page.Items) != 1 || strings.Contains(string(mustJSON(t, orgs.ToAdminDTO(page.Items[0]))), orgReason) {
				t.Fatalf("admin list = %+v, %v", page.Items, err)
			}
			e.reactivate(t, id)
			if d := read(admins[0]); d.SuspendedAt != nil || d.SuspensionReason != "" {
				t.Fatalf("after the reactivation = %+v", d)
			}
		})
	}
}

// TestSuspension_OrgReasonIsChecked (BE-252): org_reason is optional, 3–500
// characters trimmed (422 at its own field, before the proof), and part of
// the idempotent request.
func TestSuspension_OrgReasonIsChecked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _ := e.activeOrg(t, orgs.KindClub, "Denetlenen Kulüp")
	for _, bad := range []string{"  ab ", "   ", strings.Repeat("ğ", 501)} {
		calls := e.reauth.calls
		_, err := e.svc.AdminSuspendOrg(t.Context(), pad(t), id, orgs.Suspension{Reason: internalNote, OrgReason: bad}, proof(goodPassword))
		problemtest.WantErr(t, err, problem.ErrValidation)
		if p, ok := errors.AsType[*problem.Error](err); !ok || len(p.Fields()) != 1 || p.Fields()[0].Location != "body.org_reason" || e.reauth.calls != calls {
			t.Fatalf("%q: %+v, proofs %d → %d", bad, err, calls, e.reauth.calls)
		}
	}
	v, err := e.svc.AdminSuspendOrg(t.Context(), pad(t), id, orgs.Suspension{Reason: internalNote, OrgReason: "  " + orgReason + " "},
		proof(goodPassword))
	if err != nil || v.Org.SuspensionReason == nil || *v.Org.SuspensionReason != orgReason {
		t.Fatalf("trimmed = %+v, %v", v.Org, err)
	}
}

// TestHTTP_AdminSuspendOrg (BE-252): the body's org_reason reaches the org and
// reason does not; the same Idempotency-Key with another org_reason is
// another request, with the same one a replay that tells nobody twice.
func TestHTTP_AdminSuspendOrg(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, _ := e.activeOrg(t, orgs.KindClub, "HTTP Kulübü")
	app := newHTTP(t, e)
	path := "/api/v1/admin/orgs/" + id.String() + "/suspend"
	hdr := map[string]string{"Idempotency-Key": uuid.NewV7().String()}
	body := func(why string) string {
		return `{"reason":"` + internalNote + `","org_reason":"` + why + `","reauth":{"password":"` + goodPassword + `"}}`
	}
	for range 2 {
		rec := call(t, app, "platform_admin", http.MethodPost, path, body(orgReason), hdr)
		var d orgs.OrgDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &d); rec.Code != http.StatusOK || err != nil || d.SuspensionReason != orgReason ||
			strings.Contains(rec.Body.String(), internalNote) {
			t.Fatalf("suspend = %d %s, %v", rec.Code, rec.Body, err)
		}
	}
	if rec := call(t, app, "platform_admin", http.MethodPost, path, body("Başka bir gerekçe"), hdr); rec.Code < 400 ||
		!strings.Contains(rec.Body.String(), idempotency.ErrKeyReused.Code()) {
		t.Fatalf("the key with another org_reason = %d %s", rec.Code, rec.Body)
	}
	if n := len(eventsOf[domainevent.OrgSuspensionChanged](t, e, domainevent.TopicOrgSuspensionChanged)); n != 1 {
		t.Fatalf("%d events after a replay", n)
	}
}

// TestSuspension_Templates (BE-252): the suspension's e-mail shows the reason
// (escaped in HTML) in both locales and reads well without one; the in-app
// texts are fixed; neither template may be switched off.
func TestSuspension_Templates(t *testing.T) {
	t.Parallel()
	tpl, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	data := func(why string) notify.RenderInput {
		return notify.RenderInput{Data: map[string]any{"name": "Ayşe", "org_name": "Örnek Kulübü", "reason": why,
			"link": "https://app.koro.test/orgs/x"}}
	}
	for loc, label := range map[string]string{"tr": "Gerekçe:", "en": "Reason:"} {
		r, err := tpl.Render("orgs.org_suspended", loc, data("Yanlış <b>bilgi</b>"))
		if err != nil || !strings.Contains(r.Text, label+" Yanlış <b>bilgi</b>") || !strings.Contains(r.HTML, "Yanlış &lt;b&gt;bilgi&lt;/b&gt;") ||
			!strings.Contains(r.Text, "https://app.koro.test/orgs/x") || strings.Contains(r.Subject, "bilgi") {
			t.Fatalf("%s: %+v, %v", loc, r, err)
		}
		none, err := tpl.Render("orgs.org_suspended", loc, data(""))
		if err != nil || strings.Contains(none.Text+none.HTML, label) {
			t.Fatalf("%s without a reason: %+v, %v", loc, none, err)
		}
		if back, err := tpl.Render("orgs.org_reactivated", loc, data("")); err != nil || !strings.Contains(back.Text, "Örnek Kulübü") {
			t.Fatalf("%s: %+v, %v", loc, back, err)
		}
		for _, name := range []string{"orgs.org_suspended", "orgs.org_reactivated"} {
			if n, ok := tpl.Notice(name, loc); !ok || n.Body == "" || n.Title == "" || strings.Contains(n.Title+n.Body, "{{") {
				t.Fatalf("%s %s notice = %+v, %v", name, loc, n, ok)
			}
		}
	}
}
