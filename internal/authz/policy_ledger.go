package authz

// ledgerPolicy is the policy of the ledger module (03 §5.17). Only tickets of
// the ledger module edit this file (BE-001 R5). Written by BE-039 (the
// journal); BE-044 adds the payee balance and the payout flow:
//
//	ledger.journal.list        admin surface: pad, fin
//	ledger.balance.read        org surface (payee): cla S, uni S; pad, fin
//	                           (admin surface: pad, fin; a payee's open receivable lines, BE-129)
//	ledger.payable.list        admin surface: fin
//	ledger.payout.list / read  org surface (payout): cla S, uni S; pad, fin
//	                           (admin surface: pad, fin)
//	ledger.payout.create       admin surface: fin
//	ledger.payout.approve      on the payout: fin·4·R (never its creator: the core four-eyes
//	                           table; R is the service's, 03 §6.2). The core table demands
//	                           created_by on every resource of this action, so the service's
//	                           "403 before reading" gate of adminApprovePayout is
//	                           ledger.payout.read on the admin surface.
//	ledger.payout.mark_paid    admin surface: fin (any finance admin; the receipt and the bank
//	ledger.payout.mark_failed  reference are the service's)
//	ledger.payout.cancel       admin surface: fin
//	ledger.iban.reveal         admin surface: pad, fin (BE-129: a payout's full IBAN snapshot;
//	                           the access reason and the audit record are the service's)
//
// Resources: admin_surface (the /admin operations: 403 without a platform
// role before anything is read; 03 §3.2, §7.2-3), payee (OrgID = the org
// of the path: the balance) and payout (OrgID = the seller org; Attrs
// status, created_by — empty on the org's collection).
//
// The party rule (BE-229, Q-77; impartial): a finance or platform admin who
// belongs to the payee's org, or to the org its money lands in, neither
// creates nor approves a payout of it (no eye), records nothing on it
// (mark_paid, mark_failed, cancel) and does not see its IBAN (403
// forbidden). The service asks a second time, on the payout or on the
// admin surface naming those orgs (DecisionResource). The receipt of a paid
// payout, which may show that IBAN, follows the same rule on both surfaces
// (BE-248, BE-254): ledger.payout.read on the payout naming those orgs.
//
// Org surface (03 §3.6 "Payee, banka hesabı, payout, hakediş bakiyesi"):
// visible to the org's active members (403 without a role) and to every
// platform role; anyone else gets 404. k-cs: the uni column is
// university_rep, never career_staff. MFA follows from the role paths
// (k-mfa: uni, pad, fin).
func ledgerPolicy() Policy {
	return Policy{
		Visible: func(a Actor, act Action, r Resource) bool {
			switch r.Type {
			case TypeAdminSurface:
				switch act {
				case LedgerBalanceRead, LedgerJournalList, LedgerPayableList, LedgerPayoutList, LedgerPayoutRead, LedgerPayoutCreate,
					LedgerPayoutMarkPaid, LedgerPayoutMarkFailed, LedgerPayoutCancel, LedgerIbanReveal:
					return AdminSurfaceVisible(a)
				}
			case TypePayee:
				return act == LedgerBalanceRead && OrgSurfaceVisible(a, r.OrgID)
			case TypePayout:
				switch act {
				case LedgerPayoutList, LedgerPayoutRead:
					return r.OrgID != nil && OrgSurfaceVisible(a, r.OrgID)
				case LedgerPayoutApprove:
					return a.HasAnyPlatformRole()
				}
			}
			return false
		},
		Grants: func(a Actor, act Action, r Resource) []Grant {
			staff := []Grant{{Role: RolePlatformAdmin}, {Role: RoleFinanceAdmin}}
			fin := []Grant{{Role: RoleFinanceAdmin}}
			switch r.Type {
			case TypeAdminSurface:
				switch act {
				case LedgerBalanceRead, LedgerJournalList, LedgerPayoutList, LedgerPayoutRead, LedgerIbanReveal:
					return impartial(a, r, staff)
				case LedgerPayableList, LedgerPayoutCreate, LedgerPayoutMarkPaid, LedgerPayoutMarkFailed, LedgerPayoutCancel:
					return impartial(a, r, fin)
				}
			case TypePayee:
				if act == LedgerBalanceRead {
					return asMember(a, r, orgSellerGrants(a, r, staff))
				}
			case TypePayout:
				switch act {
				case LedgerPayoutApprove:
					// The eyes: the core table refuses the payout's creator.
					return impartial(a, r, fin)
				case LedgerPayoutList, LedgerPayoutRead:
					// BE-214: a member as a member; BE-254: the other orgs r may name.
					return impartial(a, r, asMember(a, r, orgSellerGrants(a, r, staff)))
				}
			}
			return nil
		},
	}
}

// orgSellerGrants are the seller cells of the ledger's org surface (03
// §5.17 S: the club admin of the club, the university rep of the
// university; k-cs) plus the staff.
func orgSellerGrants(a Actor, r Resource, staff []Grant) []Grant {
	if r.OrgID == nil {
		return nil
	}
	gs := staff
	if a.HasOrgRole(*r.OrgID, MemberClubAdmin) {
		gs = append(gs, Grant{Role: RoleClubAdmin})
	}
	if a.HasOrgRole(*r.OrgID, MemberUniversityRep) {
		gs = append(gs, Grant{Role: RoleUniversityRep})
	}
	return gs
}
