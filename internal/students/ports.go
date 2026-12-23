package students

import (
	"context"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/directory"
	"koro/internal/files"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/orgs"
)

// AuditLogger is what students needs from audit (L1): every write, every
// consent and visibility change, in the business transaction.
type AuditLogger interface {
	// Log appends an audit event in the transaction carried by ctx.
	//
	// sync-write: audit.Logger.Log
	Log(ctx context.Context, e audit.Event) error
}

// ConsentRecorder records the consents that discoverable and
// show_contact_on_grant mirror, in the privacy update's transaction
// (02 §9.2, 03 k9; 01 §6.3 "students gizlilik ayarı → consent.Recorder").
type ConsentRecorder interface {
	// Record appends one consent row in the transaction carried by ctx.
	//
	// sync-write: consent.Recorder.Record
	Record(ctx context.Context, in consent.RecordInput) (uuid.UUID, error)
}

// ConsentChecker answers which users' consent is in force (consent,
// Checker). consent.recorded turns off a flag whose consent was withdrawn
// through the consent module, the nightly refresh one whose event was
// lost.
type ConsentChecker interface {
	FilterActive(ctx context.Context, userIDs []uuid.UUID, purpose consent.Purpose) ([]uuid.UUID, error)
	// ActiveSince returns the users FilterActive returns, each with when the
	// consent in force began (the first grant after the latest withdrawal):
	// a contact share older than it was given under a withdrawn consent
	// (BE-324).
	ActiveSince(ctx context.Context, userIDs []uuid.UUID, purpose consent.Purpose) (map[uuid.UUID]time.Time, error)
}

// Catalog is what students needs from directory (L6; 01 §4.8): names and
// validation of the reference data and the sensitive flag of clubs.
type Catalog interface {
	// GetUniversity returns a university or directory.ErrNotFound.
	GetUniversity(ctx context.Context, id uuid.UUID) (directory.University, error)
	// GetDepartment returns a department or directory.ErrNotFound.
	GetDepartment(ctx context.Context, id uuid.UUID) (directory.Department, error)
	// SkillsExist returns directory.ErrUnknownSkill unless every id is an
	// active skill.
	SkillsExist(ctx context.Context, ids []uuid.UUID) error
	// SensitiveOrgIDs reports which of orgIDs are sensitive clubs.
	SensitiveOrgIDs(ctx context.Context, orgIDs []uuid.UUID) (map[uuid.UUID]bool, error)
	// TargetableClubCategories returns the category of each club among
	// orgIDs that may become a club_category key (BE-207): not sensitive,
	// of a targetable category; the others have no key.
	TargetableClubCategories(ctx context.Context, orgIDs []uuid.UUID) (map[uuid.UUID]directory.Category, error)
	// GetClub returns the catalog data of a club org or
	// directory.ErrNotFound (an unknown club counts as sensitive where
	// students must decide: the member card, the admin view; T-240).
	GetClub(ctx context.Context, orgID uuid.UUID) (directory.Club, error)
}

// Memberships is what students needs from orgs (L5; 01 §4.7): the active
// memberships of a user (sensitive clubs included) and the active members
// of a club.
type Memberships interface {
	MembershipsOf(ctx context.Context, userID uuid.UUID) ([]authz.Membership, error)
	ActiveMemberIDs(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)
}

// Users is what students needs from identity's user directory (L4): the
// account status and the age of the students (audience eligibility,
// cohorts).
type Users interface {
	// GetMany returns the users of ids that exist.
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]identity.UserSummary, error)
}

// Verifications is identity's student verification (01 §4.6): an active
// verification is a condition of audience eligibility and the source of
// the profile's university.
type Verifications interface {
	ActiveMany(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID]identity.EduVerification, error)
}

// Members is the single membership read of orgs (L5) behind the member
// card (04 §V.4): orgs answers as the caller sees it (orgs.member.read:
// the club's club_admin; 03 k4: a sensitive club's read is audited by
// orgs too). students checks its own action first, so only a club_admin
// of the org ever reaches it.
type Members interface {
	GetMember(ctx context.Context, a authz.Actor, orgID, id uuid.UUID, access orgs.Access) (orgs.MemberView, error)
}

// AdminUsers is identity's account view of the platform staff (L4;
// identity.user.read: support, dpo, platform_admin): the account part of
// the admin student view (04 §V.5). It hides every club membership.
type AdminUsers interface {
	AdminUser(ctx context.Context, a authz.Actor, id uuid.UUID) (identity.AdminUser, error)
}

// DSRs answers whether a data subject request is open and whose it is
// (kvkk, L13: bound at call time by cmd/koro). The dpo reads a student's
// profile only for the subject of an open request (03 k11).
type DSRs interface {
	// OpenSubject returns the data subject of request dsrID as a sees it;
	// ok=false when the request is unknown, closed, of an applicant
	// without an account, or not visible to a.
	OpenSubject(ctx context.Context, a authz.Actor, dsrID uuid.UUID) (subject uuid.UUID, ok bool, err error)
}

// RegistrationSummary is one event registration of a student without its
// answers (04 §V.5 registrations[]).
type RegistrationSummary struct {
	EventID      uuid.UUID
	EventTitle   string
	Status       string
	RegisteredAt time.Time
}

// Registrations is what students needs from events (L8, built after
// students: bound at call time; nil until events provides it).
type Registrations interface {
	// CountInOrg returns how many registrations userID has for the events
	// of orgID (the member card's club_event_registrations_count).
	CountInOrg(ctx context.Context, orgID, userID uuid.UUID) (int, error)
	// SummaryOf returns userID's registrations, newest first, without
	// form answers (the admin view).
	SummaryOf(ctx context.Context, userID uuid.UUID) ([]RegistrationSummary, error)
}

// EventParticipation is one participation of a student a company may
// target (BE-161, Q-39): the event and whether the student was checked in.
type EventParticipation struct {
	EventID  uuid.UUID
	Attended bool
}

// Participations is what students needs from events (L8, built after
// students: bound at call time; nil until events provides it) for the event
// keys of the audience (BE-161, Q-39). Which event is targetable — a
// published or completed public event, neither of a sensitive category nor
// organised by a sensitive club, that started within the last year or has
// yet to start — is events' rule (events.Targeting).
type Participations interface {
	// TargetableParticipations returns, per user among userIDs, the
	// participations of targetable events (a confirmed, checked-in or
	// no-show registration; Attended: checked in). A user without one is
	// missing.
	TargetableParticipations(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]EventParticipation, error)
	// TargetableEvents reports which of eventIDs are targetable now; an
	// unknown event is missing (false).
	TargetableEvents(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// Files is what students needs from files (L2) for the avatar and the CVs
// (purposes avatar and cv; 04 §1.14).
type Files interface {
	// Get returns the file's metadata or files.ErrNotFound.
	Get(ctx context.Context, fileID uuid.UUID) (files.FileMeta, error)
	// Attach binds an avatar or a CV to its record in the caller's
	// transaction.
	//
	// sync-write: files.Files.Attach
	Attach(ctx context.Context, a authz.Actor, fileID uuid.UUID, owner files.Owner) error
	// PresignGet returns a short-lived download URL of a clean file.
	PresignGet(ctx context.Context, fileID uuid.UUID, ttl time.Duration) (files.Download, error)
	// Delete removes a replaced or erased avatar, a deleted or erased CV
	// and a file the scan rejected in the caller's transaction, after
	// students has released the reference: the files row goes with the
	// transaction, the stored objects after the commit (files retries
	// them). The pair is on the 01 §6.3 allow-list (T-239, BE-057).
	// sync-write: files.Files.Delete
	Delete(ctx context.Context, a authz.Actor, fileID uuid.UUID) error
}

// Contacts is identity's address lookup (L4; identity.Users.ContactMany):
// the e-mails of level 3 contact sharing (04 §V.3), asked only for the
// students who share theirs with the reading company now (sharedEmails).
type Contacts interface {
	// ContactMany returns the addresses of the live users among ids; an
	// unknown or erased one is missing.
	ContactMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]identity.UserContact, error)
}

// OrgNames is orgs' org directory (L5; orgs.OrgDirectory.GetMany): the
// names of the companies in a student's grant list and of the clubs of a
// level 3 view, and the status of the company that reads its granted
// students (BE-245).
type OrgNames interface {
	// GetMany returns the summaries of the ids that exist.
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error)
}

// SkillNamer names catalog skills for the company views (level 2 and 3:
// skills[].name). It is directory.Catalog.SkillNames (BE-084; cmd/koro
// binds it by a type assertion on the directory service): one call per
// level 3 profile and one per level 2 page or batch, never one per profile
// of a page. An unknown or inactive skill has no key (an empty name); nil
// → every name empty.
type SkillNamer interface {
	SkillNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
}

// Sender is notify's delivery (L3; notify.Sender.Send, worker only): the
// in-app notice that a lapsed verification suspended the student's level 3
// grants (BE-077). Idempotent per DedupeKey.
type Sender interface {
	Send(ctx context.Context, m notify.Message) (uuid.UUID, error)
}
