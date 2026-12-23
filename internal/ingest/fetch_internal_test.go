package ingest

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"koro/internal/platform/clock"
)

func testFetcherConfig() FetcherConfig {
	return FetcherConfig{UserAgent: "KoroBot/1.0 (+https://example.org/bot)", Timeout: 5 * time.Second, MaxBytes: 1 << 10,
		RobotsTTL: time.Hour, Clock: clock.NewFake(time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC))}
}

// loopbackDialer lets the fetcher reach the local test server (the guard
// itself is tested apart): the SSRF policy of every other check stays.
func loopbackDialer() func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: time.Second}
	return d.DialContext
}

// TestPublicAddr_IPv6RangesCarryingIPv4: the IPv6 ranges that carry an IPv4
// address (IPv4-mapped and -compatible, 6to4, Teredo, NAT64) are no public
// address, whatever they carry; their neighbours stay public.
func TestPublicAddr_IPv6RangesCarryingIPv4(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"2002::", false}, // 6to4, 2002::/16
		{"2002:a00:1::", false},
		{"2002:5db8:d70e::1", false},
		{"2002:ffff:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"2003::1", true},
		{"2001::", false}, // Teredo, 2001::/32
		{"2001:0:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"2001:200::1", true},
		{"2001:4860:4860::8888", true},
		{"64:ff9b::a00:1", false}, // NAT64, 64:ff9b::/96
		{"64:ff9b:1::", false},    // local NAT64, 64:ff9b:1::/48
		{"64:ff9b:1::a00:1", false},
		{"64:ff9b:1:ffff:ffff:ffff:ffff:ffff", false},
		{"::a00:1", false}, // IPv4-compatible, ::/96
		{"::5db8:d70e", false},
		{"::ffff:ffff", false},
		{"::ffff:10.0.0.1", false}, // IPv4-mapped: judged as the IPv4 address
		{"::ffff:93.184.215.14", true},
		{"93.184.215.14", true},
		{"2606:4700::1111", true},
	} {
		if got := publicAddr(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("publicAddr(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

// TestFetch_SSRFGuardRefusesNonPublicAddresses: the URL check refuses other
// schemes, credentials, odd ports, IP literals of private, loopback,
// link-local (cloud metadata) and CGNAT ranges and dotless or .local hosts;
// the dialer refuses them after DNS; the production fetcher cannot reach a
// loopback server, directly or through a redirect.
func TestFetch_SSRFGuardRefusesNonPublicAddresses(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"ftp://example.org/x", "file:///etc/passwd", "gopher://example.org", "https://user:pw@example.org/",
		"https://example.org:8443/", "http://example.org:22/", "http://127.0.0.1/", "http://10.0.0.5/",
		"http://192.168.1.1/", "http://172.16.0.1/", "http://169.254.169.254/latest/meta-data/", "http://[::1]/",
		"http://[fd00:ec2::254]/", "http://100.64.0.1/", "http://0.0.0.0/", "http://localhost/", "http://intranet/",
		"http://printer.local/", "http://metadata.google.internal/", "http://[::ffff:127.0.0.1]/",
	} {
		if _, _, err := ParseSourceURL(raw); !errors.Is(err, ErrBlocked) {
			t.Errorf("ParseSourceURL(%q) = %v, want ErrBlocked", raw, err)
		}
	}
	for _, ok := range []string{"https://kim.metu.edu.tr/tr/etkinlikler", "http://cdt.example.edu.tr/", "https://8.8.8.8/x",
		"https://example.org:443/a?b=c#frag"} {
		u, host, err := ParseSourceURL(ok)
		if err != nil || host == "" || strings.Contains(u, "#") {
			t.Errorf("ParseSourceURL(%q) = %q %q %v", ok, u, host, err)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "::1", "fe80::1", "100.100.100.100",
		"::ffff:10.0.0.1", "224.0.0.1", "0.0.0.0", "198.18.0.1", "255.255.255.255"} {
		if publicAddr(netip.MustParseAddr(ip)) {
			t.Errorf("publicAddr(%s) = true", ip)
		}
	}
	if !publicAddr(netip.MustParseAddr("93.184.215.14")) || !publicAddr(netip.MustParseAddr("2606:4700::1111")) {
		t.Error("a public address was refused")
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("secret"))
	}))
	t.Cleanup(srv.Close)
	// A public-looking name that resolves to the loopback test server: the
	// dial check refuses it after resolution (DNS rebinding included).
	f := NewHTTPFetcher(testFetcherConfig())
	u, _ := url.Parse(srv.URL)
	tr := f.client.Transport.(*http.Transport)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dial(ctx, network, u.Host) // every name "resolves" to 127.0.0.1:port
	}
	_, err := f.Fetch(t.Context(), FetchRequest{URL: "http://rebind.example.org/"})
	if !errors.Is(err, ErrBlocked) || hits.Load() != 0 {
		t.Fatalf("fetch through the guard = %v (hits %d), want ErrBlocked and no request", err, hits.Load())
	}

	// A public server redirecting to a private address: the hop is refused.
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)
	open := newHTTPFetcher(testFetcherConfig(), loopbackDialer())
	ru, _ := url.Parse(redirect.URL)
	open.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ru.Host)
	}
	if _, err := open.Fetch(t.Context(), FetchRequest{URL: "http://public.example.org/"}); !errors.Is(err, ErrBlocked) {
		t.Fatalf("redirect to metadata = %v, want ErrBlocked", err)
	}
}

// TestFetch_RedirectHopDialGuard (BE-303): page and media reads carry no
// credential and follow redirects, so the guard has to hold at every hop: a
// public page redirecting to a name that resolves to a private address is
// refused by the dialer, after the URL itself has passed.
func TestFetch_RedirectHopDialGuard(t *testing.T) {
	t.Parallel()
	var inner atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		inner.Add(1)
		_, _ = w.Write([]byte("internal"))
	}))
	t.Cleanup(private.Close)
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "http://inner.example.org/", http.StatusFound)
	}))
	t.Cleanup(public.Close)
	host := func(s *httptest.Server) string { u, _ := url.Parse(s.URL); return u.Host }
	guard := guardedDialer()
	f := newHTTPFetcher(testFetcherConfig(), func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "public.example.org:80" {
			return (&net.Dialer{}).DialContext(ctx, network, host(public))
		}
		return guard(ctx, network, host(private)) // "resolves" to 127.0.0.1
	})
	// A redirect policy that does not read the target's robots.txt first
	// (robots.txt itself), so that the hop reaches the dialer.
	pol := fetchPolicy{maxRequests: 6, maxBytes: 1 << 10}
	if _, err := f.get(t.Context(), FetchRequest{URL: "http://public.example.org/"}, pol); !errors.Is(err, ErrBlocked) {
		t.Errorf("redirect to a private address = %v, want ErrBlocked", err)
	}
	if inner.Load() != 0 {
		t.Errorf("the private server was asked %d times", inner.Load())
	}
}

// TestFetch_RobotsConditionalGetAndLimits: robots.txt is read once per
// host (a disallowed path is refused, a 404 robots allows, a 5xx refuses),
// the User-Agent is the bot's, a matching ETag gives 304, a body over the
// limit and an unexpected content type are errors.
func TestFetch_RobotsConditionalGetAndLimits(t *testing.T) {
	t.Parallel()
	var robots, agentOK atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		robots.Add(1)
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /private\nCrawl-delay: 15\n"))
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("User-Agent"), "KoroBot/1.0") {
			agentOK.Add(1)
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<p>ok</p>"))
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(strings.Repeat("x", 4<<10)))
	})
	mux.HandleFunc("/pdf", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	f := newHTTPFetcher(testFetcherConfig(), loopbackDialer())
	f.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	base := "http://site.example.org"
	ctx := t.Context()
	if v, err := f.Robots(ctx, base+"/private/x"); err != nil || v.Allowed {
		t.Fatalf("private = %+v %v", v, err)
	}
	if v, err := f.Robots(ctx, base+"/page"); err != nil || !v.Allowed || v.CrawlDelay != 15*time.Second {
		t.Fatalf("page = %+v %v", v, err)
	}
	if robots.Load() != 1 {
		t.Fatalf("robots.txt read %d times, want once per host", robots.Load())
	}
	p, err := f.Fetch(ctx, FetchRequest{URL: base + "/page", Accept: acceptHTML})
	if err != nil || p.Status != 200 || p.ETag != `"v1"` || string(p.Body) != "<p>ok</p>" || p.ContentType != "text/html" {
		t.Fatalf("page = %+v %v", p, err)
	}
	if p, err := f.Fetch(ctx, FetchRequest{URL: base + "/page", ETag: `"v1"`, Accept: acceptHTML}); err != nil || !p.NotModified {
		t.Fatalf("conditional GET = %+v %v", p, err)
	}
	if agentOK.Load() != 2 {
		t.Fatalf("User-Agent seen %d times", agentOK.Load())
	}
	if _, err := f.Fetch(ctx, FetchRequest{URL: base + "/big", Accept: acceptHTML}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("big = %v", err)
	}
	if _, err := f.Fetch(ctx, FetchRequest{URL: base + "/pdf", Accept: acceptHTML}); !errors.Is(err, ErrContentType) {
		t.Fatalf("pdf = %v", err)
	}
	if p, err := f.Fetch(ctx, FetchRequest{URL: base + "/missing"}); err != nil || p.Status != 404 {
		t.Fatalf("missing = %+v %v", p, err)
	}

	// A 5xx robots.txt refuses for this run; a 404 one allows everything.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(down.Close)
	du, _ := url.Parse(down.URL)
	g := newHTTPFetcher(testFetcherConfig(), loopbackDialer())
	g.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, du.Host)
	}
	if v, err := g.Robots(ctx, "http://down.example.org/x"); err != nil || v.Allowed || !v.Unreachable {
		t.Fatalf("5xx robots = %+v %v, want unreachable (not fetched, nothing decided)", v, err)
	}
}

// TestFetch_SocialAndShortenerHostsNeverFetched (BE-216, saha testi B-20):
// a social network or a link shortener (a subdomain included) is never a
// source; a club site redirecting to one is refused at the hop (ErrBlocked,
// nothing read from it); a list entry whose site is one opens no events
// source; an ordinary same-site redirect still works.
func TestFetch_SocialAndShortenerHostsNeverFetched(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"https://www.instagram.com/kulup/", "https://l.instagram.com/?u=x", "https://bit.ly/3abc",
		"https://t.co/xyz", "https://linktr.ee/kulup/x", "https://mobile.x.com/kulup", "https://lnkd.in/abc"} {
		if _, _, err := ParseSourceURL(raw); !errors.Is(err, ErrBlocked) {
			t.Errorf("ParseSourceURL(%q) = %v, want ErrBlocked", raw, err)
		}
		if _, _, ok := fetchableSite(raw); ok {
			t.Errorf("fetchableSite(%q) = true", raw)
		}
	}
	// BE-223: a Linktree page is fetched for its adapter only (checkSource);
	// it is never a club's site.
	if _, _, err := ParseSourceURL("https://linktr.ee/kulup"); err != nil {
		t.Errorf("a Linktree page was refused: %v", err)
	}
	if _, _, ok := fetchableSite("https://linktr.ee/kulup"); ok {
		t.Error("a Linktree page became a club's site")
	}
	if _, _, err := ParseSourceURL("https://bitlyclub.example.org/"); err != nil {
		t.Errorf("a host that only contains a shortener's name was refused: %v", err)
	}

	var club, other atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Host {
		case "kulup.example.org":
			club.Add(1)
			switch r.URL.Path {
			case "/instagram":
				http.Redirect(w, r, "https://www.instagram.com/kulup/", http.StatusFound)
			case "/short":
				http.Redirect(w, r, "http://bit.ly/3abc", http.StatusMovedPermanently)
			case "/old":
				http.Redirect(w, r, "/etkinlikler", http.StatusMovedPermanently)
			default:
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<main><p>Etkinlikler</p></main>"))
			}
		default:
			other.Add(1)
			_, _ = w.Write([]byte("profile"))
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	f := newHTTPFetcher(testFetcherConfig(), loopbackDialer())
	f.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host) // every name reaches the test server
	}
	for _, path := range []string{"/instagram", "/short"} {
		if _, err := f.Fetch(t.Context(), FetchRequest{URL: "http://kulup.example.org" + path, Accept: acceptHTML}); !errors.Is(err, ErrBlocked) {
			t.Errorf("redirect %s = %v, want ErrBlocked", path, err)
		}
	}
	if other.Load() != 0 {
		t.Fatalf("a social or short link host was requested %d times", other.Load())
	}
	p, err := f.Fetch(t.Context(), FetchRequest{URL: "http://kulup.example.org/old", Accept: acceptHTML})
	if err != nil || p.Status != 200 || !strings.HasSuffix(p.URL, "/etkinlikler") {
		t.Fatalf("same-site redirect = %+v %v", p, err)
	}
	// Four pages and the robots.txt asked for /etkinlikler (BE-249).
	if club.Load() != 5 {
		t.Fatalf("club site requests = %d, want 5", club.Load())
	}
}

// robotsWeb is a local web of several hosts for the redirect tests: every
// name reaches one loopback server, which answers by host and path and
// records the requests ("host/path") in order. A route is a status, a body
// or a redirect target; an unknown path is a 404 (robots.txt: allow all).
type robotsWeb struct {
	routes map[string]robotsRoute

	mu   sync.Mutex
	seen []string
}

type robotsRoute struct {
	status   int
	location string
	ctype    string
	body     string
}

func (w *robotsWeb) requests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.seen)
}

func newRobotsWeb(t *testing.T, routes map[string]robotsRoute) (*robotsWeb, *HTTPFetcher) {
	t.Helper()
	web := &robotsWeb{routes: routes}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Host + r.URL.RequestURI()
		web.mu.Lock()
		web.seen = append(web.seen, key)
		web.mu.Unlock()
		route, ok := web.routes[key]
		switch {
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		case route.location != "":
			http.Redirect(w, r, route.location, http.StatusFound)
		default:
			if route.ctype == "" {
				route.ctype = "text/html"
			}
			w.Header().Set("Content-Type", route.ctype)
			w.WriteHeader(max(route.status, http.StatusOK))
			_, _ = w.Write([]byte(route.body))
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	f := newHTTPFetcher(testFetcherConfig(), func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	})
	return web, f
}

// TestFetch_RedirectTargetAsksRobots (BE-249, DOC-004 K-f): every hop of a
// redirect chain is asked of its own host's robots.txt, with its own path
// and query, before the request is sent: a refused hop is never requested.
func TestFetch_RedirectTargetAsksRobots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		routes map[string]robotsRoute
		never  string // must not be requested
	}{
		{"another host", map[string]robotsRoute{
			"a.example.org/start":      {location: "http://b.example.org/closed/x"},
			"b.example.org/robots.txt": {body: "User-agent: KoroBot\nDisallow: /closed\n"},
			"b.example.org/closed/x":   {body: "read"},
		}, "b.example.org/closed/x"},
		{"same host, another path", map[string]robotsRoute{
			"a.example.org/robots.txt": {body: "User-agent: *\nDisallow: /closed\n"},
			"a.example.org/start":      {location: "/closed/x"},
			"a.example.org/closed/x":   {body: "read"},
		}, "a.example.org/closed/x"},
		{"the query counts", map[string]robotsRoute{
			"a.example.org/robots.txt":   {body: "User-agent: *\nDisallow: /*?print=\n"},
			"a.example.org/start":        {location: "/page?print=1"},
			"a.example.org/page?print=1": {body: "read"},
		}, "a.example.org/page?print=1"},
		{"a middle hop", map[string]robotsRoute{
			"a.example.org/start":      {location: "http://b.example.org/via"},
			"b.example.org/robots.txt": {body: "User-agent: *\nDisallow: /via\n"},
			"b.example.org/via":        {location: "http://c.example.org/open"},
			"c.example.org/open":       {body: "read"},
		}, "b.example.org/via"},
		{"the last hop", map[string]robotsRoute{
			"a.example.org/start":      {location: "http://b.example.org/via"},
			"b.example.org/via":        {location: "http://c.example.org/closed"},
			"c.example.org/robots.txt": {body: "User-agent: *\nDisallow: /\n"},
			"c.example.org/closed":     {body: "read"},
		}, "c.example.org/closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			web, f := newRobotsWeb(t, tc.routes)
			start := "http://a.example.org/start"
			if v, err := f.Robots(t.Context(), start); err != nil || !v.Allowed {
				t.Fatalf("start = %+v %v, want allowed", v, err)
			}
			p, err := f.Fetch(t.Context(), FetchRequest{URL: start, Accept: acceptHTML})
			if !errors.Is(err, ErrRobotsDenied) || p.Status != 0 || len(p.Body) != 0 {
				t.Errorf("fetch = %q %v, want ErrRobotsDenied", p.Body, err)
			}
			if seen := web.requests(); slices.Contains(seen, tc.never) {
				t.Errorf("refused hop requested: %v", seen)
			}
		})
	}
}

// TestFetch_RedirectRobotsAllowedAndCached (BE-249): an allowed chain is
// read to its end; a host's robots.txt is asked once before its first page
// and kept for the next hop and the next fetch; a missing one (404) allows.
func TestFetch_RedirectRobotsAllowedAndCached(t *testing.T) {
	t.Parallel()
	web, f := newRobotsWeb(t, map[string]robotsRoute{
		"a.example.org/start":      {location: "http://b.example.org/one"},
		"b.example.org/robots.txt": {body: "User-agent: *\nDisallow: /closed\n"},
		"b.example.org/one":        {location: "/two"},
		"b.example.org/two":        {body: "read"},
	})
	for range 2 {
		p, err := f.Fetch(t.Context(), FetchRequest{URL: "http://a.example.org/start", Accept: acceptHTML})
		if err != nil || string(p.Body) != "read" || p.URL != "http://b.example.org/two" {
			t.Fatalf("fetch = %+v %v", p, err)
		}
	}
	want := []string{"a.example.org/start", "b.example.org/robots.txt", "b.example.org/one", "b.example.org/two",
		"a.example.org/start", "b.example.org/one", "b.example.org/two"}
	if seen := web.requests(); !slices.Equal(seen, want) {
		t.Fatalf("requests = %v, want %v", seen, want)
	}
}

// TestFetch_RedirectRobotsUnreachable (BE-249): a target whose robots.txt
// answers 5xx is not requested this time, as for a source's own host; it is
// asked again on the next fetch (a failure is not kept).
func TestFetch_RedirectRobotsUnreachable(t *testing.T) {
	t.Parallel()
	web, f := newRobotsWeb(t, map[string]robotsRoute{
		"a.example.org/start":      {location: "http://b.example.org/page"},
		"b.example.org/robots.txt": {status: http.StatusServiceUnavailable},
		"b.example.org/page":       {body: "read"},
	})
	for range 2 {
		if _, err := f.Fetch(t.Context(), FetchRequest{URL: "http://a.example.org/start"}); !errors.Is(err, ErrRobotsUnreachable) {
			t.Fatalf("fetch = %v, want ErrRobotsUnreachable", err)
		}
	}
	want := []string{"a.example.org/start", "b.example.org/robots.txt", "a.example.org/start", "b.example.org/robots.txt"}
	if seen := web.requests(); !slices.Equal(seen, want) {
		t.Fatalf("requests = %v, want %v", seen, want)
	}
}

// TestFetch_RedirectGuardBeforeRobots (BE-249): the guard comes first. A
// target it refuses (private address, social network, odd port) gets no
// robots.txt request either, and a page's chain keeps its bound.
func TestFetch_RedirectGuardBeforeRobots(t *testing.T) {
	t.Parallel()
	for _, to := range []string{"http://169.254.169.254/latest/meta-data/", "http://www.instagram.com/kulup/",
		"http://b.example.org:8080/x", "http://intranet/x"} {
		web, f := newRobotsWeb(t, map[string]robotsRoute{"a.example.org/start": {location: to}})
		if _, err := f.Fetch(t.Context(), FetchRequest{URL: "http://a.example.org/start"}); !errors.Is(err, ErrBlocked) {
			t.Errorf("redirect to %s = %v, want ErrBlocked", to, err)
		}
		if seen := web.requests(); len(seen) != 1 {
			t.Errorf("redirect to %s requested %v", to, seen)
		}
	}
	web, f := newRobotsWeb(t, map[string]robotsRoute{"a.example.org/loop": {location: "/loop"}})
	if _, err := f.Fetch(t.Context(), FetchRequest{URL: "http://a.example.org/loop"}); !errors.Is(err, ErrBlocked) {
		t.Errorf("loop = %v, want ErrBlocked", err)
	}
	pages := slices.DeleteFunc(web.requests(), func(s string) bool { return strings.HasSuffix(s, "/robots.txt") })
	if len(pages) != maxPageRequests {
		t.Errorf("loop requested %d pages, want %d", len(pages), maxPageRequests)
	}
}

// TestRobots_RedirectedRobotsFile (BE-249; RFC 9309 §2.3.1.2): a robots.txt
// is followed through five redirects, to another host without asking there,
// and its rules hold for the host first asked; a sixth redirect or a target
// the guard refuses leaves it unreachable (nothing is fetched).
func TestRobots_RedirectedRobotsFile(t *testing.T) {
	t.Parallel()
	_, f := newRobotsWeb(t, map[string]robotsRoute{
		"a.example.org/robots.txt":    {location: "http://www.example.org/r1"},
		"www.example.org/robots.txt":  {body: "User-agent: *\nDisallow: /\n"},
		"www.example.org/r1":          {location: "/r2"},
		"www.example.org/r2":          {location: "/r3"},
		"www.example.org/r3":          {location: "/r4"},
		"www.example.org/r4":          {location: "/r5"},
		"www.example.org/r5":          {body: "User-agent: *\nDisallow: /closed\n"},
		"six.example.org/robots.txt":  {location: "http://six.example.org/r0"},
		"six.example.org/r0":          {location: "http://www.example.org/r1"},
		"ig.example.org/robots.txt":   {location: "http://www.instagram.com/robots.txt"},
		"gone.example.org/robots.txt": {location: "/missing"},
	})
	for _, tc := range []struct {
		url  string
		want RobotsVerdict
	}{
		{"http://a.example.org/open", RobotsVerdict{Allowed: true}},
		{"http://a.example.org/closed/x", RobotsVerdict{}},
		{"http://www.example.org/open", RobotsVerdict{}}, // its own file, not the one a's leads to
		{"http://six.example.org/open", RobotsVerdict{Unreachable: true}},
		{"http://ig.example.org/open", RobotsVerdict{Unreachable: true}},
		{"http://gone.example.org/open", RobotsVerdict{Allowed: true}},
	} {
		if v, err := f.Robots(t.Context(), tc.url); err != nil || v != tc.want {
			t.Errorf("Robots(%s) = %+v %v, want %+v", tc.url, v, err, tc.want)
		}
	}
}

// TestFetch_ProviderMediaRobots (BE-249): an image address a provider
// answered with is not asked of robots.txt while its redirects stay on the
// platforms' CDNs; a redirect leaving them is asked like any page; without
// the flag the CDN is asked too.
func TestFetch_ProviderMediaRobots(t *testing.T) {
	t.Parallel()
	_, f := newRobotsWeb(t, map[string]robotsRoute{
		"b.example.org/robots.txt": {body: "User-agent: *\nDisallow: /\n"},
	})
	cdn, _ := url.Parse("https://scontent.cdninstagram.com/v/a.jpg")
	web, _ := url.Parse("http://b.example.org/a.jpg")
	media := FetchRequest{ProviderMedia: true}
	if err := f.hopAllowed(t.Context(), media, cdn); err != nil {
		t.Errorf("a hop within the CDN = %v, want no robots question", err)
	}
	if err := f.hopAllowed(t.Context(), media, web); !errors.Is(err, ErrRobotsDenied) {
		t.Errorf("a hop off the CDN = %v, want ErrRobotsDenied", err)
	}
	// The test server speaks no TLS: the https robots.txt is unreachable,
	// which shows it was asked.
	if err := f.hopAllowed(t.Context(), FetchRequest{}, cdn); !errors.Is(err, ErrRobotsUnreachable) {
		t.Errorf("a page's hop to the CDN = %v, want its robots.txt asked", err)
	}
}

// requestRecorder is a Fetcher that records its requests and answers 404.
type requestRecorder struct{ reqs []FetchRequest }

func (r *requestRecorder) Robots(context.Context, string) (RobotsVerdict, error) {
	return RobotsVerdict{}, errors.New("robots.txt asked for a provider's image")
}

func (r *requestRecorder) Fetch(_ context.Context, req FetchRequest) (Page, error) {
	r.reqs = append(r.reqs, req)
	return Page{URL: req.URL, Status: http.StatusNotFound}, nil
}

// TestPostImages_MarksProviderMedia (BE-249): a post's images are fetched
// as a provider's media, only from the CDNs.
func TestPostImages_MarksProviderMedia(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	s := &service{d: Deps{Fetcher: rec, Log: slog.New(slog.DiscardHandler)}}
	s.postImages(t.Context(), Source{}, []string{"https://scontent.cdninstagram.com/a.jpg", "https://b.example.org/a.jpg"})
	if len(rec.reqs) != 1 || !rec.reqs[0].ProviderMedia || !cdnImage(rec.reqs[0].URL) {
		t.Fatalf("requests = %+v, want the CDN image as provider media", rec.reqs)
	}
}
