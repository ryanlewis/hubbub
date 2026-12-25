package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/adminauth"
	"github.com/ryanlewis/hubbub/internal/confedit"
	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/tomledit"
)

// Admin carries everything the dashboard needs. A nil *Admin on Server means
// no route is registered at all — the same presence-enabled shape as the ops
// listener and the heartbeat.
type Admin struct {
	Guard    *adminauth.Guard
	Keys     *confedit.File
	Channels *confedit.File

	// AllowExec permits writing channels whose settings name a command to run.
	// Off, those are SSH-only: see config.AdminConfig.AllowExecChannels for why
	// the default is the restrictive one.
	AllowExec bool
}

// keyPrefixLen is how much of a bearer key the dashboard will show. Enough to
// tell two keys apart in a list and to match one against a caller's own
// records; nowhere near enough to use.
const keyPrefixLen = 10

// maskedValue is what a credential's text becomes on screen.
const maskedValue = "••••••••"

// maskedSecret is that value as it appears in the settings editor, where it has
// to be a legal TOML string. Left unchanged on submit, it means "keep whatever
// is on disk".
const maskedSecret = `"` + maskedValue + `"`

// newValue follows the mask of a credential that a confirmation would change,
// which would otherwise read the same before and after.
const newValue = " (new value)"

// fileSettings says which values of a config file a browser may see.
//
// The list is of what is public because of what forgetting an entry costs. A
// setting missing from it is masked, and somebody notices; one missing from a
// list of secrets is a live password in the DOM, in bfcache and in whatever the
// operator pastes into next — an exposure the 0600 file on disk never had.
type fileSettings struct {
	public []string
	// keyPrefix shows the start of a credential, which is what matches a line
	// of a diff against the row that asked for the change.
	keyPrefix bool
}

var (
	channelSettings = fileSettings{public: []string{"type", "enabled",
		"server", "topic", // the topic can be a secret, and is shown on purpose
		"host", "port", "username", "from", "from_name", "to", "tls", "helo", "rate_limit_cooldown",
		"command", "args"}}
	callerSettings = fileSettings{keyPrefix: true, public: []string{"channels", "recent", "max_per_hour",
		"defaults", "title", "message", "priority", "tags"}}
)

// settingsOf picks the list for a file. It asks which file rather than taking
// the list as an argument, so a file nobody considered here gets the strict one.
func (s *Server) settingsOf(f *confedit.File) fileSettings {
	if f == s.Admin.Channels {
		return channelSettings
	}
	return callerSettings
}

// hides reports whether the value a name leads to is kept from the browser: any
// but one under names that are all public. A boolean or an empty string is
// nobody's credential.
func (fs fileSettings) hides(name []string, v any) bool {
	if _, isBool := v.(bool); isBool || v == "" {
		return false
	}
	return len(name) == 0 || slices.ContainsFunc(name, func(n string) bool {
		return !slices.Contains(fs.public, strings.ToLower(n))
	})
}

// navIdentityTimeout is how long a public page waits to learn whether its visitor is an
// operator. A provider answers from memory in well under a millisecond. One that hangs
// must not hold up every reader of a page that needs it for a link; the operator can
// still type the address, and /admin itself waits for as long as the provider does.
const navIdentityTimeout = 100 * time.Millisecond

// adminLink reports whether the dashboard belongs in this visitor's navigation.
//
// Deliberately the same question the guard would answer on /admin itself, asked
// early: a link that leads to a login redirect or a 403 is worse than no link,
// and on a hub reachable from the internet the bar would otherwise announce a
// dashboard to every anonymous reader. Safe on a nil *Admin, because the pages
// that call it are served whether or not one is configured. No answer in time counts
// as no.
func (s *Server) adminLink(r *http.Request) bool {
	if s.Admin == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), navIdentityTimeout)
	defer cancel()
	_, err := s.Admin.Guard.Identity(r.WithContext(ctx))
	return err == nil
}

// adminRoutes registers the dashboard. Everything is behind the guard, and
// every mutation is behind the CSRF check as well.
func (s *Server) adminRoutes(mux *http.ServeMux) {
	// http.CrossOriginProtection rejects non-safe cross-origin browser
	// requests using Sec-Fetch-Site, falling back to Origin vs Host. The
	// visitor's browser is holding a proxy session cookie, so a form on
	// another site posting here is a real attack, not a theoretical one.
	csrf := http.NewCrossOriginProtection()

	s.Admin.Guard.HostRefused = func(r *http.Request, id adminauth.Identity, err adminauth.HostError) {
		s.logHostRefusal(r, "admin", id, err)
	}
	protect := func(h http.HandlerFunc) http.Handler {
		return s.Admin.Guard.Protect(h)
	}
	mutate := func(h http.HandlerFunc) http.Handler {
		return s.Admin.Guard.Protect(csrf.Handler(s.wholeForm(h)))
	}

	mux.Handle("GET /admin", protect(s.handleAdmin))
	mux.Handle("GET /admin/{$}", protect(s.handleAdmin))

	mux.Handle("POST /admin/channels", mutate(s.handleChannelCreate))
	mux.Handle("POST /admin/channels/{id}/toggle", mutate(s.handleChannelToggle))
	mux.Handle("POST /admin/channels/{id}/settings", mutate(s.handleChannelSettings))
	mux.Handle("POST /admin/channels/{id}/delete", mutate(s.handleChannelDelete))
	mux.Handle("POST /admin/channels/{id}/test", mutate(s.handleChannelTest))

	mux.Handle("POST /admin/callers", mutate(s.handleCallerCreate))
	mux.Handle("POST /admin/callers/{id}/grants", mutate(s.handleCallerGrants))
	mux.Handle("POST /admin/callers/{id}/rotate", mutate(s.handleCallerRotate))
	mux.Handle("POST /admin/callers/{id}/revoke", mutate(s.handleCallerRevoke))
	mux.Handle("POST /admin/callers/{id}/delete", mutate(s.handleCallerDelete))
}

// logHostRefusal records an operator turned away for the address they used, on
// the same kind of line as every other refusal. No auth failure is counted:
// that is where guessed credentials show up, and this one was good. There is a
// line for every such request, with no limit: only someone on the allowlist gets
// far enough to cause one.
func (s *Server) logHostRefusal(r *http.Request, where string, id adminauth.Identity, err adminauth.HostError) {
	s.Log.Append(dlog.Record{
		Kind:      "auth_fail",
		Actor:     id.Email,
		Peer:      r.RemoteAddr,
		ClaimedIP: clip(r.Header.Get("X-Forwarded-For"), maxClaimedIPBytes),
		Detail:    fmt.Sprintf("%s: host %q: %s", where, clip(r.Host, maxClaimedIPBytes), err),
	})
}

// maxFormMemory is what FormValue would allow a multipart form before it goes
// to disk.
const maxFormMemory = 32 << 20

// wholeForm parses the form before its handler reads anything from it, and
// refuses one that did not arrive complete, or is something else.
//
// FormValue would drop that error and answer "" for every field, and some empty
// fields are a choice: no ticked box on a grants form means no channels. The
// request's context cannot stand in for the check, as a client that left partway
// through the body is only noticed by reading it.
func (s *Server) wholeForm(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// In this order because ParseMultipartForm on its own reports a form that
		// is not multipart and loses the error from reading it.
		err := r.ParseForm()
		if err == nil {
			err = r.ParseMultipartForm(maxFormMemory)
		}
		if errors.Is(err, http.ErrNotMultipart) {
			// ParseForm leaves a body of any other type unread, without an error.
			ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if ct == "application/x-www-form-urlencoded" || r.ContentLength == 0 {
				err = nil
			}
		}
		if err != nil {
			// The error stays out of the page: it can quote what was sent.
			s.fail(w, r, errors.New("the form did not arrive complete, was too large or was not a form at all, so nothing was changed — reload the dashboard and try again"))
			return
		}
		h(w, r)
	}
}

// --- view model -------------------------------------------------------------

type adminView struct {
	Nonce     string
	Chrome    chromeView
	Channels  []adminChannel
	Callers   []adminCaller
	Types     []string
	KeysETag  string
	ChansETag string
	// Set when the file is blank and the hub is not using it, which an empty
	// list would otherwise pass off as nothing being configured.
	KeysBlank  error
	ChansBlank error
	// Set when the file could not be read or does not load. An empty list says
	// nothing about what is in it then, and an edit to it would be refused.
	KeysFailed  bool
	ChansFailed bool
	Notice      string
	Error       string
	NewKey      *newKeyView
	Confirm     *confirmView
	Editing     string

	// live is what the channels are taken from where the text of their file does not
	// say it: their type, their state and which there are to grant.
	live *config.ChannelSet
}

type adminChannel struct {
	ID      string
	Type    string
	Enabled bool
	Body    string // masked
	// Editable is false for a block the editor cannot take apart. The page says
	// so instead of offering a form whose text is not the block's.
	Editable bool
	// Grantees is who can currently send here. Shown on the row itself because
	// it is the blast radius of the Delete button sitting next to it.
	Grantees []string
}

type adminCaller struct {
	ID       string
	Keys     []adminKey
	Channels []string
	Grants   []adminGrant
	// Recent is the delivery-log read grant. Not editable here — it is a
	// hand-edit in keys.toml — but shown, because a permission the dashboard
	// omits is one that gets granted once and forgotten.
	Recent bool
}

type adminKey struct {
	Prefix   string
	Position int    // in the caller's list, from 1; how a form names the key
	Place    string // Position in words, only where another key looks the same
}

// Label is what to call the key in a sentence.
func (k adminKey) Label() string {
	if k.Place == "" {
		return k.Prefix
	}
	return k.Prefix + " (" + k.Place + ")"
}

// adminKeys is a caller's keys as the page shows them. Two that start alike are
// told apart by where they are in the file: more characters would do it too, at
// the price of putting more of a live credential on screen.
func (s *Server) adminKeys(c *config.Caller) []adminKey {
	alike := map[string]int{}
	for _, k := range c.Keys {
		alike[prefixOf(k)]++
	}
	keys := make([]adminKey, len(c.Keys))
	for i, k := range c.Keys {
		keys[i] = adminKey{Prefix: prefixOf(k), Position: i + 1}
		if alike[keys[i].Prefix] > 1 {
			keys[i].Place = fmt.Sprintf("key %d of %d in %s", i+1, len(c.Keys), filepath.Base(s.Admin.Keys.Path))
		}
	}
	return keys
}

type adminGrant struct {
	Channel string
	Granted bool
	// Enabled is the channel's state, not the grant's. A grant on a disabled
	// channel is live config that delivers nothing, which is worth saying next
	// to the tick rather than leaving to be discovered from a delivery log.
	Enabled bool
}

type newKeyView struct {
	CallerID string
	Key      string
}

type confirmView struct {
	Title   string
	Action  string
	File    string // the config file the diff is of, named so the diff is placeable
	Fields  map[string]string
	Diff    []confedit.DiffLine
	Added   int
	Deleted int
	// Destructive colours the Apply button as what it is. Set by the edits that
	// remove something — a spool, a working key — rather than derived from the
	// diff, because a settings save that changes one value also deletes a line.
	Destructive bool
}

// --- rendering --------------------------------------------------------------

func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, v *adminView, status int) {
	tmpl, err := htmlPages()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "admin page unavailable")
		return
	}

	v.Nonce = rand.Text()
	// Not adminLink(r): reaching this render means the guard already let the
	// visitor through, so asking again could only ever disagree with itself.
	v.Chrome = chromeView{
		Nav:     navView{Current: "/admin", Admin: true},
		Version: Version,
		Actor:   actor(r),
	}
	// A save made here is shown before the store has loaded it, or the page would
	// contradict its own notice. A hand edit is not: one caught half-way leaves channels
	// out, and a grant whose box is missing is dropped by the next save.
	set, ours := s.channelsOnDisk()
	if !ours {
		set = s.Store.Channels() // read second, as a load may have just finished
	}
	v.live = set
	// Each on its own: a key has to be revocable while channels.toml is in
	// trouble, and a channel paused while keys.toml is.
	chErr, keyErr := s.fillChannels(v), s.fillCallers(v)
	v.ChansFailed, v.KeysFailed = chErr != nil, keyErr != nil
	for _, err := range []error{chErr, keyErr} {
		if err != nil {
			v.Error = strings.TrimSpace(v.Error + "\n" + errText(err))
		}
	}

	// The dashboard displays live credentials and drives state changes, so it
	// gets the same locked-down policy as /docs plus the form-action it
	// actually needs. No third-party anything, and no framing.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; "+
		"script-src 'nonce-"+v.Nonce+"'; style-src 'nonce-"+v.Nonce+"'; "+
		"img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// A page listing key prefixes and channel credentials must not be held by
	// a shared cache, and must not come back from bfcache after a logout.
	w.Header().Set("Cache-Control", "no-store, private")

	renderPageTemplateStatus(w, tmpl, "admin.html", v, "text/html; charset=utf-8", status)
}

// channelsOnDisk is what channels.toml holds, or nil if it cannot be read or does not
// load. ours says that the dashboard wrote it and the store is yet to load it.
func (s *Server) channelsOnDisk() (set *config.ChannelSet, ours bool) {
	src, _, err := s.Admin.Channels.Read()
	if err != nil {
		return nil, false
	}
	if set, err = config.ParseChannels(src, s.Admin.Channels.Path); err != nil {
		return nil, false
	}
	return set, s.Store.IsLoadingChannels(src)
}

// fillChannels and fillCallers read the config files fresh, in that order. The
// files are the source of truth for the editor — the in-memory store lags a
// hand edit by up to two polls, and it does not retain adapter settings at all.
func (s *Server) fillChannels(v *adminView) error {
	chSrc, chETag, err := s.Admin.Channels.Read()
	if err != nil {
		return fmt.Errorf("reading channels: %w", err)
	}
	v.ChansETag = chETag
	v.ChansBlank = s.refuseBlank(s.Admin.Channels, chSrc)

	for _, id := range tomledit.IDs(chSrc) {
		c := adminChannel{ID: id}
		if lc, ok := v.live.Get(id); ok {
			c.Type, c.Enabled = lc.Type, lc.Enabled
		}
		page, err := editorPage(chSrc, id)
		c.Body, c.Editable = string(page), err == nil
		v.Channels = append(v.Channels, c)
	}
	// The create form offers only what this deployment will actually write.
	// Cosmetic — handleChannelCreate refuses the same types on its own, since a
	// form is a suggestion and the check has to hold against a hand-rolled POST.
	for _, t := range adapter.Types() {
		if s.Admin.AllowExec || !adapter.IsExecutor(t) {
			v.Types = append(v.Types, t)
		}
	}
	// Last, so that the channels which were found are still shown. No edit to the
	// file would be taken until it loads again.
	if err := s.Admin.Channels.Validate(chSrc, s.Admin.Channels.Path); err != nil {
		return fmt.Errorf("reading channels: %w", err)
	}
	return nil
}

func (s *Server) fillCallers(v *adminView) error {
	keySrc, keyETag, err := s.Admin.Keys.Read()
	if err != nil {
		return fmt.Errorf("reading keys: %w", err)
	}
	v.KeysETag = keyETag
	v.KeysBlank = s.refuseBlank(s.Admin.Keys, keySrc)

	ring, err := config.ParseKeys(keySrc, s.Admin.Keys.Path)
	if err != nil {
		return fmt.Errorf("reading keys: %w", err)
	}
	for _, c := range ring.Callers() {
		ac := adminCaller{ID: c.ID, Channels: c.Channels, Recent: c.Recent, Keys: s.adminKeys(c)}
		for _, ch := range v.live.IDs() {
			g := adminGrant{Channel: ch, Granted: c.Permitted(ch)}
			if lc, ok := v.live.Get(ch); ok {
				g.Enabled = lc.Enabled
			}
			ac.Grants = append(ac.Grants, g)
		}
		v.Callers = append(v.Callers, ac)
	}

	// Second pass: the same grants read the other way round. From the file, not
	// s.Store.Keyring(), so both halves of the page agree — the store lags a
	// grant the operator saved a moment ago until the watcher wakes, and one
	// typed into the file by up to two polls.
	for i := range v.Channels {
		for _, c := range ring.Callers() {
			if c.Permitted(v.Channels[i].ID) {
				v.Channels[i].Grantees = append(v.Channels[i].Grantees, c.ID)
			}
		}
	}
	return nil
}

// prefixOf is cut between characters: half of one does not come back from a
// browser as it was sent, and the forms name a key by its prefix.
func prefixOf(key string) string {
	if len(key) <= keyPrefixLen {
		return key
	}
	return notify.TruncateBytes(key, keyPrefixLen, "") + "…"
}

// --- masking ----------------------------------------------------------------

// editorPage is a channel's settings as the editor shows them. A save starts from
// it too, so that each mask stands for the value it stood for on the page.
func editorPage(src []byte, id string) ([]byte, error) {
	body, err := tomledit.Body(src, id)
	if err != nil {
		return nil, err
	}
	// Settings that stand elsewhere, as in [id.auth] above it, can be what says
	// that a value here is a password. There is no telling in a file that does not
	// parse, and no edit to it would be taken.
	var file, own map[string]any
	_, bad := toml.Decode(string(src), &file)
	if _, err := toml.Decode(string(body), &own); bad != nil || err != nil || fmt.Sprint(file[id]) != fmt.Sprint(own) {
		return nil, fmt.Errorf("the settings of %q are not all under its header; edit the file by hand", id)
	}
	below, err := tomledit.Trailing(src, id)
	if err != nil {
		return nil, err
	}
	above, err := tomledit.Leading(src, id)
	if err != nil {
		return nil, err
	}
	// The blank line keeps the two from being read as one list.
	return maskSecrets(body, slices.Concat(above, []byte("\n"), below))
}

// maskSecrets replaces the credentials in a channel's settings with a sentinel
// for display, and touches nothing else, so that text sent back unchanged is the
// text on disk. around is the comments directly above the header and those between
// the settings and the next one: not shown, but a password parked there still
// hides a value that repeats it.
// Any further, and an unrelated setting could hide a public one by chance.
func maskSecrets(body, around []byte) ([]byte, error) {
	values, err := settingValues(body, channelSettings, 0)
	if err != nil {
		return nil, err
	}
	parked, err := settingValues(around, channelSettings, 0)
	if err != nil {
		return nil, err
	}
	hideRepeats(values, parked)
	var masks []settingValue
	for _, v := range values {
		if v.unsure {
			return nil, fmt.Errorf("%s does not read the same to the editor as to the hub — edit the file by hand", v.name)
		}
		if v.secret {
			v.raw = maskedSecret
			masks = append(masks, v)
		}
	}
	page := putValues(body, masks)
	// What comes back is matched up with what is on disk by reading the page
	// again, so a page that reads as something else is not offered.
	again, err := settingValues(page, channelSettings, 0)
	if err != nil {
		return nil, err
	}
	return page, sameValues(values, again)
}

// sameValues checks that a page lists the values it was made from, in order.
func sameValues(values, page []settingValue) error {
	if !slices.EqualFunc(values, page, func(v, p settingValue) bool {
		return v.name == p.name && v.parked == p.parked && (!v.secret || p.text == maskedValue)
	}) {
		return errors.New("a comment in this block reads differently once its values are hidden — edit the file by hand")
	}
	return nil
}

// settingValue is one value in a block's settings, as written.
type settingValue struct {
	start, end int
	block      string // in a whole file
	above      string // and the block whose header it is a comment directly above
	name       string // lower case, dotted where it is nested
	raw        string
	text       string // decoded
	secret     bool
	unsure     bool // the parser reads something else here
	parked     bool // in a comment
	isNew      bool // see maskDiff
	from, to   int  // the whole setting it is part of, or the whole comment
}

// settingValues lists the values in a block's settings, commented-out ones
// included. The elements of a list each have an entry, all under the list's
// name. In a whole file, skip is 1: the first name there is the block's.
//
// Both the editor and the confirmation page hide what this calls a secret, so
// what it finds is held to the parser: the values under a name have to be the
// ones the parser reads there, or they are marked unsure.
func settingValues(body []byte, fs fileSettings, skip int) ([]settingValue, error) {
	var doc map[string]any
	if _, err := toml.Decode(string(body), &doc); err != nil {
		return nil, err
	}
	tokens, err := tomledit.Tokens(body)
	if err != nil {
		return nil, err
	}
	// found less read, by first name: nothing is left where the two agree.
	differ := map[string]map[string]int{}
	count := func(path []string, v any, n int) {
		if differ[path[0]] == nil {
			differ[path[0]] = map[string]int{}
		}
		key := fmt.Sprintf("%q %T %v", path, v, v)
		if differ[path[0]][key] += n; differ[path[0]][key] == 0 {
			delete(differ[path[0]], key)
		}
	}
	eachValue(nil, doc, func(path []string, v any) { count(path, v, -1) })
	first, last := map[string]int{}, map[string]int{}
	decoded := make([]any, len(tokens))
	for i, t := range tokens {
		if t.Path == nil {
			continue
		}
		if _, seen := first[t.Path[0]]; !seen {
			first[t.Path[0]] = t.Start
		}
		last[t.Path[0]] = t.End
		if !t.Comment {
			var one map[string]any
			if _, err := toml.Decode("v = "+string(body[t.Start:t.End]), &one); err != nil {
				return nil, err
			}
			decoded[i] = one["v"]
			count(t.Path, one["v"], 1)
		}
	}

	var out []settingValue
	list, end := "", 0 // see parkedValues; it reaches no further than the next line
	for i, t := range tokens {
		if strings.Trim(string(body[end:t.Start]), " \t\r") != "\n" {
			list = ""
		}
		end = t.End
		raw, path := string(body[t.Start:t.End]), t.Path
		if path == nil {
			path = t.Table
		}
		block, name := strings.Join(path[:min(skip, len(path))], ""), path[min(skip, len(path)):]
		if !t.Comment {
			out = append(out, settingValue{
				start: t.Start, end: t.End, raw: raw,
				block:  block,
				name:   strings.ToLower(strings.Join(name, ".")),
				text:   fmt.Sprint(decoded[i]),
				secret: fs.hides(name, decoded[i]),
				unsure: len(differ[path[0]]) > 0,
				from:   first[path[0]],
				to:     last[path[0]],
			})
			continue
		}
		var values []settingValue
		from, to := t.Start, t.End
		switch {
		case t.Inside && fs.hides(name, nil):
			values = quotedValues(raw, 0, strings.ToLower(strings.Join(name, ".")))
			from, to = first[path[0]], last[path[0]]
		case t.Path == nil:
			values, list = parkedValues(raw, list, fs)
		}
		// Any other comment is a note, whatever it says.
		for _, v := range values {
			v.start, v.end, v.from, v.to = v.start+t.Start, v.end+t.Start, from, to
			v.block, v.parked = block, true
			if skip > 0 && len(t.Above) > 0 {
				v.above = t.Above[0]
			}
			if t.Path == nil && len(name) > 0 { // in a sub-table, whose name counts too
				v.name = strings.ToLower(strings.Join(name, ".")) + "." + v.name
				v.secret = v.secret || v.raw != "true" && v.raw != "false" && fs.hides(name, v.text)
			}
			out = append(out, v)
		}
	}
	hideRepeats(out, out)
	return out, nil
}

// eachValue calls f with every value in a decoded file that holds no others,
// and the names that lead to it.
func eachValue(path []string, v any, f func(path []string, v any)) {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			eachValue(append(slices.Clone(path), k), e, f)
		}
	case []map[string]any:
		for _, e := range v {
			eachValue(path, e, f)
		}
	case []any:
		for _, e := range v {
			eachValue(path, e, f)
		}
	default:
		f(path, v)
	}
}

// strayEntry is the name of an entry that is commented out with no list to say
// what it is an entry of.
const strayEntry = "a commented-out entry"

var (
	quotedText = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'[^']*'`)
	// assigned is a comment up to its first `=` that is not in quotes. An
	// apostrophe after a letter opens none: "# bob's password =".
	assigned = regexp.MustCompile(`^(?:"[^"]*"|[\pL\pN_]'|'[^']*'|[^"'=#])*=`)
)

// parkedValues reads a comment on a line of its own as a commented-out setting,
// or as one line of a list that was commented out over several. It returns none
// when the comment is prose. list is the name of the list that the comment
// above left open, if it did, and open is the same for the next.
func parkedValues(comment, list string, fs fileSettings) (values []settingValue, open string) {
	text := strings.TrimLeft(comment, "# \t")
	if values, err := settingValues([]byte(text), fs, 0); err == nil {
		for i := range values {
			values[i].start += len(comment) - len(text)
			values[i].end += len(comment) - len(text)
		}
		return values, ""
	}
	name := assigned.FindString(text)
	text = text[len(name):]
	rest, _, _ := strings.Cut(quotedText.ReplaceAllString(text, ""), "#")
	entries := strings.Trim(rest, " \t,[]") == ""
	if name == "" {
		if !entries {
			return nil, ""
		}
		if list = cmp.Or(list, strayEntry); fs.hides([]string{list}, nil) {
			values = quotedValues(comment, 0, list)
		}
	} else {
		// It starts like a setting and is not one, for a note after it or an
		// escape TOML does not have. Whatever is quoted is hidden.
		value := strings.TrimSpace(text)
		if len(strings.Fields(strings.Trim(name, "="))) > 1 && (value == "" || !strings.Contains(`"'[{`, value[:1])) {
			return nil, "" // "if x = 1 it's"
		}
		list = strings.ToLower(strings.Trim(name, " \t=\"'"))
		if !entries || !strings.Contains(rest, "[") {
			return quotedStretch(comment, len(comment)-len(text), list), ""
		}
		values = quotedValues(comment, len(comment)-len(text), list)
	}
	if !strings.Contains(rest, "]") {
		open = list
	}
	return values, open
}

// quotedValues lists the quoted strings in a comment, from an offset on, as
// credentials.
func quotedValues(comment string, from int, name string) []settingValue {
	var out []settingValue
	for _, at := range quotedText.FindAllStringIndex(comment[from:], -1) {
		if raw := comment[from+at[0] : from+at[1]]; len(raw) > 2 {
			out = append(out, settingValue{start: from + at[0], end: from + at[1], name: name, raw: raw, text: raw[1 : len(raw)-1], secret: true})
		}
	}
	return out
}

// quotedStretch makes one credential of all there is from the first quote to
// the last, or to the end if one is not closed. Where the strings in between
// begin and end is a guess, and it would be another one once they are masked.
func quotedStretch(comment string, from int, name string) []settingValue {
	const quotes = `"'`
	start, end := strings.IndexAny(comment[from:], quotes), strings.LastIndexAny(comment, quotes)+1
	if start < 0 {
		return nil
	}
	start += from
	if strings.Count(comment[start:], `"`)%2 != 0 || strings.Count(comment[start:], "'")%2 != 0 {
		end = len(comment)
	}
	raw := comment[start:end]
	if strings.Trim(raw, quotes) == "" {
		return nil
	}
	return []settingValue{{start: start, end: end, name: name, raw: raw, text: strings.Trim(raw, quotes), secret: true}}
}

// hideRepeats hides a public value that repeats a hidden one from the same
// block: some services take one token as both user name and password. A comment
// directly above a header counts for both of the blocks it stands between.
func hideRepeats(values, hidden []settingValue) {
	secrets := map[string]bool{}
	for _, v := range hidden {
		if v.secret {
			secrets[v.block+"\x00"+v.text] = true
			if v.above != "" {
				secrets[v.above+"\x00"+v.text] = true
			}
		}
	}
	for i, v := range values {
		if v.raw != "true" && v.raw != "false" && (secrets[v.block+"\x00"+v.text] || v.above != "" && secrets[v.above+"\x00"+v.text]) {
			values[i].secret = true
		}
	}
}

// putValues writes each value's raw text at its place in body.
func putValues(body []byte, values []settingValue) []byte {
	var out []byte
	last := 0
	for _, v := range values {
		out = append(append(out, body[last:v.start]...), v.raw...)
		last = v.end
	}
	return append(out, body[last:]...)
}

// onScreen is what a confirmation shows in place of a credential, over as many
// lines as it was written on, so that the lines of a diff keep their places.
func (fs fileSettings) onScreen(v settingValue) string {
	lines := strings.Count(v.raw, "\n")
	// Anything short enough that a prefix would give most of it away is masked;
	// a 16-byte key is a poor key, but it is still a live one.
	// So is a stretch with quotes in it, which may start with a short one.
	if fs.keyPrefix && lines == 0 && len(v.text) > keyPrefixLen*2 && !strings.ContainsAny(v.text, `"'`) {
		return tomlString(prefixOf(v.text))
	}
	mask := maskedValue
	if v.isNew {
		mask += newValue
	}
	return `"` + mask + strings.Repeat("\n"+mask, lines) + `"`
}

// maskDiff redacts a diff for display.
//
// The diff is of the real bytes: masking the two files first would make a
// changed password diff as no change at all, and the operator would be told
// there was nothing to do while their edit sat unapplied. Its lines are then
// swapped for the masked files' own.
//
// Lines that cannot be shown safely are hidden, not refused. An edit to one
// block, a revoke or a delete above all, must not wait on how another is
// written.
func maskDiff(d []confedit.DiffLine, before, after []byte, fs fileSettings) []confedit.DiffLine {
	had, errBefore := settingValues(before, fs, 1)
	has, errAfter := settingValues(after, fs, 1)
	// What one version hides stays hidden where the other only repeats it.
	hideRepeats(has, had)
	hideRepeats(had, has)
	masked := func(src []byte, values []settingValue, err error) []string {
		var masks []settingValue
		hidden := map[int]bool{}
		for _, v := range values {
			if v.unsure {
				for n := bytes.Count(src[:v.start], []byte("\n")); n <= bytes.Count(src[:v.end], []byte("\n")); n++ {
					hidden[n] = true
				}
			}
			if v.secret {
				v.raw = fs.onScreen(v)
				masks = append(masks, v)
			}
		}
		lines := confedit.Lines(putValues(src, masks))
		for n := range lines {
			if hidden[n] || err != nil {
				lines[n] = maskedValue
			}
		}
		return lines
	}
	b, unmarked := masked(before, had, errBefore), masked(after, has, errAfter)

	// A live value is new where there are more of it than before: a list with
	// one entry made the same as another holds nothing that was not there. A
	// commented-out one is new only if it was nowhere, live or not.
	key := func(v settingValue) string { return fmt.Sprintf("%q", []string{v.block, v.name, v.text}) }
	there, gained := map[string]bool{}, map[string]int{}
	for _, v := range had {
		there[key(v)] = true
		if !v.parked {
			gained[key(v)]--
		}
	}
	for _, v := range has {
		if !v.parked {
			gained[key(v)]++
		}
	}
	for i, v := range has {
		has[i].isNew = v.parked && !there[key(v)] || !v.parked && gained[key(v)] > 0
	}
	a := masked(after, has, errAfter)

	out := make([]confedit.DiffLine, len(d))
	n := 0 // lines of after so far
	for i, l := range d {
		switch l.Op {
		case confedit.Del:
			l.Text, b = b[0], b[1:]
		case confedit.Add:
			l.Text = a[n]
			n++
		case confedit.Same:
			l.Text = b[0]
			// A line can be part of a credential in one file and not the other.
			if unmarked[n] != l.Text {
				l.Text = maskedValue
			}
			b = b[1:]
			n++
		}
		out[i] = l
	}
	return out
}

// unmaskSecrets puts real values back where the operator left the mask alone,
// in a setting or in one they have commented out. page is what the editor
// showed for original.
//
// A mask with no one value to stand for is refused, and so is any other bullet
// that was not on the page: it may be what is left of a mask, and what it stood
// for would be gone. The alternative is to guess, and a wrong guess writes over
// the only copy of the credential.
func unmaskSecrets(submitted, page, original, src []byte) ([]byte, error) {
	onDisk, err := settingValues(original, channelSettings, 0)
	if err != nil {
		return nil, err
	}
	shown, err := settingValues(page, channelSettings, 0)
	if err != nil {
		return nil, err
	}
	if err := sameValues(onDisk, shown); err != nil {
		return nil, err
	}
	values, err := settingValues(submitted, channelSettings, 0)
	if err != nil {
		return nil, fmt.Errorf("your edit: %v", err) // not %w: this text is the operator's own, see errText
	}

	// What each mask on the page stood for, in order, and what is left of them.
	stored, before, after := map[string][]settingValue{}, map[string][]settingValue{}, map[string][]settingValue{}
	var pageMasks, masks []settingValue
	for i, v := range shown {
		if v.text == maskedValue {
			pageMasks = append(pageMasks, v)
			stored[v.name] = append(stored[v.name], onDisk[i])
			before[v.name] = append(before[v.name], v)
		}
	}
	for _, v := range values {
		if v.text == maskedValue {
			masks = append(masks, v)
			after[v.name] = append(after[v.name], v)
		} else if v.secret && strings.Contains(v.text, "•") {
			return nil, fmt.Errorf("%s has a • in it — type the whole value, put back %s to keep the one on disk, or edit the file by hand if the • belongs there", v.name, maskedSecret)
		}
	}

	if line, found := strayBullet(blankOut(submitted, masks), blankOut(page, pageMasks)); found {
		return nil, fmt.Errorf("%s has a • that would be saved as it is, and a hidden value may be lost with it — keep %s as the whole value of a setting, "+
			"or of one commented out on its own line, or edit the file by hand", placeOf(submitted, line), maskedSecret)
	}

	used := map[string]int{}
	for i, m := range masks {
		have := stored[m.name]
		if len(have) == 0 {
			return nil, fmt.Errorf("%s was left as %s but has no value on disk to keep — type a real one", m.name, maskedSecret)
		}
		// One value can only be the one meant. Several look alike on the page,
		// so they are kept only where nothing around them has changed either.
		// An entry of no known list could be one of any.
		was, is := before[m.name], after[m.name]
		if m.name == strayEntry {
			was, is = pageMasks, masks
		}
		if len(after[m.name]) != len(have) ||
			(len(have) > 1 || m.name == strayEntry) && !bytes.Equal(linesAround(page, was), linesAround(submitted, is)) {
			return nil, fmt.Errorf("%s: it is not clear which hidden value each %s stands for — type them in full, or edit the file by hand",
				m.name, maskedSecret)
		}
		v := have[used[m.name]]
		used[m.name]++
		if v.secret && !m.parked && strings.Contains(v.text, maskedValue) {
			return nil, fmt.Errorf("%s holds the mask on disk rather than a credential — type the real one", m.name)
		}
		// Written back with other line endings, it would be another value.
		if tomledit.Normalise(v.raw, src) != v.raw {
			return nil, fmt.Errorf("%s mixes line endings on disk and cannot be kept from here — edit the file by hand", m.name)
		}
		masks[i].raw = v.raw
		if m.parked && strings.Contains(v.raw, "\n") {
			masks[i].raw = tomlString(v.text) // a comment is one line
		}
	}
	out := putValues(submitted, masks)
	return out, checkKept(submitted, out, original)
}

// checkKept is a last look at a restored block, by the parser alone and not by
// how the masks were matched up: a live setting submitted as a mask has to come
// out as a value that was on disk under its name, and several in their order.
// The name may be in a comment only if it was not live, for one uncommented.
func checkKept(submitted, result, original []byte) error {
	read := func(src string, into map[string][]string) error {
		var doc map[string]any
		_, err := toml.Decode(src, &doc)
		eachValue(nil, doc, func(path []string, v any) {
			name := strings.ToLower(strings.Join(path, "."))
			into[name] = append(into[name], fmt.Sprintf("%T %v", v, v))
		})
		return err
	}
	sent, saved, live, parked := map[string][]string{}, map[string][]string{}, map[string][]string{}, map[string][]string{}
	if err := errors.Join(read(string(submitted), sent), read(string(result), saved), read(string(original), live)); err != nil {
		return err
	}
	for _, l := range strings.Split(string(original), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "#") {
			_ = read(strings.TrimLeft(l, "# \t"), parked) // most are prose
		}
	}
	for name, values := range sent {
		onDisk := live[name]
		if len(onDisk) == 0 {
			onDisk = parked[name]
		}
		for i, v := range values {
			if v != "string "+maskedValue {
				continue
			}
			at := -1
			if i < len(saved[name]) {
				at = slices.Index(onDisk, saved[name][i])
			}
			if at < 0 {
				return fmt.Errorf("%s would not keep the value on disk — type it in full, or edit the file by hand", name)
			}
			onDisk = onDisk[at+1:]
		}
	}
	return nil
}

// blankOut returns body with nothing where each of these values is.
func blankOut(body []byte, values []settingValue) []byte {
	values = slices.Clone(values)
	for i := range values {
		values[i].raw = ""
	}
	return putValues(body, values)
}

// linesAround returns the lines from the first of these values' settings to the
// last.
func linesAround(body []byte, values []settingValue) []byte {
	from, to := len(body), 0
	for _, v := range values {
		from, to = min(from, v.from), max(to, v.to)
	}
	from = bytes.LastIndexByte(body[:from], '\n') + 1
	if n := bytes.IndexByte(body[to:], '\n'); n >= 0 {
		return body[from : to+n]
	}
	return body[from:]
}

// strayBullet returns the line a bullet is on when that line was not on the page.
// Lines are taken in order, each once, so a copy of one that was there does not
// pass for it.
func strayBullet(text, page []byte) (line int, found bool) {
	left := strings.Split(string(page), "\n")
	for n, l := range strings.Split(string(text), "\n") {
		if !strings.Contains(l, "•") {
			continue
		}
		i := slices.Index(left, l)
		if i < 0 {
			return n + 1, true
		}
		left = left[i+1:]
	}
	return 0, false
}

// placeOf names a line of a block's settings, with the setting it belongs to if
// there is one.
func placeOf(body []byte, line int) string {
	tokens, _ := tomledit.Tokens(body) // the line number is enough without them
	for _, t := range tokens {
		first := 1 + bytes.Count(body[:t.Start], []byte("\n"))
		if last := first + bytes.Count(body[t.Start:t.End], []byte("\n")); first <= line && line <= last && t.Path != nil {
			return fmt.Sprintf("%s (line %d)", strings.Join(t.Path, "."), line)
		}
	}
	return fmt.Sprintf("line %d", line)
}

// --- helpers ----------------------------------------------------------------

// noActor stands in for an address on a request the guard has not seen. Every
// dashboard route is behind it, so this in the log means one was added that is
// not. A line with no actor would not say so.
const noActor = "(not verified)"

// actor is the operator the guard let in.
func actor(r *http.Request) string {
	if id, ok := adminauth.FromContext(r.Context()); ok {
		return id.Email
	}
	return noActor
}

// audit records a change and makes it live. Both are unconditional: a change
// nobody can attribute later is barely better than no change control at all.
// saved is what the edit wrote, handed to reload so the store can tell this
// save from a hand edit still being written.
func (s *Server) audit(r *http.Request, action, target string, reload func(saved []byte), saved []byte) {
	s.Log.Append(dlog.Record{
		Kind:   "admin",
		Actor:  actor(r),
		Action: action,
		Detail: target,
	})
	s.Metrics.AdminChange(action)
	reload(saved)
}

// fail re-renders the dashboard with an error. The status is carried so a
// conflict reads as a conflict to anything scripting this.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, confedit.ErrConflict) {
		status = http.StatusConflict
		err = fmt.Errorf("%w — someone edited it over SSH, or another tab saved first. Reload and reapply your change", err)
	}
	s.renderAdmin(w, r, &adminView{Error: errText(err)}, status)
}

// errText is an error as the page may show it. The parser quotes the text it
// could not read, which here can be a credential that lost a quote.
func errText(err error) string {
	var pe toml.ParseError
	if !errors.As(err, &pe) {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), pe.Error(), fmt.Sprintf("line %d cannot be read as TOML", pe.Position.Line))
}

func (s *Server) ok(w http.ResponseWriter, r *http.Request, notice string) {
	s.renderAdmin(w, r, &adminView{Notice: notice}, http.StatusOK)
}

// tomlHeader is the header line of a table. An id with a dot in it has to be
// quoted, or it reads as a table inside another.
func tomlHeader(id string) string {
	if strings.Contains(id, ".") {
		id = tomlString(id)
	}
	return "[" + id + "]"
}

// tomlString quotes a value for writing into a config file.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04X`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlStringArray(xs []string) string {
	quoted := make([]string, 0, len(xs))
	for _, x := range xs {
		quoted = append(quoted, tomlString(x))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// newKey mints a bearer key. rand.Text is the stdlib's own
// "give me an unguessable string" and yields ~130 bits.
func newKey() string {
	return "nh_" + strings.ToLower(rand.Text())
}
