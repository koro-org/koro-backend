package students

import (
	"context"
	"errors"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/queue"
)

// Per-company contact sharing (BE-089; user decisions Q-06/T-335 and
// T-345, 2026-10-23). The student shares the e-mail with one company: the
// company of the contact request being accepted (respondMyContactRequest
// share_contact), recorded on that company's level 3 grant
// (profile_access_grants.contact_shared_at). A company sees the e-mail only
// while its grant is active and shares it, the student's contact_info_share
// consent is in force (read at every view, T-237) and the share was given
// under that consent (sharesInForce, the one rule of every view; BE-324).
// The student stops it for one company (unshareMyAccessGrantContact) or
// ends the company's access (revokeMyAccessGrant).
//
// The privacy setting show_contact_on_grant no longer opens the e-mail to
// anyone: it mirrors the contact_info_share consent and is the default of
// the "share my contact" box of the next acceptance (the client pre-ticks
// it; a share turns it on). Turning it on records the consent and shares
// with nobody; turning it off withdraws the consent and stops the sharing
// with every company in the same transaction; a withdrawal recorded
// elsewhere (the consent module) does both through consent.recorded
// (BE-246), with the nightly privacy reconciliation as the backstop
// (BE-104). A share never outlives the consent it was given under: one
// older than the consent in force is seen nowhere, whether or not a task
// has cleared it yet, so a later consent revives none of them.
const (
	// ClearContactSharesTaskName consumes consent.recorded: a
	// contact_info_share withdrawal clears the shares given before it, and
	// the withdrawal of a mirrored consent turns its privacy setting off
	// (BE-246; the name is older).
	ClearContactSharesTaskName = "students.clear_contact_shares"

	// auditContactShare is the audit action of a share given with an
	// acceptance (03 §4.1 format, written in messaging's transaction; not
	// an HTTP action).
	auditContactShare = "students.access_grant.share_contact"
	// contactShareJob is the system actor of a share cleared by a consent
	// withdrawal.
	contactShareJob = "students.contact_shares"
	// reasonConsentWithdrawn is the audit reason of what a withdrawal event
	// turned off or cleared.
	reasonConsentWithdrawn = "consent_withdrawn"
)

// ContactSharing is the per-company contact sharing of messaging's
// acceptance (01 §6.3 "İletişim talebi kabulü", T-335/T-345; BE-089).
type ContactSharing interface {
	// ShareContactWithCompany shares the student a's e-mail with
	// companyOrgID, whose active level 3 grant the acceptance has just
	// given (AccessGrants.Grant), in the transaction carried by ctx
	// (messaging → students is a sync write, 01 §6.3): the acceptance and
	// the sharing commit or roll back together. The contact_info_share
	// consent is recorded with the text the student was shown (proof)
	// unless it is in force; no other company starts seeing the e-mail.
	// A minor never shares (422 students.minor_restricted, 03 k9); a proof
	// that is not the current contact_info_share text is the consent
	// module's 422/409 and nothing is written; no active grant of the
	// company is not found. It does not authorise: messaging decides who
	// answers (messaging.contact_request.respond). requestID is the
	// accepted contact request (audit).
	ShareContactWithCompany(ctx context.Context, a authz.Actor, companyOrgID uuid.UUID, proof ConsentProof,
		channel consent.Channel, requestID uuid.UUID) error
	// ContactSharedSince returns since when each company among
	// companyOrgIDs sees studentID's e-mail: the student's active grants
	// that share it under the contact_info_share consent in force. The
	// others are absent. For the student's own views (the conversation's
	// "you shared your e-mail" line, BE-242); it does not authorise.
	ContactSharedSince(ctx context.Context, studentID uuid.UUID, companyOrgIDs []uuid.UUID) (map[uuid.UUID]time.Time, error)
}

// contactShareService is ContactSharing plus the HTTP use case of the
// sharing (students.Service embeds it).
type contactShareService interface {
	ContactSharing
	// UnshareMyAccessGrantContact is unshareMyAccessGrantContact
	// (students.access_grant.revoke: a partial revocation of the
	// student's own grant): the company stops seeing the e-mail at once;
	// its level 3 access stays. A grant that does not share it changes
	// nothing; another user's grant is 404.
	UnshareMyAccessGrantContact(ctx context.Context, a authz.Actor, grantID uuid.UUID) error
}

var _ contactShareService = (*service)(nil)

// sharesInForce returns, by grant ID, since when each grant of gs shares the
// e-mail with its company now: the one rule behind every view of the
// sharing (sharedEmails, ContactSharedSince, grantViews). The student shared
// it with that company (contact_shared_at) under the contact_info_share
// consent in force: not before that consent began. A share older than a
// withdrawal is therefore closed by the withdrawal itself, not by the task
// that clears it later. A share given at the very moment the consent began
// (both written by one acceptance) counts. Fail closed without the checker.
// One read of the consents for all of gs, none when nothing is shared.
// Whether the grant itself is active is the caller's to know.
func (s *service) sharesInForce(ctx context.Context, gs []AccessGrant) (map[uuid.UUID]time.Time, error) {
	out := map[uuid.UUID]time.Time{}
	var ids []uuid.UUID
	for _, g := range gs {
		if g.ContactSharedAt != nil {
			ids = append(ids, g.StudentUserID)
		}
	}
	since, err := s.consentsSince(ctx, ids, consent.PurposeContactInfoShare)
	if err != nil {
		return nil, err
	}
	for _, g := range gs {
		if began, on := since[g.StudentUserID]; on && g.ContactSharedAt != nil && !g.ContactSharedAt.Before(began) {
			out[g.ID] = g.ContactSharedAt.UTC()
		}
	}
	return out, nil
}

// consentsSince returns the users among ids whose consent for purpose is in
// force and since when (nobody without the checker: fail closed).
func (s *service) consentsSince(ctx context.Context, ids []uuid.UUID, purpose consent.Purpose) (map[uuid.UUID]time.Time, error) {
	if len(ids) == 0 || s.d.Consents == nil {
		return map[uuid.UUID]time.Time{}, nil
	}
	return s.d.Consents.ActiveSince(ctx, ids, purpose)
}

// consentSince is consentsSince of one user: when the consent in force
// began, or on false when none is.
func (s *service) consentSince(ctx context.Context, userID uuid.UUID, purpose consent.Purpose) (began time.Time, on bool, err error) {
	since, err := s.consentsSince(ctx, []uuid.UUID{userID}, purpose)
	began, on = since[userID]
	return began, on, err
}

// clearStaleShares clears, in the caller's transaction and under the
// student's grant lock, the shares of userID that were not given under the
// contact_info_share consent in force: those older than it (sharesInForce's
// rule), or every one when none is in force (on false). It returns them as
// they were.
func (s *service) clearStaleShares(ctx context.Context, userID uuid.UUID, began time.Time, on bool) ([]AccessGrant, error) {
	if !on {
		return s.grants().ClearGrantContacts(ctx, userID, nil)
	}
	return s.grants().ClearGrantContacts(ctx, userID, &began)
}

// ShareContactWithCompany implements ContactSharing. In the caller's
// transaction: the student's grant lock, the company's active grant (none:
// not found), the settings row; the shares given under an earlier consent
// are cleared (this company's too, or the new share would find the old one
// in its place), and when the contact_info_share consent is not in force
// the shown text is recorded; show_contact_on_grant (the consent mirror and
// the default of the next acceptance) is set; the grant's
// contact_shared_at, never before the consent it is given under began (the
// consent may carry another server's clock); the audit record of the
// student's act (org-scoped like the grant itself: the company is the other
// party).
func (s *service) ShareContactWithCompany(ctx context.Context, a authz.Actor, companyOrgID uuid.UUID, proof ConsentProof,
	channel consent.Channel, requestID uuid.UUID,
) error {
	if a.IsMinor {
		return ErrMinorRestricted
	}
	if channel != consent.ChannelMobile {
		channel = consent.ChannelWeb
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, a.UserID); err != nil {
			return err
		}
		g, err := s.grants().ActiveGrant(ctx, a.UserID, companyOrgID)
		if err != nil {
			return err
		}
		pv, err := s.privacy().LockPrivacy(ctx, a.UserID)
		if err != nil {
			return err
		}
		meta := map[string]any{"contact_request_id": requestID.String()}
		began, on, err := s.consentSince(ctx, a.UserID, consent.PurposeContactInfoShare)
		if err != nil {
			return err
		}
		stale, err := s.clearStaleShares(ctx, a.UserID, began, on)
		if err != nil {
			return err
		}
		if err := s.auditUnshares(ctx, a, stale, "consent_renewed"); err != nil {
			return err
		}
		if !on {
			p := proof
			id, err := s.recordConsent(ctx, a, consent.PurposeContactInfoShare, true, &p, channel)
			if err != nil {
				return err
			}
			meta[string(consent.PurposeContactInfoShare)+"_consent_id"] = id.String()
			if began, _, err = s.consentSince(ctx, a.UserID, consent.PurposeContactInfoShare); err != nil {
				return err
			}
		}
		if !pv.ShowContactOnGrant {
			next := pv
			next.ShowContactOnGrant = true
			if _, err := s.privacy().UpdatePrivacy(ctx, next); err != nil {
				return err
			}
			meta["show_contact_on_grant"] = true
		}
		at := s.now()
		if at.Before(began) {
			at = began
		}
		shared, err := s.grants().ShareGrantContact(ctx, g.ID, at)
		if err != nil || (!shared && len(meta) == 1) {
			return err // already shared under the consent in force: nothing to record
		}
		ev := grantEvent(auditContactShare, g, meta)
		return s.d.Audit.Log(ctx, ev.By(a))
	})
}

// ContactSharedSince implements ContactSharing: one read of the grants and,
// when one shares, one of the consent.
func (s *service) ContactSharedSince(ctx context.Context, studentID uuid.UUID, companyOrgIDs []uuid.UUID) (map[uuid.UUID]time.Time, error) {
	gs, err := s.grants().SharedGrantContacts(ctx, studentID, companyOrgIDs)
	if err != nil {
		return nil, err
	}
	shares, err := s.sharesInForce(ctx, gs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]time.Time, len(shares))
	for _, g := range gs {
		if at, ok := shares[g.ID]; ok {
			out[g.CompanyOrgID] = at
		}
	}
	return out, nil
}

// UnshareMyAccessGrantContact implements Service. Order: authz (O on the
// student's own grant, no verification needed: KVKK md. 11 like revoke) →
// in one transaction: the grant lock, the student's grant (another user's
// or unknown: 404), contact_shared_at cleared, the audit record.
func (s *service) UnshareMyAccessGrantContact(ctx context.Context, a authz.Actor, grantID uuid.UUID) error {
	if err := s.canOwnGrants(ctx, a, authz.StudentsAccessGrantRevoke, grantID); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, a.UserID); err != nil {
			return err
		}
		g, err := s.grants().GetGrant(ctx, a.UserID, grantID)
		if err != nil {
			return err
		}
		ok, err := s.grants().UnshareGrantContact(ctx, a.UserID, g.ID)
		if err != nil || !ok {
			return err
		}
		return s.auditUnshares(ctx, a, []AccessGrant{g}, "student")
	})
}

// clearContactShares stops every share of userID in the caller's
// transaction (show_contact_on_grant turned off: the consent is withdrawn
// in the same transaction).
func (s *service) clearContactShares(ctx context.Context, a authz.Actor) error {
	gs, err := s.grants().ClearGrantContacts(ctx, a.UserID, nil)
	if err != nil {
		return err
	}
	return s.auditUnshares(ctx, a, gs, "privacy_setting")
}

// handleConsentRecorded is ClearContactSharesTaskName: a withdrawal of a
// mirrored consent (discovery_profile, contact_info_share) recorded
// anywhere (the consent module's recordMyConsent, the admin and import
// channels, a KVKK erasure; consent writes the event for every purpose
// since BE-104) turns its privacy setting off (BE-246), and a
// contact_info_share withdrawal clears the shares given under the
// withdrawn consent. The views do not wait for the task: they hide the
// student and the e-mail from the withdrawal on, also once the consent is
// given again (sharesInForce). Every other purpose and every grant is
// ignored. No authorisation and no student verification: a lapsed
// student's withdrawal counts too.
//
// Under the student's grant lock (ShareContactWithCompany takes it too),
// then the settings row's (UpdateMyPrivacy): the consent in force now
// decides, not the event. Still not in force: the setting goes off and
// every remaining share is stale — a share is only ever given while the
// consent is in force — including one given concurrently with the
// withdrawal. Given again since: the setting stays as it is, only the
// shares older than the consent in force go and those given under it stay.
// A late or repeated delivery is harmless either way.
func (s *service) handleConsentRecorded(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ConsentRecorded](e)
	if err != nil {
		return queue.Permanent(err)
	}
	purpose := consent.Purpose(p.Purpose)
	which := mirrorFlags{
		discoverable: purpose == consent.PurposeDiscoveryProfile,
		contact:      purpose == consent.PurposeContactInfoShare,
	}
	if which == (mirrorFlags{}) || p.Action != string(consent.Withdrawn) {
		return nil
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, p.UserID); err != nil {
			return err
		}
		cur, err := s.lockStoredPrivacy(ctx, p.UserID)
		if err != nil {
			return err
		}
		// Read under both locks: a consent the student gives again together
		// with the setting or a share is seen here, or waits for this task.
		began, on, err := s.consentSince(ctx, p.UserID, purpose)
		if err != nil {
			return err
		}
		if which.contact {
			gs, err := s.clearStaleShares(ctx, p.UserID, began, on)
			if err != nil {
				return err
			}
			if err := s.auditUnshares(ctx, authz.SystemActor(contactShareJob), gs, reasonConsentWithdrawn); err != nil {
				return err
			}
		}
		if on {
			return nil
		}
		_, err = s.turnOffMirrors(ctx, ClearContactSharesTaskName, reasonConsentWithdrawn, cur, which)
		return err
	})
}

// lockStoredPrivacy locks the settings row of userID, or returns the
// defaults (everything off) when there is none. LockPrivacy alone would
// insert the missing row, and the withdrawals of a KVKK erasure arrive
// after the row is gone: an erased student's settings must not come back.
func (s *service) lockStoredPrivacy(ctx context.Context, userID uuid.UUID) (Privacy, error) {
	p, err := s.privacy().LockStoredPrivacy(ctx, userID)
	if errors.Is(err, ErrNotFound) {
		return defaultPrivacy(userID), nil
	}
	return p, err
}

// auditUnshares writes one audit record per grant that stopped sharing the
// e-mail (students.access_grant.revoke with revoked: contact; org-scoped
// like every grant record).
func (s *service) auditUnshares(ctx context.Context, a authz.Actor, gs []AccessGrant, why string) error {
	for _, g := range gs {
		meta := map[string]any{"revoked": "contact", "by": why}
		if g.ContactSharedAt != nil {
			meta["contact_shared_at"] = g.ContactSharedAt.UTC().Format(time.RFC3339Nano)
		}
		ev := grantEvent(string(authz.StudentsAccessGrantRevoke), g, meta)
		if err := s.d.Audit.Log(ctx, ev.By(a)); err != nil {
			return err
		}
	}
	return nil
}
