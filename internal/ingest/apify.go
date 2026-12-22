package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/httpclient"
)

// ApifyConfig configures an adapter that runs one actor of Apify
// (INGEST_APIFY_*; BE-222, BE-224).
type ApifyConfig struct {
	// Token is the Apify API token (INGEST_APIFY_TOKEN_FILE).
	Token string
	// Actor is the scraper: "<owner>~<name>" or an actor ID; "" is the
	// adapter's own default.
	Actor string
	// PricePer1000Micros is what 1,000 dataset items cost in micro-USD:
	// every item of a run is billed to the usage ledger, read or not (fail
	// closed for the spend cap).
	PricePer1000Micros int64
	// Timeout bounds one run, start to dataset (INGEST_APIFY_TIMEOUT).
	Timeout time.Duration
	// BaseURL replaces https://api.apify.com (tests).
	BaseURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
	// Wait is the waitForFinish of a run poll (≤ 60 s; 0 in tests: the
	// fake answers at once).
	Wait time.Duration
	// Backoff is the first retry wait (0: 2 s).
	Backoff time.Duration
	// PollGap is the least time between two polls of a run (0: 2 s), so a
	// run that answers at once is not polled in a tight loop.
	PollGap time.Duration
}

// ApifyProvider is the provider name of the adapters that run an Apify actor
// (the usage ledger: one bill, whichever actor ran).
const ApifyProvider = "apify"

// apifyActorRe is an actor reference: an ID or <owner>~<name>.
var apifyActorRe = regexp.MustCompile(`^[A-Za-z0-9]{17}$|^[a-z0-9._-]{1,64}~[a-z0-9._-]{1,64}$`)

// apifyActor runs one actor: a run is started, awaited and its dataset read
// with only the fields asked for (fields=), so that nothing else of a page
// reaches Koro (KVKK). A run past Timeout is aborted (it stops billing).
type apifyActor struct {
	cfg  ApifyConfig
	http providerHTTP
}

// newApifyActor checks cfg; no token, a malformed actor or no price is an
// error.
func newApifyActor(cfg ApifyConfig, defaultActor string) (apifyActor, error) {
	cfg.Actor = strings.ReplaceAll(strings.TrimSpace(cfg.Actor), "/", "~")
	if cfg.Actor == "" {
		cfg.Actor = defaultActor
	}
	switch {
	case strings.TrimSpace(cfg.Token) == "":
		return apifyActor{}, errors.New("ingest: the apify feed needs a token")
	case !apifyActorRe.MatchString(cfg.Actor):
		return apifyActor{}, fmt.Errorf("ingest: %q is not an Apify actor", cfg.Actor)
	case cfg.PricePer1000Micros <= 0:
		return apifyActor{}, errors.New("ingest: the apify feed needs a price per 1,000 results")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.apify.com"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	cfg.Wait = min(max(cfg.Wait, 0), time.Minute)
	if cfg.Backoff <= 0 {
		cfg.Backoff = providerBackoff
	}
	if cfg.PollGap <= 0 {
		cfg.PollGap = 2 * time.Second
	}
	client := cfg.HTTPClient
	if client == nil {
		client = httpclient.New(cfg.Wait+30*time.Second, nil)
	}
	return apifyActor{cfg: cfg, http: providerHTTP{client: client, token: cfg.Token, retries: providerRetries,
		backoff: cfg.Backoff}}, nil
}

// cost is what n items cost in micro-USD (rounded up).
func (a apifyActor) cost(n int) int64 { return perThousand(n, a.cfg.PricePer1000Micros) }

// perThousand is what n resources cost at a price per 1,000, in micro-USD
// (rounded up).
func perThousand(n int, micros int64) int64 { return (int64(n)*micros + 999) / 1000 }

// apifyRun is the part of a run object read.
type apifyRun struct {
	Data struct {
		ID               string `json:"id"`
		Status           string `json:"status"`
		DefaultDatasetID string `json:"defaultDatasetId"`
	} `json:"data"`
}

// Run statuses (Apify).
var apifyTerminal = []string{"SUCCEEDED", "FAILED", "ABORTED", "TIMED-OUT"}

// runApify starts one run of the actor on input, waits for it and reads its
// dataset: the fields of at most maxItems items. A run that does not succeed
// still has its items read (they are billed); err then says so. A run past
// Timeout is aborted.
func runApify[T any](parent context.Context, a apifyActor, input any, fields string, maxItems int) ([]T, error) {
	ctx, cancel := context.WithTimeout(parent, a.cfg.Timeout)
	defer cancel()
	var run apifyRun
	start := a.cfg.BaseURL + "/v2/acts/" + url.PathEscape(a.cfg.Actor) + "/runs?waitForFinish=" + a.waitSeconds()
	if _, err := a.http.do(ctx, http.MethodPost, start, input, &run, nil); err != nil {
		return nil, fmt.Errorf("apify run start: %w", err)
	}
	for !slices.Contains(apifyTerminal, run.Data.Status) {
		if run.Data.ID == "" {
			return nil, errors.New("apify run start: no run id")
		}
		id := run.Data.ID
		err := sleepCtx(ctx, a.cfg.PollGap)
		if err == nil {
			poll := a.cfg.BaseURL + "/v2/actor-runs/" + url.PathEscape(id) + "?waitForFinish=" + a.waitSeconds()
			_, err = a.http.do(ctx, http.MethodGet, poll, nil, &run, nil)
		}
		if err != nil {
			a.abort(parent, id)
			items, _ := apifyItems[T](parent, a, run.Data.DefaultDatasetID, fields, maxItems)
			return items, fmt.Errorf("apify run: %w", err)
		}
		if run.Data.ID == "" {
			run.Data.ID = id
		}
	}
	items, err := apifyItems[T](parent, a, run.Data.DefaultDatasetID, fields, maxItems)
	if err != nil {
		return items, fmt.Errorf("apify dataset: %w", err)
	}
	if run.Data.Status != "SUCCEEDED" {
		return items, fmt.Errorf("apify run ended %s", strings.ToLower(run.Data.Status))
	}
	return items, nil
}

func (a apifyActor) waitSeconds() string { return strconv.Itoa(int(a.cfg.Wait / time.Second)) }

// abort stops a run that outlived its time (it would keep billing), on a
// context of its own.
func (a apifyActor) abort(parent context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer cancel()
	_, _ = a.http.do(ctx, http.MethodPost, a.cfg.BaseURL+"/v2/actor-runs/"+url.PathEscape(id)+"/abort", nil, nil, nil)
}

// apifyItems reads a run's dataset (the fields only), on a context of its
// own: the items of a run that timed out are billed and read all the same.
func apifyItems[T any](parent context.Context, a apifyActor, dataset, fields string, maxItems int) ([]T, error) {
	if dataset == "" {
		return nil, errors.New("no dataset")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Minute)
	defer cancel()
	q := url.Values{"clean": {"true"}, "format": {"json"}, "fields": {fields}, "limit": {strconv.Itoa(maxItems)}}
	var items []T
	_, err := a.http.do(ctx, http.MethodGet, a.cfg.BaseURL+"/v2/datasets/"+url.PathEscape(dataset)+"/items?"+q.Encode(),
		nil, &items, nil)
	return items, err
}

// apifyFailure is the error item an actor writes for a page it could not
// read (documented for the Instagram actor; the Facebook ones are read the
// same way).
type apifyFailure struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"errorDescription"`
}

func (f apifyFailure) text() string { return f.Error + " " + f.ErrorDescription }

// apifyErrorStatus maps a scraper's error item to an account status.
func apifyErrorStatus(text string) AccountStatus {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "no_items") || strings.Contains(t, "no posts") || strings.Contains(t, "no items"):
		return AccountOK
	case strings.Contains(t, "private") || strings.Contains(t, "restricted"):
		return AccountPrivate
	case strings.Contains(t, "not_found") || strings.Contains(t, "not found") || strings.Contains(t, "does not exist") ||
		strings.Contains(t, "doesn't exist"):
		return AccountNotFound
	case strings.Contains(t, "rate") && strings.Contains(t, "limit"):
		return AccountRateLimited
	}
	return AccountError
}

// sleepCtx waits d or until ctx ends (its error).
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
