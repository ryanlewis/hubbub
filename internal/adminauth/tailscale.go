package adminauth

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

func init() {
	Register("tailscale", func() Provider { return newTailscale(tailscaledSocket) })
}

// tailscaledSocket is where tailscaled serves its LocalAPI on Linux. It is a
// convention of the tailscale packages rather than something hubbub can be
// told, so it is fixed here; a host that moved it can symlink it back.
const tailscaledSocket = "/var/run/tailscale/tailscaled.sock"

// whoisTimeout bounds the LocalAPI lookup that every /admin request makes, and
// the one for this node's own name. The daemon answers from memory in well under
// a millisecond; a lookup that takes longer than this is a wedged daemon, and an
// admin page that hangs on it is worse than one that refuses.
const whoisTimeout = 2 * time.Second

// tailscale identifies a request by asking tailscaled who owns the peer
// address it came from.
//
// Unlike exe-dev it trusts no header at all. The identity comes from the
// WireGuard key that carried the packet, so it cannot be forged by a client
// and survives being reached directly — the property exe-dev lacks off its
// proxy. The trade is reach: only a request whose TCP peer is a tailnet node
// has an identity. Anything relayed by a local reverse proxy arrives from
// loopback, gets no answer from whois, and is refused, which is what keeps
// /admin off a public route even if the proxy forgets to block it.
type tailscale struct {
	client *http.Client
}

func newTailscale(socket string) tailscale {
	return tailscale{client: &http.Client{
		Timeout: whoisTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}}
}

// whois is the subset of the LocalAPI's apitype.WhoIsResponse used here.
type whois struct {
	Node struct {
		Tags []string `json:"Tags"`
	} `json:"Node"`
	UserProfile struct {
		ID        int64  `json:"ID"`
		LoginName string `json:"LoginName"`
	} `json:"UserProfile"`
}

// ask reads one LocalAPI answer, and reports whether there was one.
func (t tailscale) ask(ctx context.Context, path string, into any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/"+path, nil)
	if err != nil {
		return false
	}
	// tailscaled ignores this on its Unix socket and demands it over TCP; it
	// costs nothing to send and keeps the request valid either way.
	req.Header.Set("Sec-Tailscale", "localapi")
	resp, err := t.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into) == nil
}

func (t tailscale) Identify(r *http.Request) (Identity, bool) {
	var w whois
	// A 404 is "no tailnet node owns that address" — loopback, the LAN, a
	// proxy. It is the expected answer for every non-tailnet request.
	if !t.ask(r.Context(), "whois?"+url.Values{"addr": {r.RemoteAddr}}.Encode(), &w) {
		return Identity{}, false
	}
	// A tagged node is a machine, not a person: its UserProfile is the
	// placeholder "tagged-devices". Every server on the tailnet is tagged, so
	// admitting them would hand the dashboard to whichever box gets
	// compromised first.
	if len(w.Node.Tags) > 0 {
		return Identity{}, false
	}
	login := strings.TrimSpace(w.UserProfile.LoginName)
	if login == "" {
		return Identity{}, false
	}
	return Identity{Email: login, UserID: strconv.FormatInt(w.UserProfile.ID, 10)}, true
}

// tailscaleHosts is what an operator reads who used another address. It does not
// give the name. Nor does it send anyone to localhost or a LAN address: those
// count, but a request made there directly has no tailnet peer to identify.
const tailscaleHosts = "the dashboard does not answer at this address; open it at the host's Tailscale IP address or its Tailscale name"

// RefuseHost ties an operator's identity to the addresses that are known to be
// this host's own: any IP address, localhost (the near end of a tunnel to it),
// and the name the tailnet gives it.
//
// The name is asked for on each request that uses one, so a renamed node is
// reachable under its new name at once. If that lookup fails no name is known,
// and only an IP address or localhost is accepted.
func (t tailscale) RefuseHost(r *http.Request) string {
	name, ip := parseHost(r.Host)
	if ip || name == "localhost" || name != "" && slices.Contains(t.ownNames(r.Context()), name) {
		return ""
	}
	return tailscaleHosts
}

// ownNames is this node's full name in the tailnet, and the first label of it,
// which is what MagicDNS lets people type.
func (t tailscale) ownNames(ctx context.Context) []string {
	var status struct{ Self struct{ DNSName string } }
	if !t.ask(ctx, "status?peers=false", &status) {
		return nil
	}
	full := strings.ToLower(strings.TrimSuffix(status.Self.DNSName, "."))
	short, _, _ := strings.Cut(full, ".")
	return []string{full, short}
}

// parseHost returns the name in a Host header, in lower case and without its
// port or trailing dot, or reports that it is an IP address. A malformed one is
// neither: the name is empty.
func parseHost(host string) (name string, ip bool) {
	digits := func(s string) bool { return strings.Trim(s, "0123456789") == "" }
	if v6, ok := strings.CutPrefix(host, "["); ok {
		v6, rest, closed := strings.Cut(v6, "]")
		port, colon := strings.CutPrefix(rest, ":")
		addr, err := netip.ParseAddr(v6)
		return "", closed && err == nil && addr.Is6() && (rest == "" || colon && digits(port))
	}
	name, port, _ := strings.Cut(host, ":")
	if !digits(port) {
		return "", false
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	addr, err := netip.ParseAddr(name)
	return name, err == nil && addr.Is4()
}

// LoginURL is empty: there is no login to send a browser to. Joining the
// tailnet is the login, and it happens outside any page this hub can serve.
func (tailscale) LoginURL(string) string { return "" }

func (tailscale) Warning() string {
	return "admin auth asks tailscaled who owns each request's peer address, so /admin answers only to people " +
		"reaching this host over the tailnet, at its Tailscale IP address or its Tailscale name; allowed_emails holds Tailscale login names (e.g. user@github), " +
		"which are not always email addresses"
}
