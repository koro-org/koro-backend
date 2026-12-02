package authz

// Resource types of the consent module beyond 03 §3.5 (Policy.Types).
const (
	// TypeIYSWebhook is a webhook delivery of an İYS integrator
	// (receiveIYSWebhook; BE-110).
	TypeIYSWebhook = "iys_webhook"
)

// consentPolicy is the policy of the consent module (03 §5.5). Only tickets of
// the consent module edit this file (BE-001 R5). Written by BE-012.
//
//	consent.notice.read        P (everyone, anonymous included)
//	consent.record.create      O for every signed-in user (k12, minors, is a
//	consent.record.list_own    service rule: 422 consent.minor_restricted)
//	consent.record.list_admin  dpo ✓, support B (break-glass reason)
//	consent.notice.manage      dpo · R (re-authentication in the service)
//	consent.purpose.manage     dpo · R
//	consent.iys_webhook.receive P (identity = the secret of the webhook URL
//	                           and the source address, checked by the İYS
//	                           adapter; a session is ignored; BE-110)
//
// MFA follows from the role paths (dpo, support: k-mfa).
//
// Resources (03 §3.5; 06 H-27):
//
//	notice_version  no org, no owner; Attrs status (draft|published|retired):
//	                drafts are visible to an MFA-verified dpo only, so a
//	                missing status hides the notice (safe default)
//	consent_record  OwnerUserID = the data subject (record.create and
//	                list_own: the actor itself; list_admin: the target
//	                user), Attrs access_reason on list_admin
//	admin_surface   consent.purpose.manage
//	iys_webhook     consent.iys_webhook.receive (no attributes)
//
// Visibility (03 §3.6): /me/consents is the actor's own ledger (another
// subject → 404); the /admin operations are the admin surface (visible to
// every user, 403 without the role, 03 §7.2-3).
func consentPolicy() Policy {
	return Policy{
		Types: map[string][]string{TypeIYSWebhook: nil},
		Visible: func(a Actor, act Action, r Resource) bool {
			switch act {
			case ConsentIysWebhookReceive:
				return r.Type == TypeIYSWebhook
			case ConsentNoticeRead:
				if r.Type != TypeNoticeVersion {
					return false
				}
				switch r.Attr(AttrStatus) {
				case "published", "retired":
					return true
				case "draft":
					return a.HasPlatformRole(PlatformDPO) && mfaMet(a, RoleDPO)
				}
				return false
			case ConsentRecordCreate, ConsentRecordListOwn:
				return r.Type == TypeConsentRecord && a.Owns(r)
			case ConsentRecordListAdmin:
				return r.Type == TypeConsentRecord && r.OwnerUserID != nil && AdminSurfaceVisible(a)
			case ConsentNoticeManage:
				return r.Type == TypeNoticeVersion && AdminSurfaceVisible(a)
			case ConsentPurposeManage:
				return r.Type == TypeAdminSurface && AdminSurfaceVisible(a)
			}
			return false
		},
		Grants: func(_ Actor, act Action, _ Resource) []Grant {
			switch act {
			case ConsentNoticeRead, ConsentIysWebhookReceive:
				return []Grant{{Role: RolePublic}}
			case ConsentRecordCreate, ConsentRecordListOwn:
				return []Grant{{Role: RoleSelf}}
			case ConsentRecordListAdmin:
				return []Grant{{Role: RoleDPO}, {Role: RoleSupport, BreakGlass: true}}
			case ConsentNoticeManage, ConsentPurposeManage:
				return []Grant{{Role: RoleDPO}}
			}
			return nil
		},
	}
}
