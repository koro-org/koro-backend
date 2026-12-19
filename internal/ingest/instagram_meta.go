package ingest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MetaInstagramConfig configures MetaInstagramLogin (INGEST_INSTAGRAM_*;
// BE-226).
type MetaInstagramConfig struct {
	// AppID and AppSecret are the Instagram app's (INGEST_INSTAGRAM_APP_ID,
	// INGEST_INSTAGRAM_APP_SECRET_FILE): an app of its own, not Business
	// Discovery's (R-006 R-2).
	AppID, AppSecret string
	// RedirectURL is the web page the owner comes back to
	// (INGEST_INSTAGRAM_REDIRECT_URL): one fixed address, the same at both ends
	// of the exchange and in Meta's App Dashboard. Never from a request.
	RedirectURL string
	// Version is the Graph API version (INGEST_META_GRAPH_VERSION).
	Version string
	// AuthorizeURL, APIURL and GraphURL replace www.instagram.com/oauth/authorize,
	// api.instagram.com and graph.instagram.com (tests).
	AuthorizeURL, APIURL, GraphURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
	// Backoff is the first retry wait (0: 1 s).
	Backoff time.Duration
}

// MetaInstagramLogin is the InstagramLogin of Meta's Instagram API with
// Instagram Login (developers.facebook.com/docs/instagram-platform, read
// 2026-12-19). One scope is asked for, instagram_business_basic: the account's
// name and its own posts; no comments, no messages, no insights. The fields
// asked of a post are Business Discovery's (graphMediaFields).
//
// The token goes in the Authorization header. The two calls that make and renew
// it take it, and the app's secret, as documented query parameters: their URLs
// are never in an error (withoutURL) nor in a log.
type MetaInstagramLogin struct {
	cfg  MetaInstagramConfig
	http providerHTTP
}

var _ InstagramLogin = (*MetaInstagramLogin)(nil)

// instagramScope is the one permission Koro asks for.
const instagramScope = "instagram_business_basic"

// NewMetaInstagramLogin builds the adapter; a missing setting is an error.
func NewMetaInstagramLogin(cfg MetaInstagramConfig) (*MetaInstagramLogin, error) {
	cfg.Version = cmp.Or(cfg.Version, "v24.0")
	u, err := url.Parse(cfg.RedirectURL)
	switch {
	case !igUserIDRe.MatchString(cfg.AppID):
		return nil, errors.New("ingest: Instagram Login needs the numeric Instagram app ID")
	case strings.TrimSpace(cfg.AppSecret) == "":
		return nil, errors.New("ingest: Instagram Login needs the Instagram app secret")
	case err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "http"):
		return nil, errors.New("ingest: Instagram Login needs an absolute redirect URL without a query")
	case !graphVersionRe.MatchString(cfg.Version):
		return nil, fmt.Errorf("ingest: %q is not a Graph API version", cfg.Version)
	}
	cfg.AuthorizeURL = cmp.Or(cfg.AuthorizeURL, "https://www.instagram.com/oauth/authorize")
	cfg.APIURL = strings.TrimRight(cmp.Or(cfg.APIURL, "https://api.instagram.com"), "/")
	cfg.GraphURL = strings.TrimRight(cmp.Or(cfg.GraphURL, "https://graph.instagram.com"), "/")
	if cfg.Backoff <= 0 {
		cfg.Backoff = time.Second
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second,
			// The token would follow a redirect.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &MetaInstagramLogin{cfg: cfg, http: providerHTTP{client: client, retries: 1, backoff: cfg.Backoff,
		maxBody: 4 << 20}}, nil
}

// AuthorizeURL implements InstagramLogin. force_reauth asks for the account's
// own credentials: the browser of a club's admin is usually signed in to
// somebody's personal account.
func (f *MetaInstagramLogin) AuthorizeURL(state string) string {
	return f.cfg.AuthorizeURL + "?" + url.Values{"client_id": {f.cfg.AppID}, "redirect_uri": {f.cfg.RedirectURL},
		"response_type": {"code"}, "scope": {instagramScope}, "force_reauth": {"true"}, "state": {state}}.Encode()
}

// exchangeBudget bounds the three calls of Exchange together: the owner waits for
// them, and the API's request limit (15 s) has to leave room for what follows.
const exchangeBudget = 9 * time.Second

// Exchange implements InstagramLogin: the code for a short-lived token (an hour),
// that one for a long-lived one (60 days), and the account's IDs and name. No call
// is tried twice: the code works once, and the owner can start again.
func (f *MetaInstagramLogin) Exchange(ctx context.Context, code string) (InstagramGrant, error) {
	ctx, cancel := context.WithTimeout(ctx, exchangeBudget)
	defer cancel()
	once := *f
	once.http.retries = 0
	f = &once
	var raw json.RawMessage
	var ge graphError
	status, err := f.http.form(ctx, f.cfg.APIURL+"/oauth/access_token", url.Values{"client_id": {f.cfg.AppID},
		"client_secret": {f.cfg.AppSecret}, "grant_type": {"authorization_code"}, "redirect_uri": {f.cfg.RedirectURL},
		"code": {code}}, &raw, &ge)
	if err != nil {
		if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden {
			// A wrong app secret answers the same: the operator sees it in the log.
			return InstagramGrant{}, fmt.Errorf("%w (HTTP %d)", errInstagramCode, status)
		}
		return InstagramGrant{}, instagramFailure("code exchange", status, ge, err)
	}
	short, err := firstObject(raw)
	if err != nil {
		return InstagramGrant{}, err
	}
	if granted, said := short.list("permissions"); said && !slices.Contains(granted, instagramScope) {
		return InstagramGrant{}, errInstagramScope
	}
	access, err := f.longLived(ctx, "/access_token", url.Values{"grant_type": {"ig_exchange_token"},
		"client_secret": {f.cfg.AppSecret}, "access_token": {short.text("access_token")}})
	if err != nil {
		return InstagramGrant{}, err
	}
	acc, err := f.Account(ctx, access)
	if err != nil {
		return InstagramGrant{}, err
	}
	if id := short.text("user_id"); acc.ScopedID == "" && id != acc.ID && scopedIDRe.MatchString(id) {
		acc.ScopedID = id
	}
	return InstagramGrant{Access: access, Account: acc}, nil
}

// Renew implements InstagramLogin. Meta renews a token that is at least a day
// old and has not expired.
func (f *MetaInstagramLogin) Renew(ctx context.Context, a InstagramAccess) (InstagramAccess, error) {
	return f.longLived(ctx, "/refresh_access_token", url.Values{"grant_type": {"ig_refresh_token"},
		"access_token": {a.Reveal()}})
}

// longLived asks for a long-lived token.
func (f *MetaInstagramLogin) longLived(ctx context.Context, path string, q url.Values) (InstagramAccess, error) {
	var raw json.RawMessage
	var ge graphError
	status, err := f.http.do(ctx, http.MethodGet, f.cfg.GraphURL+path+"?"+q.Encode(), nil, &raw, &ge)
	if err != nil {
		return InstagramAccess{}, instagramFailure("token", status, ge, err)
	}
	o, err := firstObject(raw)
	if err != nil {
		return InstagramAccess{}, err
	}
	value := o.text("access_token")
	if value == "" || len(value) > maxInstagramAccess {
		return InstagramAccess{}, errors.New("ingest: instagram answered without a token")
	}
	life := time.Duration(min(max(o.int("expires_in"), 0), int64(365*24*time.Hour/time.Second))) * time.Second
	return NewInstagramAccess(value, cmp.Or(life, instagramAccessLife)), nil
}

// as returns the HTTP of a connected account.
func (f *MetaInstagramLogin) as(a InstagramAccess) providerHTTP {
	h := f.http
	h.token = a.Reveal()
	return h
}

// Account implements InstagramLogin.
func (f *MetaInstagramLogin) Account(ctx context.Context, a InstagramAccess) (InstagramAccount, error) {
	var raw json.RawMessage
	var ge graphError
	status, err := f.as(a).do(ctx, http.MethodGet, f.cfg.GraphURL+"/"+f.cfg.Version+"/me?fields=id%2Cuser_id%2Cusername", nil,
		&raw, &ge)
	if err != nil {
		return InstagramAccount{}, instagramFailure("account", status, ge, err)
	}
	o, err := firstObject(raw)
	if err != nil {
		return InstagramAccount{}, err
	}
	acc := InstagramAccount{ID: o.text("user_id"), ScopedID: o.text("id"), Username: accountName(o.text("username"))}
	if acc.ID == "" {
		acc.ID, acc.ScopedID = acc.ScopedID, ""
	}
	if !acc.valid() {
		return InstagramAccount{}, errors.New("ingest: instagram answered without a usable account")
	}
	return acc, nil
}

// Media implements InstagramLogin. Stories are not in the answer. since is
// applied here: the calls are free and the edge's own filter is documented for
// another login only.
func (f *MetaInstagramLogin) Media(ctx context.Context, a InstagramAccess, accountID string, since time.Time,
	limit int) ([]SocialPost, error) {
	if !platformAccountIDRe.MatchString(accountID) {
		return nil, errors.New("ingest: not an Instagram account ID")
	}
	q := url.Values{"fields": {graphMediaFields}, "limit": {strconv.Itoa(limit)}}
	var ans struct {
		Data []graphMedia `json:"data"`
	}
	var ge graphError
	status, err := f.as(a).do(ctx, http.MethodGet, f.cfg.GraphURL+"/"+f.cfg.Version+"/"+accountID+"/media?"+q.Encode(), nil,
		&ans, &ge)
	if err != nil {
		return nil, instagramFailure("media", status, ge, err)
	}
	return graphPosts(ans.Data, since, limit), nil
}

// Withdraw implements InstagramLogin: the Graph API's de-authorization call on
// Instagram's host. Meta documents it for Facebook Login only and developers
// report that Instagram refuses it: an error is expected, and the account's
// owner is told to remove Koro in Instagram's own settings.
func (f *MetaInstagramLogin) Withdraw(ctx context.Context, a InstagramAccess) error {
	var ge graphError
	h := f.as(a)
	h.retries = 0
	status, err := h.do(ctx, http.MethodDelete, f.cfg.GraphURL+"/"+f.cfg.Version+"/me/permissions", nil, nil, &ge)
	if err != nil {
		return instagramFailure("revoke", status, ge, err)
	}
	return nil
}

// Signed implements InstagramLogin.
func (f *MetaInstagramLogin) Signed(raw string) (InstagramSigned, error) {
	return parseSignedRequest(f.cfg.AppSecret, raw)
}

// graphDeadCodes mean that the token itself is dead. A permission error (10,
// 200–299) is not one of them: it may be the app's (its review, its settings),
// and a connection, once ended, needs the club to come back.
var graphDeadCodes = []int{102, 190}

// instagramFailure is a failed call's error: its meaning, the status and the
// provider's numeric code; never its text.
func instagramFailure(op string, status int, ge graphError, err error) error {
	code := ge.Error.Code
	switch {
	case slices.Contains(graphDeadCodes, code):
		return fmt.Errorf("%w: %s (HTTP %d, code %d)", errInstagramRefused, op, status, code)
	case status == http.StatusTooManyRequests || slices.Contains(graphRateCodes, code):
		return fmt.Errorf("%w: %s (HTTP %d, code %d)", errInstagramRate, op, status, code)
	}
	return fmt.Errorf("ingest: instagram %s (code %d): %w", op, code, err)
}
