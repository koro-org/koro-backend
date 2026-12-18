package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
)

// BootstrapJob is the audit system actor of `koro seed bootstrap-admin`.
const BootstrapJob = "identity.bootstrap_admin"

// bootstrapAdmins is the number of platform admins the bootstrap opens:
// two, so that the four-eyes rule (06 H-17) does not deadlock (03 §6.1:
// going live needs at least two active platform_admins).
const bootstrapAdmins = 2

// AdminSeed is one admin of `koro seed bootstrap-admin`.
type AdminSeed struct {
	Email     string
	FirstName string
	LastName  string
	// PromoteReason, when set, approves that the verified account the
	// address already has becomes the admin, and says why (5-500
	// characters, kept in the audit record of the role). Without it such an
	// address is refused (BE-269).
	PromoteReason string
}

// BootstrapOutcome reports what the bootstrap did for one admin.
type BootstrapOutcome struct {
	UserID      uuid.UUID
	UserCreated bool // a new account (active, verified, no password: set it with the password reset)
	RoleGranted bool // false: the admin already held platform_admin (idempotent re-run)
	// Superseded: an unverified registration of the address gave way to the
	// new account (BE-269).
	Superseded bool
	// Promoted: the verified account of the address became the admin,
	// without its password, second factors and phone number.
	Promoted bool
}

// BootstrapDeps are the dependencies of the bootstrap (CLI only).
type BootstrapDeps struct {
	Store Store
	Tx    db.TxManager
	Audit AuditLogger
	// Outbox carries identity.account_promoted to the worker, which tells
	// the holder of a promoted account (the CLI has no queue).
	Outbox outbox.Writer
	Clock  clock.Clock
	Log    *slog.Logger
}

// Bootstrapper opens the first two platform_admin assignments (02 §5.7:
// requested_by NULL, reason 'bootstrap', active without a second approver
// — the only privileged rows of that shape). It is reachable from the CLI
// only, never over HTTP.
//
// Whatever the address names before the run, the admin's account opens with
// a password reset sent to that address, then TOTP (06 H-66; BE-269,
// T-468). The operator vouches for the address, not for what somebody typed
// or set for it:
//
//   - no account: a new one, active, verified and without a password, with
//     the operator's names;
//   - an unverified account: it gives way to such a new account, as it does
//     to another registration (supersedePending): tombstone, links deleted;
//     nothing of it, password, names, birth date or consents, reaches the
//     admin. An İYS submission that waited for its address is cancelled by
//     consent.iys_reconcile (the CLI has no consent module; nothing is sent
//     for an erased account meanwhile);
//   - a verified account: refused, unless the operator approves it with a
//     reason (AdminSeed.PromoteReason). Then it keeps its data, the names
//     included, and loses whatever could sign in somebody else: its
//     password (and with it every sign-in waiting for its second step), its
//     sessions, TOTP and recovery codes, the phone number with its SMS step
//     and SMS reset, every mailed link (an e-mail change waiting for its
//     confirmation included) and SMS code. Its holder is told by e-mail;
//   - an account that already holds the role: nothing changes.
type Bootstrapper struct{ d BootstrapDeps }

// NewBootstrapper returns the bootstrapper.
func NewBootstrapper(d BootstrapDeps) (*Bootstrapper, error) {
	if d.Store == nil || d.Tx == nil || d.Audit == nil || d.Outbox == nil || d.Clock == nil || d.Log == nil {
		return nil, errors.New("identity: BootstrapDeps incomplete")
	}
	return &Bootstrapper{d: d}, nil
}

func refuse(format string, args ...any) error { return ErrBootstrap.Wrap(fmt.Errorf(format, args...)) }

// Run bootstraps exactly two admins, in one serializable transaction. It is
// idempotent: re-running it with the same admins changes nothing. It
// refuses when another user already holds platform_admin (then the
// four-eyes grant flow applies), when an account is unusable and when a
// verified account exists that the operator did not name.
func (b *Bootstrapper) Run(ctx context.Context, admins []AdminSeed) ([]BootstrapOutcome, error) {
	if len(admins) != bootstrapAdmins {
		return nil, refuse("exactly %d admins are required, got %d", bootstrapAdmins, len(admins))
	}
	type seed struct {
		email, normalized, first, last, promote string
	}
	seeds := make([]seed, len(admins))
	for i, a := range admins {
		email, normalized, err := parseEmail(a.Email, fmt.Sprintf("admin[%d].email", i))
		if err != nil {
			return nil, err
		}
		first, err := cleanName(a.FirstName, fmt.Sprintf("admin[%d].first_name", i))
		if err != nil {
			return nil, err
		}
		last, err := cleanName(a.LastName, fmt.Sprintf("admin[%d].last_name", i))
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(seeds[:i], func(s seed) bool { return s.normalized == normalized }) {
			return nil, refuse("the two admins must have different e-mail addresses")
		}
		promote := ""
		if a.PromoteReason != "" {
			if promote, err = cleanReason(a.PromoteReason, fmt.Sprintf("admin[%d].reason", i)); err != nil {
				return nil, err
			}
		}
		seeds[i] = seed{email, normalized, first, last, promote}
	}

	var out []BootstrapOutcome
	err := b.d.Tx.WithSerializableTx(ctx, func(ctx context.Context) error {
		out = out[:0]
		now := b.d.Clock.Now().UTC().Truncate(time.Microsecond)
		// Read everything before writing anything: a refusal leaves no trace.
		found := make([]*User, len(seeds))
		var known []uuid.UUID
		for i, sd := range seeds {
			u, ok, err := b.users().UserByEmail(ctx, sd.normalized)
			if err != nil {
				return err
			}
			if ok {
				switch u.Status {
				case StatusActive:
					known = append(known, u.ID)
				case StatusPendingEmail: // it never held a role: it gives way below
				default:
					return refuse("admin %d: the account is %s", i+1, u.Status)
				}
				found[i] = &u
			}
		}
		holders, err := b.roles().UsersWithRole(ctx, authz.PlatformAdmin)
		if err != nil {
			return err
		}
		for _, h := range holders {
			if !slices.Contains(known, h) {
				return refuse("platform admins already exist: grant the role with the four-eyes flow")
			}
		}
		for i, sd := range seeds {
			if u := found[i]; u != nil && u.Status == StatusActive && sd.promote == "" && !slices.Contains(holders, u.ID) {
				return refuse("admin %d: the address already has a verified account; use another address, or approve with "+
					"-promote-existing <address> -reason <why> that this account gets the role and loses its password and second factors", i+1)
			}
		}
		for i, sd := range seeds {
			o := BootstrapOutcome{}
			switch u := found[i]; {
			case u != nil && u.Status == StatusActive:
				o.UserID = u.ID
				o.Promoted = !slices.Contains(holders, u.ID)
			default:
				nu := User{
					ID: uuid.NewV7(), Status: StatusActive, Email: sd.email, EmailNormalized: sd.normalized, EmailVerifiedAt: &now,
					FirstName: sd.first, LastName: sd.last, Persona: PersonaPlatform, Locale: LocaleTR,
				}
				meta := map[string]any{"signup_persona": string(PersonaPlatform), "bootstrap": true}
				if u != nil {
					if err := b.supersede(ctx, u.ID, nu.ID, now); err != nil {
						return err
					}
					meta["supersedes"], o.Superseded = u.ID.String(), true
				}
				if err := b.users().InsertUser(ctx, nu); err != nil {
					return err
				}
				o.UserID, o.UserCreated = nu.ID, true
				if err := b.d.Audit.Log(ctx, audit.Event{Action: string(authz.IdentityAccountRegister), Outcome: audit.Success,
					SystemJob: BootstrapJob, ResourceType: resourceUser, ResourceID: &nu.ID, Metadata: meta}); err != nil {
					return err
				}
			}
			out = append(out, o)
		}
		for i := range out {
			as, err := b.roles().RoleAssignmentsOf(ctx, out[i].UserID)
			if err != nil {
				return err
			}
			open := slices.IndexFunc(as, func(a RoleAssignment) bool {
				return a.Role == authz.PlatformAdmin && (a.Status == RolePending || a.Status.InEffect())
			})
			if open >= 0 {
				if as[open].Status == RolePending {
					return refuse("admin %d has a pending platform_admin request", i+1)
				}
				continue // already an admin: idempotent
			}
			ra := RoleAssignment{
				ID: uuid.NewV7(), UserID: out[i].UserID, Role: authz.PlatformAdmin, Reason: bootstrapReason,
				Status: RoleActive, RequestedAt: now, GrantedAt: &now,
			}
			if err := b.roles().InsertRoleAssignment(ctx, ra); err != nil {
				return err
			}
			reason := bootstrapReason
			meta := map[string]any{"role": string(authz.PlatformAdmin), "bootstrap": true, audit.MetaSubjectUserID: out[i].UserID.String()}
			if out[i].Promoted {
				reason = seeds[i].promote
				if err := b.promote(ctx, *found[i], ra.ID, meta); err != nil {
					return err
				}
				meta["operator_names_match"] = found[i].FirstName == seeds[i].first && found[i].LastName == seeds[i].last
			}
			// 03 §2.2-6: a role change closes the user's sessions.
			if _, err := b.sessions().RevokeUserSessions(ctx, out[i].UserID, nil, now, RevokeRoleChange); err != nil {
				return err
			}
			// A platform role closes the password reset by SMS (BE-186).
			if _, err := b.phones().SetSMSReset(ctx, out[i].UserID, nil); err != nil {
				return err
			}
			if err := b.d.Audit.Log(ctx, audit.Event{Action: string(authz.IdentityPlatformRoleGrant), Outcome: audit.Success,
				SystemJob: BootstrapJob, ResourceType: resourceRole, ResourceID: &ra.ID, Reason: reason, Metadata: meta}); err != nil {
				return err
			}
			out[i].RoleGranted = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, o := range out {
		b.d.Log.LogAttrs(ctx, slog.LevelInfo, "bootstrap admin", slog.String("user_id", o.UserID.String()),
			slog.Bool("user_created", o.UserCreated), slog.Bool("role_granted", o.RoleGranted),
			slog.Bool("superseded", o.Superseded), slog.Bool("promoted", o.Promoted))
	}
	return out, nil
}

// supersede ends the unverified account old of an admin's address: next,
// the account the bootstrap opens, takes its place.
func (b *Bootstrapper) supersede(ctx context.Context, old, next uuid.UUID, now time.Time) error {
	if _, err := b.users().LockUser(ctx, old); err != nil {
		return err
	}
	if err := endPending(ctx, b.subjects(), old, now); err != nil {
		return err
	}
	meta := supersededMeta(next)
	meta["bootstrap"] = true
	return b.d.Audit.Log(ctx, audit.Event{Action: string(authz.IdentityAccountRegister), Outcome: audit.Success,
		SystemJob: BootstrapJob, ResourceType: resourceUser, ResourceID: &old, Metadata: meta})
}

// promote takes from the verified account u, about to become an admin with
// the role assignment ra, whatever could sign in somebody who is not its
// holder: the password, the second factors (one that somebody else
// enrolled would also keep the holder out), the phone number and every
// link and code on its way. The role grant closes the sessions. meta, the
// grant's record, says what was there; the holder is told through the
// outbox.
func (b *Bootstrapper) promote(ctx context.Context, u User, ra uuid.UUID, meta map[string]any) error {
	cur, err := b.users().LockUser(ctx, u.ID)
	if err != nil {
		return err
	}
	hadMFA := cur.MFAEnabled
	cur.PasswordHash, cur.MFAEnabled, cur.FailedLogins, cur.LockedUntil = "", false, 0, nil
	if err := b.users().UpdateUser(ctx, cur); err != nil {
		return err
	}
	if _, err := b.subjects().DeleteUserEmailTokens(ctx, u.ID); err != nil {
		return err
	}
	if _, err := b.phones().DeleteUserSMSCodes(ctx, u.ID); err != nil {
		return err
	}
	phones, err := b.phones().DeletePhone(ctx, u.ID)
	if err != nil {
		return err
	}
	if _, err := b.mfa().DeleteTOTP(ctx, u.ID); err != nil {
		return err
	}
	if _, err := b.mfa().DeleteRecoveryCodes(ctx, u.ID); err != nil {
		return err
	}
	meta["promoted_existing"], meta["password_removed"] = true, u.PasswordHash != ""
	meta["mfa_removed"], meta["phone_removed"] = hadMFA, phones > 0
	return outbox.Emit(ctx, b.d.Outbox, domainevent.IdentityAccountPromoted{UserID: u.ID, AssignmentID: ra}, resourceUser, u.ID)
}
