// Package adminauth gates the admin dashboard behind an identity provider.
//
// The provider is a seam rather than a hardcoded integration: hubbub's core is
// platform-agnostic, and "who is allowed to change key permissions" is exactly
// the sort of question whose answer is a property of where the hub is
// deployed. exe-dev and tailscale are the ones there are; another is a file in
// this package, not a change to any handler.
//
// There is deliberately no rolled login here. No passwords, no sessions, no
// cookies, no reset flow: the deployment already has an identity system in
// front of it, and re-implementing one badly is the failure this design avoids.
package adminauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Identity is who the provider says is making a request.
type Identity struct {
	Email  string
	UserID string
}

// Provider resolves a request to an identity, and knows where to send someone
// who does not yet have one.
type Provider interface {
	// Identify returns the caller's identity, or false if the request carries
	// none. It must never fabricate one.
	Identify(r *http.Request) (Identity, bool)
	// RefuseHost says why an identity does not count on a request addressed to
	// this Host, or "" if it does. The text is for the operator who is refused,
	// so it says where to go instead. It never repeats the Host.
	RefuseHost(r *http.Request) string
	// LoginURL is where an anonymous browser is sent to acquire an identity.
	// returnPath is where it should land afterwards. "" means the provider has
	// no login flow to send anyone to, and the request is refused instead.
	LoginURL(returnPath string) string
	// Warning is a startup line describing what the provider assumes about its
	// deployment, or "" if it assumes nothing. Trust in a header is only ever
	// valid under conditions the binary cannot check for itself, so it says so
	// out loud rather than leaving the assumption implicit.
	Warning() string
}

type factory func() Provider

var registry = map[string]factory{}

// Register adds a provider under a config name, mirroring adapter.Register.
// Called from init(), so the map needs no lock.
func Register(name string, f factory) { registry[name] = f }

// New builds the provider named in config.
func New(name string) (Provider, error) {
	f, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("unknown admin auth provider %q (known: %s)", name, strings.Join(Names(), ", "))
	}
	return f(), nil
}

// Names lists the registered provider names, sorted.
func Names() []string {
	ns := make([]string, 0, len(registry))
	for n := range registry {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	return ns
}

// Guard admits only allowlisted identities.
type Guard struct {
	Provider Provider
	// allowed is lower-cased for comparison; addresses are matched whole.
	allowed map[string]struct{}
	// Denied, if set, renders the 403 body. Left nil in tests.
	Denied func(w http.ResponseWriter, r *http.Request, email string)
	// HostRefused, if set, is told of a request that Protect refused for its
	// Host, so that it can be logged.
	HostRefused func(r *http.Request, id Identity, err HostError)
}

// NewGuard builds a Guard over an allowlist.
//
// An empty allowlist is an error, not "allow everyone". A missing allowlist is
// overwhelmingly a half-finished config rather than an intent to publish key
// management to the internet, and this codebase already fails closed on the
// same shape elsewhere — an explicit "channels": [] is a 400, never a
// fall-through to every channel.
func NewGuard(p Provider, allowed []string) (*Guard, error) {
	if p == nil {
		return nil, fmt.Errorf("admin auth provider is required")
	}
	set := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		set[a] = struct{}{}
	}
	if len(set) == 0 {
		return nil, fmt.Errorf("admin allowed_emails is empty; refusing to start rather than admit everyone")
	}
	return &Guard{Provider: p, allowed: set}, nil
}

// Permits reports whether an address is on the allowlist. Matching is
// case-insensitive on the whole address: mail addresses are not case-sensitive
// in the part that matters here, and an operator who types their address with
// a capital should not be locked out of their own hub.
func (g *Guard) Permits(email string) bool {
	_, ok := g.allowed[strings.ToLower(strings.TrimSpace(email))]
	return ok
}

// Why Identity lets nobody in. They are apart because the answers are: an
// anonymous visitor is sent to log in, and one who is logged in but not
// permitted is told who they are. The third is a HostError.
var (
	ErrAnonymous    = errors.New("no identity on this request")
	ErrNotPermitted = errors.New("not on the allowlist")
)

// HostError is a provider's reason for not counting an identity on a request
// for the Host it was addressed to.
type HostError string

func (e HostError) Error() string { return string(e) }

// Identity returns the authenticated, allowlisted identity for a request. With
// an error nobody is let in, and the identity is only who was refused.
//
// The Host comes last: it can take the provider a lookup, and anyone who is not
// an operator gets the answer they would get at any other address.
func (g *Guard) Identity(r *http.Request) (Identity, error) {
	id, ok := g.Provider.Identify(r)
	if !ok {
		return Identity{}, ErrAnonymous
	}
	if !g.Permits(id.Email) {
		return id, ErrNotPermitted
	}
	if reason := g.Provider.RefuseHost(r); reason != "" {
		return id, HostError(reason)
	}
	return id, nil
}

type contextKey struct{}

// FromContext returns the identity Protect let through. There is none on a
// request that did not pass it, whatever the request says about itself.
//
// Handlers read this instead of asking the provider again. A second answer can
// differ from the one that opened the door, and a provider that has to look it
// up gives none once the client has hung up.
func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	return id, ok
}

// Protect wraps a handler so only allowlisted identities reach it, and hands it
// the one it verified; see FromContext.
func (g *Guard) Protect(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := g.Identity(r)
		var wrongHost HostError
		switch {
		case errors.Is(err, ErrAnonymous) && g.Provider.LoginURL(r.URL.EscapedPath()) == "":
			// Nowhere to send them. Redirecting to the page itself would loop,
			// and the way in (joining a network, say) is outside this hub.
			http.Error(w, "no identity on this request; this dashboard has no login page to send you to", http.StatusForbidden)
		case errors.Is(err, ErrAnonymous):
			// A redirect, not a 401: the visitor is a browser that can go and
			// get an identity. Only the path is echoed back into the login
			// URL — never the query, which is where a hostile link would put
			// its payload.
			http.Redirect(w, r, g.Provider.LoginURL(r.URL.EscapedPath()), http.StatusFound)
		case errors.As(err, &wrongHost):
			if g.HostRefused != nil {
				g.HostRefused(r, id, wrongHost)
			}
			http.Error(w, wrongHost.Error(), http.StatusForbidden)
		case err != nil:
			// Name the address that was refused. A blank wall here is
			// genuinely hard to diagnose: the usual cause is being logged in
			// as the wrong one of your own accounts, and you cannot tell that
			// from a bare 403.
			if g.Denied != nil {
				g.Denied(w, r, id.Email)
				return
			}
			http.Error(w, fmt.Sprintf("%s is not permitted to administer this hub", id.Email), http.StatusForbidden)
		default:
			verified := r.WithContext(context.WithValue(r.Context(), contextKey{}, id))
			h.ServeHTTP(w, verified)
			// net/http removes the temporary files of a large form when the
			// request is done, and looks for them on the one it started with.
			r.MultipartForm = verified.MultipartForm
		}
	})
}
