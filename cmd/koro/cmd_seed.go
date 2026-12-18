package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/mail"
	"slices"
	"strings"

	"koro/internal/audit"
	"koro/internal/identity"
	"koro/internal/platform/clock"
	"koro/internal/platform/config"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/textx"
)

// runSeed runs `koro seed <command>`. bootstrap-admin (BE-014) opens the
// first two platform admins, reference (BE-020) loads the public reference
// data and bootstrap-commerce (BE-036) writes Koro's draft legal party; all
// may run in every environment. Synthetic demo data (BE-033) is
// dev/staging only (05 §13.7); demo-params (BE-171) prints its IDs for
// Schemathesis.
func runSeed(ctx context.Context, args []string, environ map[string]string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: missing seed command (bootstrap-admin, reference, bootstrap-commerce, demo, demo-params)", errUsage)
	}
	switch args[0] {
	case "bootstrap-admin":
		return runBootstrapAdmin(ctx, args[1:], environ, stdout)
	case "reference":
		return runSeedReference(ctx, args[1:], environ, stdout)
	case "bootstrap-commerce":
		return runSeedBootstrapCommerce(ctx, args[1:], environ, stdout)
	case "demo":
		return runSeedDemo(ctx, args[1:], environ, stdout)
	case "demo-params":
		return runSeedDemoParams(ctx, args[1:], environ, stdout)
	default:
		return fmt.Errorf("%w: unknown seed command %q (bootstrap-admin, reference, bootstrap-commerce, demo, demo-params)", errUsage, args[0])
	}
}

// adminFlag collects repeated -admin "Ad Soyad <e-posta>" values.
type adminFlag []identity.AdminSeed

func (a *adminFlag) String() string { return fmt.Sprintf("%d admins", len(*a)) }

func (a *adminFlag) Set(v string) error {
	s, err := parseAdmin(v)
	if err != nil {
		return err
	}
	*a = append(*a, s)
	return nil
}

// parseAdmin reads "First [Middle] Last <address>"; the last word is the
// last name.
func parseAdmin(v string) (identity.AdminSeed, error) {
	addr, err := mail.ParseAddress(v)
	if err != nil {
		return identity.AdminSeed{}, errors.New(`want "First Last <address>"`)
	}
	names := strings.Fields(addr.Name)
	if len(names) < 2 {
		return identity.AdminSeed{}, errors.New(`want "First Last <address>" with a first and a last name`)
	}
	return identity.AdminSeed{Email: addr.Address, FirstName: strings.Join(names[:len(names)-1], " "), LastName: names[len(names)-1]}, nil
}

// approve gives the admins whose address is in addrs (-promote-existing)
// the operator's reason; an address that names none of them, and one half
// of the approval without the other, are usage errors.
func (a adminFlag) approve(addrs []string, reason string) error {
	if reason = strings.TrimSpace(reason); (len(addrs) > 0) != (reason != "") {
		return errors.New("-promote-existing and -reason go together")
	}
	for _, v := range addrs {
		i := slices.IndexFunc(a, func(s identity.AdminSeed) bool {
			return textx.NormalizeEmail(s.Email) == textx.NormalizeEmail(v)
		})
		if i < 0 {
			return errors.New("-promote-existing names an address that no -admin has")
		}
		a[i].PromoteReason = reason
	}
	return nil
}

// runBootstrapAdmin runs `koro seed bootstrap-admin -admin "…" -admin "…"`
// (02 §5.7, 06 H-17): exactly two platform_admin assignments without a
// second approver, audited, idempotent, CLI only. New accounts have no
// password: the admins set it with the password reset e-mail, then enrol
// TOTP (BE-016). An unverified registration of an admin's address gives way
// to the new account; a verified account gets the role only when
// -promote-existing <address> names it and -reason says why, and loses its
// password, second factors and phone number (BE-269).
func runBootstrapAdmin(ctx context.Context, args []string, environ map[string]string, stdout io.Writer) error {
	fs := flag.NewFlagSet("seed bootstrap-admin", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var admins adminFlag
	fs.Var(&admins, "admin", `admin as "First Last <address>"; give exactly two`)
	var promote []string
	fs.Func("promote-existing", "address of an -admin whose verified account gets the role and loses its password and second factors", func(v string) error {
		promote = append(promote, v)
		return nil
	})
	reason := fs.String("reason", "", "why -promote-existing is right (audited)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if fs.NArg() > 0 || len(admins) != 2 {
		return fmt.Errorf(`%w: give exactly two -admin "First Last <address>" values`, errUsage)
	}
	if err := admins.approve(promote, *reason); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	cfg, err := config.LoadSeed(environ)
	if err != nil {
		return err
	}
	log := obs.NewLogger(stdout, obs.LoggerOptions{Level: cfg.LogLevel, Format: cfg.LogFormat, Service: "koro-seed", Env: cfg.Env, Version: version})
	clk := clock.Real()
	database, err := openDB(ctx, cfg.Platform.DB, "koro-seed", clk, log)
	if err != nil {
		return err
	}
	defer database.Close()
	store := identity.NewGormStore(database.ORM)
	au := audit.New(audit.Deps{Store: audit.NewGormStore(database.ORM), Tx: database.Tx, Clock: clk, Log: log.With("module", "audit")}).Service
	b, err := identity.NewBootstrapper(identity.BootstrapDeps{Store: store, Tx: database.Tx, Audit: au, Clock: clk, Log: log.With("module", "identity"),
		Outbox: outbox.New(outbox.Deps{Store: outbox.NewGormStore(database.ORM), Tx: database.Tx, Subs: outbox.NewRegistry(), Clock: clk,
			Log: log.With("component", "outbox")})})
	if err != nil {
		return err
	}
	out, err := b.Run(ctx, admins)
	if err != nil {
		return err
	}
	for i, o := range out {
		state := "already an admin"
		if o.RoleGranted {
			state = "platform_admin granted"
		}
		if o.UserCreated {
			state += "; new account without a password: request a password reset to set it"
		}
		if o.Superseded {
			state += "; an unverified registration of the address was replaced"
		}
		if o.Promoted {
			state += "; existing account, its password, two-step verification and phone number were removed: request a password reset, then set them up again"
		}
		_, _ = fmt.Fprintf(stdout, "admin %d (%s): user %s, %s\n", i+1, obs.MaskEmail(admins[i].Email), o.UserID, state)
	}
	return nil
}
