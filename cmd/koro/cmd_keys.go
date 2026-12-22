package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"

	"koro/internal/identity"
	"koro/internal/platform/clock"
	"koro/internal/platform/config"
	"koro/internal/platform/obs"
	"koro/internal/platform/passwd"
)

// runKeys runs `koro keys status` (BE-313): how far a key rotation got. It
// needs the configuration of `koro api`, so it runs in the API's container;
// it reads the database, writes nothing and prints counts and key IDs only.
func runKeys(ctx context.Context, args []string, environ map[string]string, stdout io.Writer) error {
	if len(args) != 1 || args[0] != "status" {
		return fmt.Errorf("%w: koro keys status", errUsage)
	}
	cfg, err := config.LoadSeed(environ)
	if err != nil {
		return err
	}
	peppers, err := cfg.Passwd.PepperList()
	if err != nil {
		return err
	}
	log := obs.NewLogger(stdout, obs.LoggerOptions{Level: cfg.LogLevel, Format: cfg.LogFormat, Service: "koro-keys", Env: cfg.Env, Version: version})
	database, err := openDB(ctx, cfg.Platform.DB, "koro-keys", clock.Real(), log)
	if err != nil {
		return err
	}
	defer database.Close()
	counts, err := identity.NewGormStore(database.ORM).PasswordsByPepper(ctx)
	if err != nil {
		return err
	}
	return writePepperStatus(stdout, peppers, cfg.Passwd.ActivePepper(), counts)
}

// States of a pepper in `koro keys status`.
const (
	pepperActive   = "active"        // new hashes use it
	pepperVerifies = "verifies only" // retire it once no account is left on it
	pepperRetired  = "not configured: these accounts must reset their password"
)

// writePepperStatus prints one line for every configured pepper and for every
// one a stored hash names.
func writePepperStatus(w io.Writer, peppers []passwd.Pepper, active string, counts map[string]int) error {
	states := make(map[string]string, len(peppers)+len(counts))
	for id := range counts {
		states[id] = pepperRetired
	}
	for _, p := range peppers {
		states[p.ID] = pepperVerifies
	}
	states[active] = pepperActive
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PASSWORD PEPPER\tACCOUNTS\tSTATE")
	for _, id := range slices.Sorted(maps.Keys(states)) {
		name := id
		if name == "" {
			name = "(no ID)"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\n", name, counts[id], states[id])
	}
	return tw.Flush()
}
