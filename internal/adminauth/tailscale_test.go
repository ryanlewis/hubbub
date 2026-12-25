package adminauth

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeTailscaled serves a LocalAPI whois on a Unix socket, answering from a
// table keyed by peer address. An address missing from the table gets the
// daemon's real answer for a non-tailnet peer: 404.
func fakeTailscaled(t *testing.T, peers map[string]string) string {
	return fakeTailscaledNamed(t, peers, func() string { return "" })
}

// fakeTailscaledNamed also answers for the node itself, whose DNSName it asks
// for each time. With none, the daemon has no answer.
func fakeTailscaledNamed(t *testing.T, peers map[string]string, self func() string) string {
	t.Helper()
	// Not t.TempDir: macOS caps a socket path at 104 bytes and test temp dirs
	// are long enough to blow through it.
	dir, err := os.MkdirTemp("", "ts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/localapi/v0/status" {
			if name := self(); name != "" {
				fmt.Fprintf(w, `{"BackendState":"Running","Self":{"HostName":"Hub (attic)","DNSName":%q},"Peer":null}`, name)
				return
			}
		}
		if r.URL.Path != "/localapi/v0/whois" {
			http.NotFound(w, r)
			return
		}
		body, ok := peers[r.URL.Query().Get("addr")]
		if !ok {
			http.Error(w, "no match for IP:port", http.StatusNotFound)
			return
		}
		w.Write([]byte(body))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func tsRequest(remote string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/admin", nil)
	r.RemoteAddr = remote
	r.Host = "100.64.0.1:8000"
	return r
}

func TestTailscaleIdentifiesAPerson(t *testing.T) {
	sock := fakeTailscaled(t, map[string]string{
		"100.65.0.1:51000": `{"Node":{"Tags":null},"UserProfile":{"ID":42,"LoginName":"ops@github"}}`,
	})
	id, ok := newTailscale(sock).Identify(tsRequest("100.65.0.1:51000"))
	if !ok || id.Email != "ops@github" || id.UserID != "42" {
		t.Fatalf("Identify = %+v, %v; want ops@github / 42", id, ok)
	}
}

func TestTailscaleRefusesTaggedNodes(t *testing.T) {
	// Every server on a tailnet is tagged. A compromised one must not be able
	// to drive the dashboard, so a tag is a refusal even with a login attached.
	sock := fakeTailscaled(t, map[string]string{
		"100.96.0.2:4000": `{"Node":{"Tags":["tag:exe"]},"UserProfile":{"ID":1,"LoginName":"tagged-devices"}}`,
	})
	if id, ok := newTailscale(sock).Identify(tsRequest("100.96.0.2:4000")); ok {
		t.Fatalf("tagged node identified as %+v", id)
	}
}

func TestTailscaleRefusesNonTailnetPeers(t *testing.T) {
	// Loopback is what a local reverse proxy looks like. It must get no
	// identity, or a public route through the proxy reaches /admin.
	// Nor does it get one from the address that the proxy says it speaks for.
	sock := fakeTailscaled(t, map[string]string{
		"100.65.0.1:51000": `{"Node":{},"UserProfile":{"ID":42,"LoginName":"ops@github"}}`,
	})
	r := tsRequest("127.0.0.1:41234")
	r.Header.Set("X-Forwarded-For", "100.65.0.1:51000")
	if id, ok := newTailscale(sock).Identify(r); ok {
		t.Fatalf("loopback peer identified as %+v", id)
	}
}

func TestTailscaleFailsClosedWithoutTheDaemon(t *testing.T) {
	p := newTailscale(filepath.Join(t.TempDir(), "absent.sock"))
	if id, ok := p.Identify(tsRequest("100.65.0.1:51000")); ok {
		t.Fatalf("identified %+v with no tailscaled to ask", id)
	}
}

// A caller that needs an answer sooner than whoisTimeout says so in the request.
func TestTailscaleLooksUpNoLongerThanTheRequestAllows(t *testing.T) {
	hung := make(chan struct{})
	p := newTailscale(fakeTailscaledNamed(t, map[string]string{"100.64.0.7:4000": `{"Node":{},"UserProfile":{"ID":42,"LoginName":"ops@github"}}`}, func() string {
		<-hung
		return ""
	}))
	t.Cleanup(func() { close(hung) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r := tsRequest("100.64.0.7:4000").WithContext(ctx)
	r.Host = "hub"
	start := time.Now()
	if p.RefuseHost(r) == "" {
		t.Error("accepted a name that nobody vouched for")
	}
	if _, ok := p.Identify(r); ok {
		t.Error("identified a request that has run out of time")
	}
	if took := time.Since(start); took > whoisTimeout/2 {
		t.Errorf("took %v", took)
	}
}

func TestTailscaleRefusesGarbageAndEmptyLogins(t *testing.T) {
	sock := fakeTailscaled(t, map[string]string{
		"100.65.0.3:1": `not json`,
		"100.65.0.4:1": `{"Node":{},"UserProfile":{"ID":7,"LoginName":"  "}}`,
	})
	p := newTailscale(sock)
	for _, addr := range []string{"100.65.0.3:1", "100.65.0.4:1"} {
		if id, ok := p.Identify(tsRequest(addr)); ok {
			t.Errorf("%s identified as %+v", addr, id)
		}
	}
}

func TestGuardRefusesAnonymousWhenProviderHasNoLogin(t *testing.T) {
	// A redirect to "" would send the browser back to the page it is on.
	g, err := NewGuard(newTailscale(filepath.Join(t.TempDir(), "absent.sock")), []string{"ops@github"})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	g.Protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the protected handler ran for an anonymous request")
	})).ServeHTTP(rec, tsRequest("127.0.0.1:1"))
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, want no redirect", loc)
	}
}

func TestGuardAdmitsAllowlistedTailnetUser(t *testing.T) {
	sock := fakeTailscaled(t, map[string]string{
		"100.65.0.1:51000": `{"Node":{"Tags":[]},"UserProfile":{"ID":42,"LoginName":"Ops@GitHub"}}`,
	})
	g, err := NewGuard(newTailscale(sock), []string{"ops@github"})
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	g.Protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true })).
		ServeHTTP(httptest.NewRecorder(), tsRequest("100.65.0.1:51000"))
	if !ran {
		t.Error("allowlisted tailnet user was refused")
	}
}

// In tailscale mode an operator is let in at the addresses that are this host's
// own, and the tailnet name is whatever it is at the time.
func TestTailscaleAnswersAtItsOwnAddresses(t *testing.T) {
	const visitor = "100.65.0.1:51000"
	name, lookups := "Hub.Tail0123.ts.net.", 0
	g, err := NewGuard(newTailscale(fakeTailscaledNamed(t, map[string]string{
		visitor: `{"UserProfile":{"ID":42,"LoginName":"ops@github"}}`,
	}, func() string { lookups++; return name })), []string{"ops@github"})
	if err != nil {
		t.Fatal(err)
	}
	try := func(host string, header ...string) int {
		r := tsRequest(visitor)
		r.Host = host
		if len(header) == 2 {
			r.Header.Set(header[0], header[1])
		}
		rec := httptest.NewRecorder()
		g.Protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, r)
		if rec.Code == http.StatusForbidden && rec.Body.String() != tailscaleHosts+"\n" {
			t.Errorf("%q: the refusal says %q", host, rec.Body)
		}
		return rec.Code
	}

	for _, host := range []string{
		"100.64.0.1", "100.64.0.1:8000", "192.0.2.7:8000", "127.0.0.1:8000",
		"[fd7a:115c:a1e0::1]", "[fd7a:115c:a1e0::1]:8000", "[fe80::1%eth0]", "[fe80::1%eth0]:8000",
		"localhost", "localhost:8000", "LocalHost.:8000",
	} {
		if code := try(host); code != http.StatusOK {
			t.Errorf("%q: %d, want 200", host, code)
		}
	}
	if lookups != 0 {
		t.Errorf("asked tailscaled for the name %d times without needing it", lookups)
	}
	names := []string{"hub", "hub:8000", "HUB", "hub.", "hub.tail0123.ts.net", "hub.tail0123.ts.net:8000", "Hub.Tail0123.TS.net.", "hub.tail0123.ts.net.:8000"}
	for _, host := range names {
		if code := try(host); code != http.StatusOK {
			t.Errorf("%q: %d, want 200", host, code)
		}
	}
	others := []string{
		"", ":8000", ".", ".:8000", "..", "other.example", "other.example:8000",
		"hub.other.example", "hub.tail0123", "hub.tail0123.ts.net.other.example", "other.tail0123.ts.net", "tail0123.ts.net", "hub..",
		"hub.localhost", "localhost.other.example", "100.64.0.1.other.example", "100.64.0", "0x64.64.0.1",
		"::1", "fd7a:115c:a1e0::1", "[fd7a:115c:a1e0::1", "[fd7a:115c:a1e0::1]x", "[fd7a:115c:a1e0::1]8000", "[fd7a:115c:a1e0::1]:8000x", "[100.64.0.1]", "[hub]", "[]",
		"hub:8000:8000", "hub:http", "100.64.0.1:8000:1", "hub/", "hub other", "ops@hub",
	}
	for _, host := range others {
		if code := try(host); code != http.StatusForbidden {
			t.Errorf("%q: %d, want 403", host, code)
		}
	}
	for _, header := range []string{"X-Forwarded-Host", "X-Forwarded-Server", "Forwarded", "X-Original-Host"} {
		value := "hub"
		if header == "Forwarded" {
			value = "host=hub"
		}
		if code := try("other.example", header, value); code != http.StatusForbidden {
			t.Errorf("with %s: %d, want 403", header, code)
		}
		if code := try("hub", header, "other.example"); code != http.StatusOK {
			t.Errorf("own name with another in %s: %d, want 200", header, code)
		}
	}

	// Renamed while the hub runs.
	name = "attic.tail0123.ts.net."
	if old, now, full := try("hub"), try("attic"), try("attic.tail0123.ts.net:8000"); old != http.StatusForbidden || now != http.StatusOK || full != http.StatusOK {
		t.Errorf("after a rename: old name %d, new %d and %d", old, now, full)
	}
	// No answer: no name is known, and an address still works.
	name = ""
	if byName, byIP := try("attic"), try("100.64.0.1:8000"); byName != http.StatusForbidden || byIP != http.StatusOK {
		t.Errorf("without an answer: by name %d, by address %d", byName, byIP)
	}
	// A node without a name has none, not an empty one.
	name = "."
	for _, host := range []string{"", ".", ":8000", "hub"} {
		if code := try(host); code != http.StatusForbidden {
			t.Errorf("nameless, %q: %d, want 403", host, code)
		}
	}
}

// Whoever is not an operator gets the same answer at any address, and costs no
// second lookup.
func TestTheHostIsOnlyLookedAtForAnOperator(t *testing.T) {
	lookups := 0
	g, err := NewGuard(newTailscale(fakeTailscaledNamed(t, map[string]string{
		"100.65.0.2:1": `{"UserProfile":{"ID":7,"LoginName":"someone@github"}}`,
	}, func() string { lookups++; return "hub.tail0123.ts.net." })), []string{"ops@github"})
	if err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{"127.0.0.1:1", "100.65.0.2:1"} {
		var answers []string
		for _, host := range []string{"100.64.0.1", "other.example"} {
			r := tsRequest(remote)
			r.Host = host
			rec := httptest.NewRecorder()
			g.Protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Errorf("%s was let in at %s", remote, host)
			})).ServeHTTP(rec, r)
			answers = append(answers, fmt.Sprint(rec.Code, rec.Body))
		}
		if answers[0] != answers[1] {
			t.Errorf("%s: answers differ by address: %q", remote, answers)
		}
	}
	if lookups != 0 {
		t.Errorf("asked tailscaled for the name %d times", lookups)
	}
}

func TestExeDevAnswersAtAnyAddress(t *testing.T) {
	g := guard(t, "ops@example.com")
	r := req(map[string]string{headerEmail: "ops@example.com"})
	for _, host := range []string{"other.example", "100.64.0.1", ""} {
		r.Host = host
		if _, err := g.Identity(r); err != nil {
			t.Errorf("%q: %v", host, err)
		}
	}
}
