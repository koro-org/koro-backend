package authz_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
)

// boundDecisions are the staff decisions the party rule of BE-229 binds
// (Q-77, T-445): money, ownership and rights, and the IBANs shown for them.
// The service asks each of them on the record once it is read.
var boundDecisions = []authz.Action{
	// payouts: the first eye, the second, what records the transfer, the IBAN
	authz.LedgerPayoutCreate, authz.LedgerPayoutApprove, authz.LedgerPayoutMarkPaid, authz.LedgerPayoutMarkFailed,
	authz.LedgerPayoutCancel, authz.LedgerIbanReveal,
	// the receipt of a payout on the seller's own surface (BE-254)
	authz.LedgerPayoutRead,
	// bank accounts: the first eye (an admin's submission, the verification),
	// the second, the IBAN and the evidence that shows it (bank_account.list)
	authz.PartiesBankAccountSubmit, authz.PartiesBankAccountVerify, authz.PartiesBankAccountApprove,
	authz.PartiesBankAccountReject, authz.PartiesBankAccountRevoke, authz.PartiesBankAccountList, authz.PartiesIbanReveal,
	// who is paid: legal parties, their documents, payees
	authz.PartiesLegalPartyCreate, authz.PartiesLegalPartyUpdate, authz.PartiesLegalPartyVerify, authz.PartiesDocumentUpload,
	authz.PartiesDocumentVerify, authz.PartiesPayeeManage, authz.PartiesPayeeVerify,
	// refund requests and refunds, both eyes
	authz.PaymentsRefundRequestReview, authz.PaymentsRefundRequestAccept, authz.PaymentsRefundRequestReject,
	authz.PaymentsRefundCreate, authz.PaymentsRefundApprove, authz.PaymentsRefundReject, authz.PaymentsRefundComplete,
	authz.PaymentsRefundCancel, authz.PaymentsRefundMarkFailed,
	// the evidence of a refund request (BE-254)
	authz.PaymentsRefundRequestReadEvidence,
	// money of an order or a debt; the receipt of a transfer that paid one
	authz.PaymentsTransferMatch, authz.PaymentsTransferCreate, authz.PaymentsTransferRead, authz.PaymentsIbanReveal,
	authz.PaymentsReceivableCreate, authz.PaymentsReceivableApprove, authz.PaymentsReceivableReject,
	// orders
	authz.OrdersOrderCancel, authz.OrdersLineMarkFulfilled, authz.OrdersLineResolveDispute,
	// invoices, both eyes
	authz.BillingInvoiceUpload, authz.BillingInvoiceVerify, authz.BillingInvoiceCancel,
	// offerings and the commission of one seller
	authz.CatalogOfferingDecide, authz.CatalogPolicyManage,
	// a club's ownership, a company's rights
	authz.DirectoryClubClaimDecide, authz.EntitlementsEntitlementGrant, authz.EntitlementsEntitlementRevoke,
}

// earlierPartyRules are the staff writes with a party rule of their own:
// the org decisions (BE-208, BE-212), moderation (BE-183, BE-194) and one
// org's own content (BE-214, ownResourceSurface).
var earlierPartyRules = []authz.Action{
	authz.OrgsOrgVerify, authz.OrgsOrgSuspend, authz.FeedReportResolve, authz.FeedPostModerate, authz.FeedOrgModerate,
	authz.DirectoryClubUpdate, authz.EventsEventUpdate, authz.EventsEventCancel, authz.CatalogOfferingCancel,
}

// unboundWrites are the staff writes without a party rule, with the reason.
// A new staff write fails TestDecisionParty_EveryStaffDecision until it is
// here or bound.
var unboundWrites = func() map[authz.Action]string {
	const (
		noOrg    = "names no org: the platform's own configuration, catalogue or records"
		person   = "is about a person, not an org (Y6 and the four eyes bind it)"
		read     = "a search by POST: queues and details stay readable to a party (BE-208)"
		content  = "collected content in the public catalogue: no money, ownership or right; the club's own admin may publish it"
		classify = "a club's reference data or KVKK classification: no money, ownership or right (T-456)"
		koro     = "Koro's own collection account"
		unpaid   = "a transfer that pays no order: nobody's money yet, it goes back to its sender"
	)
	return map[authz.Action]string{
		authz.AuditChainVerify: noOrg, authz.BillingIntegrationManage: noOrg, authz.CatalogServiceManage: noOrg,
		authz.ConsentNoticeManage: noOrg, authz.ConsentPurposeManage: noOrg, authz.DirectorySkillManage: noOrg,
		authz.EventsLintRuleManage: noOrg, authz.KvkkBreachManage: noOrg, authz.KvkkRetentionPolicyUpdate: noOrg,
		authz.KvkkSubprocessorManage: noOrg, authz.NotifySuppressionManage: noOrg, authz.TalentConfigManage: noOrg,
		authz.DirectoryClubCreate: "the club does not exist yet: it has no members",

		authz.IdentityEduVerificationReview: person, authz.IdentityPlatformRoleGrant: person, authz.IdentityPlatformRoleRevoke: person,
		authz.IdentityUserResetMfa: person, authz.IdentityUserRevokeSessions: person, authz.IdentityUserSuspend: person,
		authz.KvkkDsrApprove: person, authz.KvkkDsrComplete: person, authz.KvkkDsrCreateAdmin: person, authz.KvkkDsrReject: person,
		authz.KvkkDsrUpdate: person, authz.TalentNeutralizationManage: person, authz.TalentReversalCreate: person,

		authz.AuditEventList: read, authz.IdentityUserSearch: read, authz.PartiesLegalPartyRead: read, authz.PartiesPayeeList: read,
		authz.PaymentsTransferList: read,

		authz.IngestImportedEventModerate: content, authz.IngestImportedEventDelete: content, authz.IngestSourceCreate: content,
		authz.IngestSourceUpdate: content, authz.IngestSourceRun: content,

		authz.DirectoryClubSetSensitivity: classify, authz.DirectoryUniversityManage: classify, authz.IngestImportedClubReview: classify,

		authz.PaymentsCollectionAccountCreate: koro, authz.PaymentsCollectionAccountApprove: koro, authz.PaymentsCollectionAccountRetire: koro,
		authz.PaymentsTransferIgnore: unpaid, authz.PaymentsTransferMarkReturned: unpaid,

		authz.FilesUploadCreate: "an upload decides nothing: the operation that attaches it is bound",
	}
}()

// ibanReads are the operations that read an IBAN in full, or download a
// document of the money that may show one: no writes, but the actions that
// gate them are bound like them. downloadInvoicePdf (BE-254) shares its
// action with the invoice, which stays readable: its resource is bound
// instead (TestBillingPolicy_PDFParty).
var ibanReads = []string{"adminRevealPayoutIban", "adminRevealBankAccountIban", "adminDownloadBankAccountEvidence",
	"adminRevealRefundIban", "adminRevealIncomingTransferIban", "adminDownloadIncomingTransferReceipt",
	"downloadOrgPayoutReceipt", "downloadRefundRequestEvidence"}

// partySides are the ways a resource names a party of a decision: as its
// org, or as the org of its other side.
var partySides = []string{"", authz.AttrPartyOrgIDs, authz.AttrOrderLineSellerOrgID, authz.AttrOrderSellerOrgIDs, "recipient_org_id"}

// decisionResources are partyResources of another org, and the admin
// surface, naming org on one side: "" as the resource's own org.
func decisionResources(org uuid.UUID, kind authz.OrgKind, side string) []authz.Resource {
	other, owner := authztest.ID("party_other_side"), authztest.ID("party_first_eye")
	out := append(partyResources(other, kind), authz.DecisionResource(authztest.ID("party_record"), other))
	for i := range out {
		out[i].Attrs = maps.Clone(out[i].Attrs)
		out[i].OwnerUserID = &owner // a claimant, a target user: never the decider
		if side != "" {
			out[i].Attrs[side] = strings.TrimPrefix(out[i].Attrs[side]+","+org.String(), ",")
			continue
		}
		if out[i].Type == authz.TypeAdminSurface {
			out[i].Attrs[authz.AttrPartyOrgIDs] = org.String()
			continue
		}
		id := org
		out[i].OrgID = &id
	}
	return out
}

// TestDecisionParty_EveryStaffDecision (BE-229, Q-77; T-445) scans the
// OpenAPI spec: every write outside the org surface on which a platform
// role holds a cell, and every read of a full IBAN, is bound by a party rule
// or stands in unboundWrites with the reason. On the bound ones a staff
// member with every platform role who belongs to an org the resource names
// (each role of each org kind, on either side) holds no platform role's
// path and exactly the paths of the same person without the platform
// roles; the service records the refusal (PartyRefused).
func TestDecisionParty_EveryStaffDecision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	outsider := staffWith()
	org := authztest.ID("party_org")

	staffCell := map[authz.Action]bool{}
	scan := specActions(t, func(method, surface, id string) bool {
		return surface != "org" && method != "get" || slices.Contains(ibanReads, id)
	})
	for _, act := range scan {
		for _, kind := range []authz.OrgKind{authz.OrgClub, authz.OrgCompany} {
			for _, r := range decisionResources(org, kind, "") {
				if authz.Can(ctx, outsider, act, r) == nil && slices.ContainsFunc(authz.PolicyGrants(outsider, act, r), authz.StaffPath) {
					staffCell[act] = true
				}
			}
		}
	}
	known := map[authz.Action]string{}
	for _, list := range []struct {
		name string
		acts []authz.Action
	}{{"boundDecisions", boundDecisions}, {"earlierPartyRules", earlierPartyRules}, {"unboundWrites", slices.Collect(maps.Keys(unboundWrites))}} {
		for _, act := range list.acts {
			if known[act] != "" {
				t.Errorf("%s is in %s and %s", act, known[act], list.name)
			}
			known[act] = list.name
			if !staffCell[act] {
				t.Errorf("%s (%s) is no staff write of the spec: drop it", act, list.name)
			}
		}
	}
	for _, act := range slices.Sorted(maps.Keys(staffCell)) {
		if known[act] == "" {
			t.Errorf("%s: a new staff write: bind it (impartial and audit.CanDecide) or give the reason in unboundWrites", act)
		}
	}

	paths := func(gs []authz.Grant, staff bool) []string {
		var out []string
		for _, g := range gs {
			if authz.StaffPath(g) == staff {
				out = append(out, string(g.Role))
			}
		}
		slices.Sort(out)
		return out
	}
	refused := map[authz.Action]bool{}
	broken := map[authz.Action]string{}
	for kind, roles := range partyRoles {
		for _, side := range partySides {
			for _, r := range decisionResources(org, kind, side) {
				for _, act := range boundDecisions {
					for _, role := range roles {
						party := staffWith(authz.Membership{OrgID: org, OrgKind: kind, Role: role})
						member := party
						member.PlatformRoles = nil
						got := authz.PolicyGrants(party, act, r)
						if staff, own, want := paths(got, true), paths(got, false), paths(authz.PolicyGrants(member, act, r), false); (len(staff) > 0 || !slices.Equal(own, want)) && broken[act] == "" {
							broken[act] = fmt.Sprintf("%s of a %s named by %q of %s: staff paths %v, member paths %v (want %v)", role, kind, side, r.Type, staff, own, want)
						}
						if err := authz.Can(ctx, party, act, r); authz.Can(ctx, outsider, act, r) == nil && authz.PartyRefused(ctx, party, act, r, err) {
							refused[act] = true
						}
					}
				}
			}
		}
	}
	for _, act := range boundDecisions {
		if broken[act] != "" {
			t.Errorf("%s: a platform staff member who is %s", act, broken[act])
		}
		if !refused[act] {
			t.Errorf("%s refuses no party", act)
		}
	}
}

// TestDecisionParty_PlatformOrgIsNoParty (BE-229, as BE-214): the platform
// org's members are the staff themselves, so a decision on its own records
// (its offering, the sale of its line, a refund of it) is open to them.
func TestDecisionParty_PlatformOrgIsNoParty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	platform := authztest.ID("platform_org")
	staff := staffWith(authz.Membership{OrgID: platform, OrgKind: authz.OrgPlatform, Role: authz.MemberStaff})
	outsider := staffWith()
	for _, side := range partySides {
		for _, r := range decisionResources(platform, authz.OrgPlatform, side) {
			if org, party := authz.PartyOf(staff, r); party {
				t.Fatalf("%s: the platform org %s is a party", r.Type, org)
			}
			for _, act := range boundDecisions {
				if got, want := authz.Can(ctx, staff, act, r), authz.Can(ctx, outsider, act, r); (got == nil) != (want == nil) {
					t.Fatalf("%s on %s: %v, want %v", act, r.Type, got, want)
				}
			}
		}
	}
}

// TestDecisionParty_Answers pins the answers on one record of each kind: a
// party is refused 403 forbidden on either side, before the four eyes; the
// same person outside is not; a four-eyes refusal of somebody who is no
// party stays authz.four_eyes_violation and is no party refusal; the
// buyer's admin who is staff too still cancels the order as the buyer, and
// the seller's club_admin marks the line; a recruiter does neither; the
// university that approves an offering is no party to it.
func TestDecisionParty_Answers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	buyer, seller, uni := authztest.ID("company_a"), authztest.ID("club_a"), authztest.ID("uni_a")
	fin, pad := persona(t, "finance_admin"), persona(t, "platform_admin")
	in := func(a authz.Actor, org uuid.UUID, kind authz.OrgKind, role authz.MemberRole) authz.Actor {
		a.Memberships = []authz.Membership{{OrgID: org, OrgKind: kind, Role: role}}
		return a
	}
	buyerFin := in(fin, buyer, authz.OrgCompany, authz.MemberRecruiter)
	sellerFin := in(fin, seller, authz.OrgClub, authz.MemberMember)
	first := authztest.ID("finance_admin_2")
	refund := paymentsRefund(first)
	request := refundRequestOf("company_a", "club_a", authztest.ID("company_admin"))
	line := authz.Resource{Type: authz.TypeOrderLine, ID: authztest.ID("line"), OrgID: &buyer,
		Attrs: map[string]string{authz.AttrStatus: "disputed", authz.AttrOrderLineSellerOrgID: seller.String()}}
	order := authz.Resource{Type: authz.TypeOrder, ID: authztest.ID("order"), OrgID: &buyer,
		Attrs: map[string]string{authz.AttrStatus: "awaiting_payment", authz.AttrOrderSellerOrgIDs: uni.String() + "," + seller.String()}}
	// A payout of the club whose money lands in the university's account.
	payout := payoutOf("paid", "finance_admin_2")
	payout.Attrs[authz.AttrPartyOrgIDs] = authz.PartyOrgIDs(seller, uni)
	// Records of the club's money that land in the university's account (BE-256).
	into := func(r authz.Resource) authz.Resource {
		r.Attrs = maps.Clone(r.Attrs)
		r.Attrs[authz.AttrPartyOrgIDs] = authz.PartyOrgIDs(seller, uni)
		return r
	}
	uniFin, uniPad := in(fin, uni, authz.OrgUniversity, authz.MemberCareerStaff), in(pad, uni, authz.OrgUniversity, authz.MemberUniversityRep)
	debt := authz.Resource{Type: authz.TypeReceivableCollection, ID: authztest.ID("collection"), OrgID: &seller, Attrs: map[string]string{
		authz.AttrStatus: "requested", authz.AttrRequestedBy: first.String()}}
	own := into(debt)
	own.Attrs[authz.AttrRequestedBy] = fin.UserID.String()
	invoice := authz.Resource{Type: authz.TypeInvoice, ID: authztest.ID("invoice"), OrgID: &seller, Attrs: map[string]string{
		"recipient_org_id": buyer.String(), "issuing_mode": "seller_uploaded", authz.AttrUploadedBy: first.String()}}
	offering := authz.Resource{Type: authz.TypeOffering, ID: authztest.ID("offering"), OrgID: &seller, Attrs: map[string]string{
		authz.AttrStatus: "pending_approval", "university_id": uni.String(), "seller_kind": "club", authz.AttrOfferingPublished: "false",
		authz.AttrOfferingUniversityOrg: uni.String(), authz.AttrOfferingUniversityReview: "false", authz.AttrCreatedBy: first.String()}}
	if err := authz.Can(ctx, fin, authz.PaymentsReceivableApprove, debt); !errors.Is(err, authz.ErrForbidden) {
		t.Errorf("a collection that names no selling side = %v, want it refused (fail closed)", err)
	}
	cases := []struct {
		name  string
		a     authz.Actor
		act   authz.Action
		r     authz.Resource
		want  error
		party bool
	}{
		{"refund: outsider", fin, authz.PaymentsRefundApprove, refund, nil, false},
		{"refund: the buyer's recruiter", buyerFin, authz.PaymentsRefundApprove, refund, authz.ErrForbidden, true},
		{"refund: the seller's member", sellerFin, authz.PaymentsRefundApprove, refund, authz.ErrForbidden, true},
		{"refund: its requester", fin, authz.PaymentsRefundApprove, paymentsRefund(fin.UserID), authz.ErrFourEyes, false},
		{"refund: its requester, a party too", buyerFin, authz.PaymentsRefundApprove, paymentsRefund(fin.UserID), authz.ErrForbidden, true},
		{"refund: a platform admin, no cell either way", in(pad, buyer, authz.OrgCompany, authz.MemberRecruiter),
			authz.PaymentsRefundApprove, refund, authz.ErrForbidden, false},
		{"refund request: the seller's member", sellerFin, authz.PaymentsRefundRequestReject, request, authz.ErrForbidden, true},
		{"dispute: the seller's member", sellerFin, authz.OrdersLineResolveDispute, line, authz.ErrForbidden, true},
		{"cancel: the buyer's recruiter", buyerFin, authz.OrdersOrderCancel, order, authz.ErrForbidden, true},
		{"cancel: the second seller's member", sellerFin, authz.OrdersOrderCancel, order, authz.ErrForbidden, true},
		{"cancel: the buyer's admin, as the buyer", in(fin, buyer, authz.OrgCompany, authz.MemberCompanyAdmin),
			authz.OrdersOrderCancel, order, nil, false},
		{"mark: the seller's admin, as the seller", in(pad, seller, authz.OrgClub, authz.MemberClubAdmin),
			authz.OrdersLineMarkFulfilled, line, nil, false},
		{"mark: the buyer's recruiter", in(pad, buyer, authz.OrgCompany, authz.MemberRecruiter),
			authz.OrdersLineMarkFulfilled, line, authz.ErrForbidden, true},
		{"offering: the seller's member", in(pad, seller, authz.OrgClub, authz.MemberMember),
			authz.CatalogOfferingDecide, offering, authz.ErrForbidden, true},
		{"offering: the university's rep", in(pad, uni, authz.OrgUniversity, authz.MemberUniversityRep),
			authz.CatalogOfferingDecide, offering, nil, false},
		{"iban: a party named by the admin surface", sellerFin, authz.LedgerIbanReveal,
			authz.DecisionResource(authztest.ID("payout"), seller), authz.ErrForbidden, true},
		{"receipt: the career staff of the org the money lands in", in(fin, uni, authz.OrgUniversity, authz.MemberCareerStaff),
			authz.LedgerPayoutRead, payout, authz.ErrForbidden, true},
		{"receipt: the rep of the org the money lands in", in(pad, uni, authz.OrgUniversity, authz.MemberUniversityRep),
			authz.LedgerPayoutRead, payout, authz.ErrForbidden, true},
		{"receipt: the seller's admin, as the seller", in(fin, seller, authz.OrgClub, authz.MemberClubAdmin),
			authz.LedgerPayoutRead, payout, nil, false},
		{"receipt: outsider", fin, authz.LedgerPayoutRead, payout, nil, false},
		{"evidence: the buyer's recruiter", buyerFin, authz.PaymentsRefundRequestReadEvidence, request, authz.ErrForbidden, true},
		{"evidence: the seller's admin, as the seller", in(fin, seller, authz.OrgClub, authz.MemberClubAdmin),
			authz.PaymentsRefundRequestReadEvidence, request, nil, false},
		{"refund request: a party still reads it", sellerFin, authz.PaymentsRefundRequestRead, request, nil, false},
		{"debt: the staff of the org whose account pays it", uniFin, authz.PaymentsReceivableApprove, into(debt), authz.ErrForbidden, true},
		{"debt: its requester, a party too", uniFin, authz.PaymentsReceivableApprove, own, authz.ErrForbidden, true},
		{"debt: its requester", fin, authz.PaymentsReceivableApprove, own, authz.ErrFourEyes, false},
		{"debt: outsider", fin, authz.PaymentsReceivableApprove, into(debt), nil, false},
		{"invoice: the staff of its legal party, first eye", uniFin, authz.BillingInvoiceUpload, into(invoice), authz.ErrForbidden, true},
		{"invoice: the staff of its legal party, second eye", uniFin, authz.BillingInvoiceVerify, into(invoice), authz.ErrForbidden, true},
		{"invoice: the seller's admin, as the seller", in(fin, seller, authz.OrgClub, authz.MemberClubAdmin),
			authz.BillingInvoiceUpload, into(invoice), nil, false},
		{"invoice: a legal party without an org", uniFin, authz.BillingInvoiceVerify, invoice, nil, false},
		{"dispute: the rep of the org the money lands in", uniPad, authz.OrdersLineResolveDispute, into(line), authz.ErrForbidden, true},
		{"cancel: the rep of the org the money lands in", uniPad, authz.OrdersOrderCancel, into(order), authz.ErrForbidden, true},
		{"refund request: the staff of the org the money lands in", uniFin, authz.PaymentsRefundRequestAccept, into(request), authz.ErrForbidden, true},
		{"offering: the university its money lands in", uniPad, authz.CatalogOfferingDecide, into(offering), authz.ErrForbidden, true},
		{"iban: the gate names nobody", sellerFin, authz.LedgerIbanReveal, adminSurface, nil, false},
	}
	for _, tc := range cases {
		err := authz.Can(ctx, tc.a, tc.act, tc.r)
		if tc.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
		} else {
			wantErr(t, err, tc.want, false)
		}
		if got := authz.PartyRefused(ctx, tc.a, tc.act, tc.r, err); got != tc.party {
			t.Errorf("%s: PartyRefused = %v, want %v", tc.name, got, tc.party)
		}
	}
}
