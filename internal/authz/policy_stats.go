package authz

// TypeStatsPublic is the public summary (BE-232:
// stats.public_summary.read): no org, no Attrs. Declared by the stats
// policy.
const TypeStatsPublic = "stats_public"

// statsPolicy is the policy of the stats module (03 §5.23; BE-163): the
// read-only panel summaries of SR §8. Only tickets of the stats module
// edit this file (BE-001 R5).
//
//	stats.platform.read    platform_admin (admin surface)
//	stats.club.read        S: club_admin of the club; platform_admin (not on a sensitive club)
//	stats.company.read     S: company_member (recruiter), company_admin/owner; platform_admin
//	stats.university.read  S: university_rep, career_staff; platform_admin
//	stats.queues.read      every platform role (admin surface; BE-196)
//	stats.home.read        S: the panel roles of the three panels above on the org; platform_admin
//	                       (not on a sensitive club) (BE-234, k38)
//	stats.public_summary.read  P (everyone, anonymous included; BE-232)
//
// Resources (03 §3.5): the org panels pass the TypeOrg resource of the
// path's org (org_kind, org_status) and, for the club panel, Attrs
// sensitive. The org surface is visible to the org's active members (a
// member without the role gets 403) and to every platform role (403
// unless platform_admin); everyone else gets 404 (03 §3.6). A sensitive
// club's panel is visible to its members only (Y2: its member figures are
// membership data; platform staff get 404, like the member list, k4). The
// platform panel and the queue sizes are the admin surface (03 §7.2-3):
// 403 without the role. The queue sizes are open to every platform role:
// each counter is gated again by its queue's own list action (k37), so the
// action only says "may ask which of the queues it works are how long".
// The org panels' home page (stats.home.read, k38) is any panel role's on
// its org, whatever the org's kind: the roles are kind-bound, so a club's
// home is its club_admin's, a company's its recruiter's, company_admin's and
// owner's, a university's its university_rep's and career_staff's; it
// takes the club panel's visibility (a sensitive club's home is its
// members' only, Y2). Each figure of the home page is gated again by the
// list action of the module that owns it (the rule of BE-192, k37).
// MFA follows from the role paths (k-mfa: uni, cma, pad; not cla, cmm,
// career_staff).
func statsPolicy() Policy {
	return Policy{
		Types: map[string][]string{TypeStatsPublic: nil},
		Visible: func(a Actor, act Action, r Resource) bool {
			switch act {
			case StatsPublicSummaryRead:
				return r.Type == TypeStatsPublic
			case StatsPlatformRead, StatsQueuesRead:
				return r.Type == TypeAdminSurface && AdminSurfaceVisible(a)
			case StatsClubRead, StatsHomeRead:
				if r.Type != TypeOrg {
					return false
				}
				if r.Flag(AttrSensitive) {
					return r.OrgID != nil && a.MemberOf(*r.OrgID) // Y2: no staff
				}
				return OrgSurfaceVisible(a, r.OrgID)
			case StatsCompanyRead, StatsUniversityRead:
				return r.Type == TypeOrg && OrgSurfaceVisible(a, r.OrgID)
			}
			return false
		},
		Grants: func(a Actor, act Action, r Resource) []Grant {
			pad := Grant{Role: RolePlatformAdmin}
			switch act {
			case StatsPlatformRead:
				return []Grant{pad}
			case StatsPublicSummaryRead:
				return []Grant{{Role: RolePublic}}
			case StatsQueuesRead: // k37: every platform role; the counters are gated again
				return []Grant{{Role: RoleModerator}, {Role: RoleSupport}, {Role: RoleDPO}, pad,
					{Role: RoleFinanceAdmin}, {Role: RoleTalentAuditor}}
			default:
			}
			var gs []Grant
			if (act != StatsClubRead && act != StatsHomeRead) || !r.Flag(AttrSensitive) { // Y2: no staff on a sensitive club
				gs = append(gs, pad)
			}
			if r.OrgID == nil {
				return gs
			}
			org := *r.OrgID
			home := act == StatsHomeRead // k38: every panel role of the org, whatever its kind
			if !home && act != StatsClubRead && act != StatsCompanyRead && act != StatsUniversityRead {
				return nil
			}
			if (home || act == StatsClubRead) && a.HasOrgRole(org, MemberClubAdmin) {
				gs = append(gs, Grant{Role: RoleClubAdmin})
			}
			if home || act == StatsCompanyRead {
				if a.HasOrgRole(org, MemberRecruiter) {
					gs = append(gs, Grant{Role: RoleCompanyMember})
				}
				if a.HasOrgRole(org, MemberCompanyAdmin, MemberCompanyOwner) {
					gs = append(gs, Grant{Role: RoleCompanyAdmin})
				}
			}
			if home || act == StatsUniversityRead {
				if a.HasOrgRole(org, MemberUniversityRep) {
					gs = append(gs, Grant{Role: RoleUniversityRep})
				}
				if a.HasOrgRole(org, MemberCareerStaff) {
					gs = append(gs, Grant{Role: RoleCareerStaff})
				}
			}
			return asMember(a, r, gs) // BE-214: a member reads its org's panel as a member
		},
	}
}
