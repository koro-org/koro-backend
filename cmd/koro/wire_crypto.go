package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"koro/internal/ingest"
	"koro/internal/parties"
	"koro/internal/platform/config"
	"koro/internal/platform/crypto"
	"koro/internal/platform/crypto/openbao"
	"koro/internal/platform/crypto/reindex"
	"koro/internal/platform/crypto/rewrap"
	"koro/internal/platform/httpx"
	"koro/internal/platform/queue"
)

// cryptoKeys composes platform/crypto (BE-055; 01 §1.3, T-82): the key
// wrapper, the one Envelope every module seals its `*_enc` columns with,
// the OpenBao readiness check and the crypto.* jobs. It is platform, not a
// feature module: wire.go builds it before the modules (c.keys.build) and
// registers its jobs with the platform's (c.keys.tasks).
//
// Key wrapper from the configuration (config.Crypto):
//
//	CRYPTO_OPENBAO_ADDR set   → OpenBao Transit wraps every new value; the
//	                            local KEKs (CRYPTO_KEKS, optional) only open
//	                            values sealed before the switch (crypto.Chain)
//	only CRYPTO_KEKS          → the local KEK (T-82)
//	neither (wiring tests,    → no envelope: envelope() fails, so a module
//	`koro openapi`)             that needs one fails its build
//
// What modules do in their wire_<module>.go build (identity: TOTP secrets,
// events: sensitive answers, parties: IBANs):
//
//	env, err := c.keys.envelope()             // never build a LocalKEK of your own
//	err = c.keys.addRewrap(rewrap.Column{...}) // every *_enc column the module owns
//
// Seams: wrapper (tests preset a crypto.KeyWrapper; nil → configuration).
type cryptoKeys struct {
	wrapper crypto.KeyWrapper

	transit *openbao.Transit // nil without OpenBao
	env     *crypto.Envelope // nil without any key
	columns []rewrap.Column
}

// renewTokenJob renews the periodic OpenBao token (01 §7 addition, BE-055).
const (
	renewTokenJobName = "crypto.renew_token"
	renewTokenCron    = "7 * * * *" //nolint:gosec // G101: a cron spec, not a credential
	renewTokenUnique  = 50 * time.Minute
)

// errNoKey is the answer of envelope() when no key is configured.
var errNoKey = errors.New("crypto: no key-encryption key configured (CRYPTO_OPENBAO_ADDR or CRYPTO_KEKS)")

func (k *cryptoKeys) build(c *container) error {
	w := k.wrapper
	if w == nil {
		cfg := c.infra.platform.Crypto
		var local *crypto.LocalKEK
		if !cfg.KEKs.IsZero() {
			keys, err := crypto.ParseKeyring(cfg.KEKs.Reveal())
			if err != nil {
				return fmt.Errorf("CRYPTO_KEKS: %w", err)
			}
			if local, err = crypto.NewLocalKEK(keys); err != nil {
				return fmt.Errorf("CRYPTO_KEKS: %w", err)
			}
		}
		switch {
		case cfg.OpenBaoEnabled():
			t, err := openbao.New(cfg.OpenBaoConfig(c.infra.clock))
			if err != nil {
				return fmt.Errorf("CRYPTO_OPENBAO_*: %w", err)
			}
			k.transit, w = t, t
			if local != nil {
				if w, err = crypto.NewChain(t, local); err != nil {
					return err
				}
			}
			c.readyChecks = append(c.readyChecks, httpx.Check{Name: "openbao", Run: t.Check})
		case local != nil:
			w = local
		}
	}
	if w == nil {
		return nil
	}
	env, err := crypto.NewEnvelope(w)
	if err != nil {
		return err
	}
	k.env = env
	return nil
}

// envelope returns the shared Envelope (modules call it in build).
func (k *cryptoKeys) envelope() (*crypto.Envelope, error) {
	if k.env == nil {
		return nil, errNoKey
	}
	return k.env, nil
}

// sharedIndexer returns the Indexer over the blind index keys (config.Crypto
// IndexKeys), nil without one (wiring tests, `koro openapi`).
func sharedIndexer(cfg config.Crypto) (*crypto.Indexer, error) {
	keys, active, err := cfg.IndexKeys()
	if err != nil {
		return nil, fmt.Errorf("blind index key: %w", err)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	x, err := crypto.NewRotatingIndexer(keys, active)
	if err != nil {
		return nil, fmt.Errorf("blind index key: %w", err)
	}
	return x, nil
}

// blindIndexColumns are the blind indexes something searches, with the place
// their clear values are read from when the key changes (crypto.reindex,
// `koro keys status`; BE-313). notification_deliveries.recipient_bidx is not
// one of them: nothing looks for it, and the rows leave with their retention.
//
// Two of them hold values Koro may have nowhere else: a suppressed address
// without an account, and a withdrawn Instagram account that is no source any
// more. Their rows stay under the key they were written with (package reindex).
func blindIndexColumns() []reindex.Column {
	return []reindex.Column{
		{Name: "notify.email_suppressions.email_bidx", Table: "email_suppressions", Index: "email_bidx", KeyID: "email_bidx_key",
			Purpose: blindIndexPurpose, Source: reindex.Source{Table: "users", Key: "id", Column: "email_normalized"}},
		{Name: "parties.legal_parties.tckn_bidx", Table: "legal_parties", Index: "tckn_bidx", KeyID: "tckn_bidx_key",
			Purpose: parties.TCKNIndexPurpose, Source: reindex.Source{Table: "legal_parties", Key: "id", Column: "tckn_enc",
				SealPurpose: parties.TCKNSealPurposePrefix}},
		{Name: "ingest.instagram_withdrawals.account_key", Table: "ingest_instagram_withdrawals", Index: "account_key",
			KeyID: "account_key_id", Purpose: ingest.WithdrawalIndexPurpose,
			Source: reindex.Source{Table: "ingest_sources", Key: "id", Column: "handle"}},
	}
}

// addRewrap declares an envelope-encrypted column for crypto.rewrap. The
// owning module calls it in build.
func (k *cryptoKeys) addRewrap(col rewrap.Column) error {
	if err := col.Validate(); err != nil {
		return err
	}
	for _, c := range k.columns {
		if c.Table == col.Table && c.Column == col.Column {
			return fmt.Errorf("rewrap: column %s.%s declared twice", col.Table, col.Column)
		}
	}
	k.columns = append(k.columns, col)
	return nil
}

// tasks schedules crypto.rewrap (hourly, low) when an envelope and the
// database exist, crypto.renew_token (hourly, default) with OpenBao, and
// crypto.reindex (hourly, low) while there is more than one blind index key.
func (k *cryptoKeys) tasks(c *container) {
	if k.env == nil || c.infra.db == nil {
		return
	}
	log := c.infra.log.With("component", "crypto")
	j, err := rewrap.New(rewrap.Deps{
		ORM: c.infra.db.ORM, Tx: c.infra.db.Tx, Envelope: k.env, Columns: k.columns, Clock: c.infra.clock, Log: log,
	})
	if err != nil { // columns were validated by addRewrap; keep a loud failure anyway
		c.infra.jobs.Schedule(brokenJob(rewrap.JobName, rewrap.Cron, err))
	} else {
		c.infra.jobs.Schedule(j.QueueJob())
	}
	if k.transit != nil {
		c.infra.jobs.Schedule(renewTokenJob(k.transit, log))
	}
	x, err := sharedIndexer(c.infra.platform.Crypto)
	if err == nil && (x == nil || !x.Rotating()) {
		return
	}
	var r *reindex.Job
	if err == nil {
		r, err = reindex.New(reindex.Deps{ORM: c.infra.db.ORM, Indexer: x, Opener: k.env, Columns: blindIndexColumns(),
			Clock: c.infra.clock, Log: log})
	}
	if err != nil {
		c.infra.jobs.Schedule(brokenJob(reindex.JobName, reindex.Cron, err))
		return
	}
	c.infra.jobs.Schedule(r.QueueJob())
}

// brokenJob takes the place of a job that could not be made: every run fails
// with err.
func brokenJob(name, cron string, err error) queue.Job {
	return queue.Job{Name: name, Cron: cron, Queue: queue.Low, Unique: time.Minute,
		Handle: func(context.Context) error { return err }}
}

// tokenRenewer is what crypto.renew_token needs from openbao.Transit.
type tokenRenewer interface {
	RenewToken(ctx context.Context) (bool, error)
}

func renewTokenJob(t tokenRenewer, log *slog.Logger) queue.Job {
	return queue.Job{
		Name: renewTokenJobName, Cron: renewTokenCron, Queue: queue.Default, Unique: renewTokenUnique,
		Handle: func(ctx context.Context) error {
			renewed, err := t.RenewToken(ctx)
			if err != nil {
				log.LogAttrs(ctx, slog.LevelError, "openbao token renewal failed",
					slog.String("error", err.Error()), slog.Bool("alarm", true))
				return err
			}
			log.LogAttrs(ctx, slog.LevelInfo, "openbao token renewal", slog.Bool("renewed", renewed))
			return nil
		},
	}
}
