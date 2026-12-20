package authz_test

import (
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
)

// pipelineItem is the Resource of a follow-up record (03 §5.26; H-27): the
// company and the creator as owner, Attrs stage.
func pipelineItem(org string, owner uuid.UUID) authz.Resource {
	id := authztest.ID(org)
	return authz.Resource{Type: authz.TypePipelineItem, ID: uuid.NewV7(), OrgID: &id, OwnerUserID: &owner,
		Attrs: map[string]string{authz.AttrPipelineStage: "interested"}}
}

// pipelineNote is the Resource of a note: the company and the author.
func pipelineNote(org string, author uuid.UUID) authz.Resource {
	id := authztest.ID(org)
	return authz.Resource{Type: authz.TypePipelineNote, ID: uuid.NewV7(), OrgID: &id, OwnerUserID: &author}
}

// TestPipelinePolicy_CompanyOnly pins 03 §5.26: on a company's records the
// recruiter (cmm) and the company_admin/owner (cma) are S, every platform
// role sees the surface and gets 403 (no cell, not even break-glass: K11),
// members of a club on the club's path get 403 and everyone else 404 (the
// counterpart club never learns of a record).
func TestPipelinePolicy_CompanyOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	forbidden, notFound := authz.ErrForbidden, authz.ErrNotFound
	staff := map[string]error{
		"anonymous": forbidden, "moderator": forbidden, "support": forbidden, "dpo": forbidden,
		"platform_admin": forbidden, "finance_admin": forbidden, "talent_auditor": forbidden,
	}
	with := func(extra map[string]error) map[string]error {
		out := map[string]error{}
		for k, v := range staff {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	nobody := uuid.Nil()
	for _, tc := range []struct {
		org  string
		want map[string]error
	}{
		{"company_a", with(map[string]error{"company_member": nil, "company_admin": nil})},
		{"company_b", with(map[string]error{"other_company_member": nil})},
		{"club_a", with(map[string]error{"club_member": forbidden, "club_admin": forbidden})},
	} {
		for _, act := range []authz.Action{authz.PipelineCalendarRead, authz.PipelineItemList, authz.PipelineItemRead,
			authz.PipelineItemCreate, authz.PipelineItemUpdate, authz.PipelineNoteCreate, authz.PipelineItemExport} {
			for _, p := range authztest.Personas() {
				want, ok := tc.want[p.Name]
				if !ok {
					want = notFound
				}
				wantErr(t, authz.Can(ctx, p.Actor, act, pipelineItem(tc.org, nobody)), want, false)
			}
		}
	}
	owner, ok := authztest.Get("company_owner_a")
	if !ok {
		t.Fatal("no company_owner_a helper")
	}
	wantErr(t, authz.Can(ctx, owner.Actor, authz.PipelineItemUpdate, pipelineItem("company_a", nobody)), nil, false)
}

// TestPipelinePolicy_RecruiterDeletesItsOwn pins the O cells of 03 §5.26:
// the recruiter deletes the records it opened and the notes it wrote (403
// otherwise), the company_admin any; outsiders 404, staff 403.
func TestPipelinePolicy_RecruiterDeletesItsOwn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cmm, _ := authztest.Get("company_member")
	cma, _ := authztest.Get("company_admin")
	other, _ := authztest.Get("other_company_member")
	pad, _ := authztest.Get("platform_admin")
	clubAdmin, _ := authztest.Get("club_admin")
	for _, tc := range []struct {
		act authz.Action
		res func(org string, owner uuid.UUID) authz.Resource
	}{
		{authz.PipelineItemDelete, pipelineItem},
		{authz.PipelineNoteDelete, pipelineNote},
	} {
		own, theirs := tc.res("company_a", cmm.User()), tc.res("company_a", cma.User())
		wantErr(t, authz.Can(ctx, cmm.Actor, tc.act, own), nil, false)
		wantErr(t, authz.Can(ctx, cmm.Actor, tc.act, theirs), authz.ErrForbidden, false)
		wantErr(t, authz.Can(ctx, cmm.Actor, tc.act, tc.res("company_a", uuid.Nil())), authz.ErrForbidden, false)
		wantErr(t, authz.Can(ctx, cma.Actor, tc.act, own), nil, false)
		wantErr(t, authz.Can(ctx, cma.Actor, tc.act, theirs), nil, false)
		wantErr(t, authz.Can(ctx, other.Actor, tc.act, own), authz.ErrNotFound, false)
		wantErr(t, authz.Can(ctx, clubAdmin.Actor, tc.act, own), authz.ErrNotFound, false)
		wantErr(t, authz.Can(ctx, pad.Actor, tc.act, own), authz.ErrForbidden, false)
		// The recruiter's own record on another company's path is not its.
		wantErr(t, authz.Can(ctx, cmm.Actor, tc.act, tc.res("company_b", cmm.User())), authz.ErrNotFound, false)
	}
	// The types do not mix: a note action on a record and the reverse.
	wantErr(t, authz.Can(ctx, cma.Actor, authz.PipelineNoteDelete, pipelineItem("company_a", cma.User())), authz.ErrNotFound, false)
	wantErr(t, authz.Can(ctx, cma.Actor, authz.PipelineItemRead, pipelineNote("company_a", cma.User())), authz.ErrNotFound, false)
	// The stage is a mandatory Attrs key of a record (H-27).
	noStage := pipelineItem("company_a", cma.User())
	delete(noStage.Attrs, authz.AttrPipelineStage)
	wantErr(t, authz.Can(ctx, cma.Actor, authz.PipelineItemRead, noStage), authz.ErrForbidden, true)
}
