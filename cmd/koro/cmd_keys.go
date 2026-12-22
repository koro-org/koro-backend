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
	"koro/internal/platform/crypto/reindex"
	"koro/internal/platform/obs"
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
	indexKeys, activeIndex, err := cfg.Platform.Crypto.IndexKeys()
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
	uses := []keyUse{{what: "passwords", active: cfg.Passwd.ActivePepper(), counts: counts,
		old: pepperVerifies, gone: pepperRetired}}
	for _, p := range peppers {
		uses[0].configured = append(uses[0].configured, p.ID)
	}
	for _, c := range blindIndexColumns() {
		if counts, err = reindex.Count(ctx, database.ORM, c); err != nil {
			return err
		}
		u := keyUse{what: c.Name, active: activeIndex, counts: counts, old: indexSearches, gone: indexRetired}
		for _, k := range indexKeys {
			u.configured = append(u.configured, k.ID)
		}
		uses = append(uses, u)
	}
	return writeKeyStatus(stdout, uses)
}

// States of a key in `koro keys status`, beside "active" (new rows use it).
// One that is not active can go once nothing is left on it.
const (
	pepperVerifies = "verifies only"
	pepperRetired  = "not configured: these accounts must reset their password"
	indexSearches  = "searches only"
	indexRetired   = "not configured: these rows are not found any more"
)

// keyUse is one thing that is made with a rotating key: the password hashes
// (pepper) or a blind index column.
type keyUse struct {
	what       string
	configured []string // key IDs, "" for the key without one
	active     string
	counts     map[string]int // rows by the key they name
	old, gone  string         // the state of a configured key that is not active, and of one that is not configured
}

// writeKeyStatus prints one line for every configured key of every use and for
// every one a row still names.
func writeKeyStatus(w io.Writer, uses []keyUse) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "WHAT\tKEY\tROWS\tSTATE")
	for _, u := range uses {
		states := make(map[string]string, len(u.configured)+len(u.counts))
		for id := range u.counts {
			states[id] = u.gone
		}
		for _, id := range u.configured {
			states[id] = u.old
		}
		states[u.active] = "active"
		for _, id := range slices.Sorted(maps.Keys(states)) {
			name := id
			if name == "" {
				name = "(no ID)"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", u.what, name, u.counts[id], states[id])
		}
	}
	return tw.Flush()
}
