package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// providerHTTP is the outbound HTTP of the social providers (BE-222: apify,
// graph_discovery; BE-262's data_api): JSON in and out, the token in the
// Authorization header or the provider's key header (never in a URL, which
// ends up in logs and errors), a bounded answer and a few retries on a rate
// limit (429, Retry-After honoured up to maxRetryWait) and, for a GET, a 5xx
// or a transport error, with a growing wait.
type providerHTTP struct {
	client *http.Client
	token  string
	// keyHeader, when set, carries the token in that header instead of
	// Authorization: Bearer (Google's X-Goog-Api-Key; BE-262).
	keyHeader string
	retries   int
	backoff   time.Duration
	maxBody   int64
}

// Provider HTTP defaults.
const (
	providerRetries  = 2
	providerBackoff  = 2 * time.Second
	maxRetryWait     = 30 * time.Second
	providerMaxBody  = 32 << 20
	providerErrorMax = 64 << 10
)

// providerStatusError is a provider's non-2xx answer after the retries.
// It carries the status only: a provider's error text may quote the
// request (an account name), which is not logged.
type providerStatusError struct{ Status int }

func (e *providerStatusError) Error() string {
	return "ingest: provider answered HTTP " + strconv.Itoa(e.Status)
}

// do sends one request (body in as JSON when not nil) and decodes a 2xx
// answer into out (when not nil) and a non-2xx one into errOut (when not
// nil; the caller reads a provider's error code from it). It returns the
// final status; err is a *providerStatusError for a non-2xx answer.
func (p providerHTTP) do(ctx context.Context, method, url string, in, out, errOut any) (int, error) {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return 0, err
		}
	}
	backoff := p.backoff
	for attempt := 0; ; attempt++ {
		status, wait, err := p.once(ctx, method, url, payload, out, errOut)
		// A POST (an Apify run start) is not idempotent: only a rate
		// limit, which refused it, is retried.
		retry := err != nil && ctx.Err() == nil && attempt < p.retries && (status == http.StatusTooManyRequests ||
			method != http.MethodPost && (status == 0 || status >= http.StatusInternalServerError))
		if !retry {
			return status, err
		}
		if wait <= 0 {
			wait = backoff
		}
		backoff *= 2
		if sleepCtx(ctx, min(wait, maxRetryWait)) != nil {
			return status, err
		}
	}
}

// once is one attempt: the status, the Retry-After wait of a 429 and the
// error (status 0: the request did not get an answer).
func (p providerHTTP) once(ctx context.Context, method, url string, payload []byte, out, errOut any) (int, time.Duration, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case p.token != "" && p.keyHeader != "":
		req.Header.Set(p.keyHeader, p.token)
	case p.token != "":
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if errOut != nil {
			_ = json.NewDecoder(io.LimitReader(resp.Body, providerErrorMax)).Decode(errOut)
		}
		var wait time.Duration
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			wait = time.Duration(s) * time.Second
		}
		return resp.StatusCode, wait, &providerStatusError{Status: resp.StatusCode}
	}
	if out == nil {
		return resp.StatusCode, 0, nil
	}
	limit := p.maxBody
	if limit <= 0 {
		limit = providerMaxBody
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, 0, err
	}
	if int64(len(data)) > limit {
		return resp.StatusCode, 0, fmt.Errorf("ingest: provider answer over %d bytes", limit)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return resp.StatusCode, 0, fmt.Errorf("ingest: provider answer is not the expected JSON: %w", err)
	}
	return resp.StatusCode, 0, nil
}
