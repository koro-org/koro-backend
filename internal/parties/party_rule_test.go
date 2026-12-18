package parties_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/files"
	"koro/internal/identity"
	"koro/internal/parties"
)

// refusal is one staff decision a party asks for.
type refusal struct {
	act  authz.Action
	want audit.Event
	call func(ctx context.Context, a authz.Actor) error
}

// refuses runs rs as party: each is refused and recorded, and no proof is
// ever asked for.
func (e *env) refuses(t *testing.T, party authz.Actor, rs ...refusal) {
	t.Helper()
	asked := len(e.reauth.calls)
	for _, r := range rs {
		audittest.RefusesParty(t, e.audit, r.act, party, r.want, r.call)
	}
	if len(e.reauth.calls) != asked {
		t.Fatal("a party was asked for a proof")
	}
}

// TestBankAccount_PartyIsNoEye (BE-229, Q-77; T-445): a finance admin who
// belongs to the payee's club, or to the university that is its legal party,
// is neither eye of its bank account: no admin submission, no verification,
// approval, rejection or revocation, and neither its IBAN nor the evidence
// that shows it (403 forbidden before the proof, recorded as denied under
// the org they belong to). The club's own submission stays open to a
// club_admin who is staff, as the club's (two other eyes follow).
func TestBankAccount_PartyIsNoEye(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	fin := actor(t, "finance_admin")
	uniIn := foundationInput(vknC)
	uniIn.OrgID = ptr(org("uni_a"))
	own, err := e.svc.AdminCreateParty(ctxOf(t, fin), fin, uniIn) // the university pays its club's money out itself
	if err != nil {
		t.Fatal(err)
	}
	e.verify(t, own.Party.ID)
	py, err := e.svc.AdminCreatePayee(ctxOf(t, fin), fin, parties.PayeeInput{LegalPartyID: own.Party.ID, OrgID: org("club_a")})
	if err != nil {
		t.Fatal(err)
	}
	payee := py.Payee.ID
	waiting := e.orgSubmit(t, payee, ibanA).Account.ID
	// The contract of the other modules' party rules (BE-254): both orgs.
	if orgs, err := e.payees().StakeholderOrgs(t.Context(), payee); err != nil || !slices.Equal(orgs, []uuid.UUID{org("club_a"), org("uni_a")}) {
		t.Fatalf("StakeholderOrgs = %v, %v; want the club and the university", orgs, err)
	}
	if _, err := e.payees().StakeholderOrgs(t.Context(), uuid.NewV7()); !errors.Is(err, parties.ErrNotFound) {
		t.Fatalf("StakeholderOrgs of an unknown payee: %v", err)
	}
	// The same of a list, in one read (BE-258); an unknown payee is left out.
	if m, err := e.payees().StakeholdersOf(t.Context(), []uuid.UUID{payee, uuid.NewV7()}); err != nil || len(m) != 1 ||
		!slices.Equal(m[payee], []uuid.UUID{org("club_a"), org("uni_a")}) {
		t.Fatalf("StakeholdersOf = %v, %v; want the club and the university", m, err)
	}
	// All the money of a seller org (BE-256); a closed payee takes none any more.
	gone := parties.LegalParty{ID: uuid.NewV7(), Kind: parties.KindPayee, LegalType: parties.LegalUniversity, Title: "Eski Üniversite",
		OrgID: ptr(org("uni_b")), VATStatus: parties.VATUnknown, Status: parties.StatusPendingVerification}
	if _, err := e.store.InsertParty(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	e.store.LinkPayee(uuid.NewV7(), org("club_a"), gone.ID, "closed")
	for seller, want := range map[uuid.UUID][]uuid.UUID{org("club_a"): {org("club_a"), org("uni_a")}, org("club_b"): {org("club_b")}} {
		if orgs, err := e.payees().SellerStakeholders(t.Context(), seller); err != nil || !slices.Equal(orgs, want) {
			t.Fatalf("SellerStakeholders(%s) = %v, %v; want %v", seller, orgs, err, want)
		}
	}

	for _, side := range []struct {
		org  string
		role authz.MemberRole
	}{{"club_a", authz.MemberMember}, {"uni_a", authz.MemberCareerStaff}} {
		party, scope := authztest.Join(fin, side.org, side.role), org(side.org)
		ev := func(id *uuid.UUID) audit.Event {
			return audit.Event{OrgID: &scope, ResourceType: authz.TypeBankAccount, ResourceID: id, Metadata: map[string]any{"payee_id": payee.String()}}
		}
		submit := refusal{authz.PartiesBankAccountSubmit, ev(nil), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminSubmitBankAccount(ctx, a, payee, e.accountInput(t, ibanB, "finance_admin"), identity.ReauthProof{})
			return err
		}}
		e.refuses(t, party, submit,
			refusal{authz.PartiesBankAccountVerify, ev(&waiting), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminVerifyBankAccount(ctx, a, waiting, parties.VerifyInput{HolderMatchesParty: true, EvidenceOK: true})
				return err
			}},
			refusal{authz.PartiesBankAccountApprove, ev(&waiting), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminApproveBankAccount(ctx, a, waiting, identity.ReauthProof{})
				return err
			}},
			refusal{authz.PartiesBankAccountReject, ev(&waiting), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminRejectBankAccount(ctx, a, waiting, "Belge okunmuyor")
				return err
			}},
			refusal{authz.PartiesBankAccountRevoke, ev(&waiting), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminRevokeBankAccount(ctx, a, waiting, "Hesap kapandı", identity.ReauthProof{})
				return err
			}},
			refusal{authz.PartiesIbanReveal, ev(&waiting), func(ctx context.Context, a authz.Actor) error {
				number, err := e.svc.AdminRevealBankAccountIBAN(ctx, a, waiting, "Dekontla karşılaştırma")
				if number != "" {
					t.Errorf("the IBAN left: %q", number)
				}
				return err
			}},
			refusal{authz.PartiesBankAccountList, ev(&waiting), func(ctx context.Context, a authz.Actor) error {
				link, err := e.svc.AdminDownloadBankAccountEvidence(ctx, a, waiting)
				if link.URL != "" {
					t.Errorf("the evidence left: %q", link.URL)
				}
				return err
			}})
		// The queue stays readable (BE-208): nothing in it is masked away.
		q, err := e.svc.AdminListBankAccounts(ctxOf(t, party), party, parties.BankAccountQuery{})
		if err != nil || len(q.Items) != 1 {
			t.Fatalf("the queue of a party = %d, %v", len(q.Items), err)
		}
		// It says that the evidence is not theirs (BE-258), as the download did.
		if v := q.Items[0]; v.EvidenceDownloadable || v.EvidenceState != files.StateClean {
			t.Errorf("the evidence in a party's queue: downloadable %v, %s", v.EvidenceDownloadable, v.EvidenceState)
		}
	}
	// The university's finance admin is no member of the club: on the club's
	// surface they would submit as staff, the first eye. Refused there too.
	uniFin := authztest.Join(fin, "uni_a", authz.MemberCareerStaff)
	e.refuses(t, uniFin, refusal{authz.PartiesBankAccountSubmit, audit.Event{OrgID: ptr(org("uni_a")), ResourceType: authz.TypeBankAccount,
		Metadata: map[string]any{"payee_id": payee.String()}}, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.SubmitPayeeBankAccount(ctx, a, org("club_a"), payee, e.accountInput(t, ibanB, "finance_admin"), identity.ReauthProof{})
		return err
	}})
	// Anyone else is told the download's answer: served, then not (the file).
	downloadable := func(want bool) {
		t.Helper()
		_, err := e.svc.AdminDownloadBankAccountEvidence(ctxOf(t, fin), fin, waiting)
		q, qerr := e.svc.AdminListBankAccounts(ctxOf(t, fin), fin, parties.BankAccountQuery{})
		if qerr != nil || len(q.Items) != 1 || q.Items[0].EvidenceDownloadable != want || (err == nil) != want {
			t.Errorf("downloadable for finance = %+v, %v (download: %v); want %v", q.Items, qerr, err, want)
		}
	}
	downloadable(true)
	e.infected(e.account(t, waiting).EvidenceFileID)
	downloadable(false)
	e.refuses(t, uniFin, refusal{authz.PartiesBankAccountSubmit, audit.Event{OrgID: ptr(org("uni_a")), ResourceType: authz.TypeBankAccount,
		ResourceID: &waiting, Metadata: map[string]any{"payee_id": payee.String()}}, func(ctx context.Context, a authz.Actor) error {
		next := e.files.addPurpose(files.PurposeBankAccountEvidence, a.UserID, nil)
		_, err := e.svc.ReplaceBankAccountEvidence(ctx, a, org("club_a"), payee, waiting, next, identity.ReauthProof{})
		return err
	}})
	if got := e.account(t, waiting); got.Status != parties.AccountPendingVerification {
		t.Fatalf("after the refusals the account is %s", got.Status)
	}

	// Two people of neither org are its eyes.
	if _, err := e.svc.AdminRejectBankAccount(ctxOf(t, fin), fin, waiting, "Belge okunmuyor"); err != nil {
		t.Fatal(err)
	}
	clubAdmin := authztest.Join(fin, "club_a", authz.MemberClubAdmin)
	b, err := e.svc.SubmitPayeeBankAccount(ctxOf(t, clubAdmin), clubAdmin, org("club_a"), payee, e.accountInput(t, ibanB, "finance_admin"), proof())
	if err != nil || b.Account.Status != parties.AccountPendingVerification || b.Account.SubmittedByAdmin {
		t.Fatalf("the club's submission by its club_admin = %+v, %v", b.Account, err)
	}
	if _, err := e.verifyAccount(t, "finance_admin_2", b.Account.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.approveAccount(t, "platform_admin", b.Account.ID); err != nil {
		t.Fatal(err)
	}
}

// account reads a bank account row.
func (e *env) account(t *testing.T, id uuid.UUID) parties.BankAccount {
	t.Helper()
	b, err := e.store.GetBankAccount(t.Context(), id, false)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestLegalParty_PartyDecidesNothing (BE-229): staff who belong to an org
// paid through a foundation, or to the org a party is, neither change nor
// verify the party, its documents or its payees, on the admin surface nor
// as staff on another club's surface; a foundation's refusal carries no org
// (its records have none), a payee's the club's.
func TestLegalParty_PartyDecidesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	fin, pad := actor(t, "finance_admin"), actor(t, "platform_admin")
	clubA, clubB, uni := org("club_a"), org("club_b"), org("uni_a")
	py := e.payee(t, vknC)
	foundation := py.Payee.LegalPartyID
	second, err := e.svc.AdminCreatePayee(ctxOf(t, fin), fin, parties.PayeeInput{LegalPartyID: foundation, OrgID: clubB})
	if err != nil {
		t.Fatal(err)
	}
	upload := func(a authz.Actor) uuid.UUID { return e.files.add(a.UserID, nil) }
	doc, err := e.svc.AdminUploadDocument(ctxOf(t, fin), fin, foundation, parties.DocumentInput{Kind: parties.DocOther, FileID: upload(fin)})
	if err != nil {
		t.Fatal(err)
	}
	party := authztest.Join(pad, "club_a", authz.MemberMember)
	onParty := func(op string) audit.Event {
		return audit.Event{ResourceType: authz.TypeLegalParty, ResourceID: &foundation, Metadata: map[string]any{"operation": op}}
	}
	onPayee := func(org uuid.UUID, id *uuid.UUID, op string) audit.Event {
		return audit.Event{OrgID: &org, ResourceType: authz.TypePayee, ResourceID: id, Metadata: map[string]any{"operation": op}}
	}
	title := "Yeni Unvan Vakfı"
	e.refuses(t, party,
		refusal{authz.PartiesLegalPartyUpdate, onParty("update"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminUpdateParty(ctx, a, foundation, "", parties.PartyPatch{Title: &title})
			return err
		}},
		refusal{authz.PartiesLegalPartyVerify, onParty("verify"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminVerifyParty(ctx, a, foundation, parties.Decision{Decision: parties.StatusRejected, Note: "Eksik"})
			return err
		}},
		refusal{authz.PartiesLegalPartyVerify, onParty("ownership_correction"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminCorrectOwnership(ctx, a, foundation, parties.OwnershipCorrection{Reason: "Vergi numarası başkasının", EvidenceFileID: upload(a)})
			return err
		}},
		refusal{authz.PartiesDocumentUpload, onParty("upload_document"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminUploadDocument(ctx, a, foundation, parties.DocumentInput{Kind: parties.DocOther, FileID: upload(a)})
			return err
		}},
		refusal{authz.PartiesDocumentUpload, onParty("replace_document"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminReplaceDocumentFile(ctx, a, doc.ID, upload(a))
			return err
		}},
		refusal{authz.PartiesDocumentVerify, audit.Event{ResourceType: authz.TypeLegalPartyDocument, ResourceID: &doc.ID,
			Metadata: map[string]any{"legal_party_id": foundation.String()}}, func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminVerifyDocument(ctx, a, doc.ID)
			return err
		}},
		// As staff on the other club's surface: the same foundation.
		refusal{authz.PartiesLegalPartyUpdate, onParty("update"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.UpdateOrgParty(ctx, a, clubB, foundation, "", parties.PartyPatch{Title: &title})
			return err
		}},
		refusal{authz.PartiesDocumentUpload, onParty("upload_document"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.UploadDocument(ctx, a, clubB, foundation, parties.DocumentInput{Kind: parties.DocOther, FileID: upload(a)})
			return err
		}},
		refusal{authz.PartiesDocumentUpload, onParty("replace_document"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.ReplaceDocumentFile(ctx, a, clubB, foundation, doc.ID, upload(a))
			return err
		}},
		// Its own club's payees.
		refusal{authz.PartiesPayeeManage, onPayee(clubA, &py.Payee.ID, "update"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminUpdatePayee(ctx, a, py.Payee.ID, py.ETag, parties.PayeePatch{Status: ptr(parties.PayeeSuspended)})
			return err
		}},
		refusal{authz.PartiesPayeeVerify, onPayee(clubA, &py.Payee.ID, "verify"), func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminVerifyPayee(ctx, a, py.Payee.ID, py.ETag)
			return err
		}})
	other := e.verify(t, e.foundationOnly(t, vknD).Party.ID).Party.ID
	uniParty := foundationInput(vknA)
	uniParty.OrgID = &uni
	e.refuses(t, party, refusal{authz.PartiesPayeeManage, onPayee(clubA, nil, "create"), func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.AdminCreatePayee(ctx, a, parties.PayeeInput{LegalPartyID: other, OrgID: clubA})
		return err
	}})
	e.refuses(t, authztest.Join(pad, "uni_a", authz.MemberCareerStaff), refusal{authz.PartiesLegalPartyCreate,
		audit.Event{OrgID: &uni, ResourceType: authz.TypeLegalParty, Metadata: map[string]any{"operation": "create"}},
		func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminCreateParty(ctx, a, uniParty)
			return err
		}})

	// The other club's payee names neither club A nor its university: open.
	if _, err := e.svc.AdminVerifyPayee(ctxOf(t, party), party, second.Payee.ID, second.ETag); err != nil {
		t.Fatalf("a member of club A verifies club B's payee: %v", err)
	}
	if _, err := e.svc.AdminVerifyDocument(ctxOf(t, pad), pad, doc.ID); err != nil {
		t.Fatalf("staff of no org of the foundation verify its document: %v", err)
	}
	// A closed payee ends the stake: the foundation is club A's no more.
	cur, err := e.svc.AdminUpdatePayee(ctxOf(t, pad), pad, py.Payee.ID, py.ETag, parties.PayeePatch{Status: ptr(parties.PayeeClosed)})
	if err != nil || cur.Payee.Status != parties.PayeeClosed {
		t.Fatalf("close = %+v, %v", cur.Payee, err)
	}
	if got, err := e.store.PayeeOrgs(t.Context(), foundation); err != nil || !slices.Equal(got, []uuid.UUID{clubB}) {
		t.Fatalf("PayeeOrgs = %v, %v", got, err)
	}
	if _, err := e.svc.AdminUploadDocument(ctxOf(t, party), party, foundation, parties.DocumentInput{Kind: parties.DocOther, FileID: upload(party)}); err != nil {
		t.Fatalf("after the payee closed: %v", err)
	}
}

// stakesOf answers StakeholderOrgs from a map and counts the reads.
type stakesOf struct {
	m     map[uuid.UUID][]uuid.UUID
	reads int
}

func (f *stakesOf) StakeholderOrgs(_ context.Context, payee uuid.UUID) ([]uuid.UUID, error) {
	f.reads++
	orgs, ok := f.m[payee]
	if !ok {
		return nil, parties.ErrNotFound
	}
	return orgs, nil
}

// TestSaleOrgs (BE-256): the selling side of sales is every seller and the
// orgs its payee's money lands in, each payee read once; a sale without a
// payee (Koro's own) needs no read; an unknown payee, or payees that are not
// wired, is an error and never an empty side.
func TestSaleOrgs(t *testing.T) {
	t.Parallel()
	club, uni, koro, payee, unknown := org("club_a"), org("uni_a"), org("koro_platform"), uuid.NewV7(), uuid.NewV7()
	f := &stakesOf{m: map[uuid.UUID][]uuid.UUID{payee: {club, uni}}}
	paid, own := parties.Sale{SellerOrgID: club, PayeeID: &payee}, parties.Sale{SellerOrgID: koro}
	got, err := parties.SaleOrgs(t.Context(), f, paid, own, paid)
	if err != nil || f.reads != 1 || !slices.Equal(got, []uuid.UUID{club, uni, koro}) {
		t.Fatalf("SaleOrgs = %v, %v after %d reads; want the club, the university and Koro", got, err, f.reads)
	}
	if got, err := parties.SaleOrgs(t.Context(), nil, own); err != nil || !slices.Equal(got, []uuid.UUID{koro}) {
		t.Errorf("Koro's own sale = %v, %v", got, err)
	}
	if _, err := parties.SaleOrgs(t.Context(), nil, paid); !errors.Is(err, parties.ErrUnavailable) {
		t.Errorf("without the payees = %v, want 503", err)
	}
	if _, err := parties.SaleOrgs(t.Context(), f, parties.Sale{SellerOrgID: club, PayeeID: &unknown}); !errors.Is(err, parties.ErrNotFound) {
		t.Errorf("an unknown payee = %v", err)
	}
}
