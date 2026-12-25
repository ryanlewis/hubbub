package httpapi

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/confedit"
	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/tomledit"
)

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	s.renderAdmin(w, r, &adminView{Editing: r.URL.Query().Get("edit")}, http.StatusOK)
}

// verifiedSpan locates a table and checks the answer against the real parser
// before anything is spliced. The locator is a scanner with pragmatic
// shortcuts; this is the independent oracle that makes trusting it safe.
func verifiedSpan(src []byte, id string) error {
	start, end, err := tomledit.Span(src, id)
	if errors.Is(err, tomledit.ErrNotFound) {
		// The hub may know it all the same, from an inline table or dotted names.
		var file map[string]any
		if _, bad := toml.Decode(string(src), &file); bad == nil && file[id] != nil {
			return fmt.Errorf("%q has no [table] header of its own; edit the file by hand", id)
		}
	}
	if err != nil {
		return err
	}
	return tomledit.Verify(src, start, end, id)
}

// preview renders a diff for confirmation and reports whether it handled the
// request.
//
// Nothing structural can detect comment loss — a comment has no semantics — so
// for freeform and destructive edits the last line of defence is showing the
// operator what is about to change. "-40 +2" on a settings tweak is the shape
// that makes an accidental documentation deletion obvious.
func (s *Server) preview(w http.ResponseWriter, r *http.Request, f *confedit.File, etag string, edit confedit.Edit, cv *confirmView) bool {
	if r.FormValue("confirm") == "1" {
		return false
	}
	src, out, err := f.Preview(etag, s.unlessBlank(f, edit))
	if err != nil {
		s.fail(w, r, err)
		return true
	}
	d := confedit.Diff(src, out)
	if !confedit.Changed(d) {
		s.ok(w, r, "Nothing to change.")
		return true
	}
	cv.Diff = maskDiff(d, src, out, s.settingsOf(f))
	cv.Added, cv.Deleted = confedit.Counts(d)
	// Taken from the file rather than passed in, so a new confirmation cannot
	// label its diff with the wrong file by forgetting a field.
	cv.File = filepath.Base(f.Path)
	if cv.Fields == nil {
		cv.Fields = map[string]string{}
	}
	cv.Fields["etag"] = etag
	s.renderAdmin(w, r, &adminView{Confirm: cv}, http.StatusOK)
	return true
}

// apply is confedit's Apply, less the one edit its validation cannot object to.
func (s *Server) apply(f *confedit.File, etag string, edit confedit.Edit) ([]byte, error) {
	return f.Apply(etag, s.unlessBlank(f, edit))
}

func (s *Server) unlessBlank(f *confedit.File, edit confedit.Edit) confedit.Edit {
	return func(src []byte) ([]byte, error) {
		if err := s.refuseBlank(f, src); err != nil {
			return nil, err
		}
		return edit(src)
	}
}

// refuseBlank returns an error when src is a file that was emptied while the hub
// goes on using what it held. An edit would load as the whole of the file: the
// other callers refused, the other channels' backlogs dropped.
func (s *Server) refuseBlank(f *confedit.File, src []byte) error {
	refuses := s.Store.RefusesChannels
	if f == s.Admin.Keys {
		refuses = s.Store.RefusesKeys
	}
	if !refuses(src) {
		return nil
	}
	return fmt.Errorf("%s is blank on disk. The hub is still using what it held before, "+
		"and will until the file is restored or the hub restarts. Restore it over SSH before editing it here", filepath.Base(f.Path))
}

// --- channels ---------------------------------------------------------------

// refuseExec is the message an operator gets when the dashboard declines to
// write a channel that names a command. It says where the edit can be made
// instead, because the answer is "over SSH", not "you can't".
func refuseExec(id, typ string) error {
	return fmt.Errorf("channel %q is type %q, whose settings name a command hubbub runs — "+
		"edit channels.toml directly, or set allow_exec_channels = true in [admin] to do it here", id, typ)
}

// guardExec refuses an edit that leaves — or starts from — a block naming a
// command to run.
//
// Both sides matter, and for different reasons. `before` stops an existing exec
// channel's command being repointed. `after` stops any other channel being
// converted into one, which the settings editor could otherwise do by replacing
// a block's whole body with a type line and a command. Checking only the create
// form would gate the front door and leave both windows open.
//
// Nothing here touches pausing, resuming, deleting, testing or granting an exec
// channel: those act on a command the operator already chose, and the dashboard
// keeping the ability to pause a misfiring one is worth more than the
// difference denying it would make.
func (s *Server) guardExec(before, after []byte, id string) error {
	if s.Admin.AllowExec {
		return nil
	}
	for _, src := range [][]byte{before, after} {
		types, err := config.DeclaredTypes(src, s.Admin.Channels.Path)
		if err != nil {
			return err
		}
		if adapter.IsExecutor(types[id]) {
			return refuseExec(id, types[id])
		}
	}
	return nil
}

func (s *Server) handleChannelCreate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.FormValue("id"))
	typ := strings.TrimSpace(r.FormValue("type"))

	if err := config.ValidChannelID(id); err != nil {
		s.fail(w, r, err)
		return
	}
	if !adapter.Known(typ) {
		s.fail(w, r, fmt.Errorf("unknown adapter type %q (known: %s)", typ, strings.Join(adapter.Types(), ", ")))
		return
	}
	// Before the write rather than through guardExec: there is no block yet to
	// read a type out of, and the submitted type is the whole of the intent.
	if !s.Admin.AllowExec && adapter.IsExecutor(typ) {
		s.fail(w, r, refuseExec(id, typ))
		return
	}

	etag := r.FormValue("etag")
	saved, err := s.apply(s.Admin.Channels, etag, func(src []byte) ([]byte, error) {
		if slices.Contains(tomledit.IDs(src), id) {
			return nil, fmt.Errorf("a channel called %q already exists", id)
		}
		// Created disabled on purpose. An adapter validates its settings at
		// construction, so a channel with nothing but a type could never
		// load — while a disabled one is type-checked and parked, which is
		// exactly the state a half-configured channel should be in.
		block := fmt.Sprintf("%s\ntype = %s\nenabled = false\n", tomlHeader(id), tomlString(typ))
		return tomledit.AppendBlock(src, []byte(block)), nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "channel_create", id, s.Store.ReloadChannelsNow, saved)
	s.ok(w, r, fmt.Sprintf("Created %q, disabled. Fill in its settings, then enable it.", id))
}

func (s *Server) handleChannelToggle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	enable := r.FormValue("enable")
	etag := r.FormValue("etag")
	if enable != "0" && enable != "1" {
		s.fail(w, r, fmt.Errorf("the form did not say whether to enable or disable %q, so nothing was changed — reload the dashboard and try again", id))
		return
	}
	on := enable == "1"

	saved, err := s.apply(s.Admin.Channels, etag, func(src []byte) ([]byte, error) {
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		value := fmt.Sprintf("%t", on)
		out, err := tomledit.SetKeyInBlock(src, id, "enabled", value)
		if err != nil {
			return nil, err
		}
		return out, tomledit.VerifySetting(src, out, id, "enabled", value)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	action, word := "channel_disable", "Disabled"
	if on {
		action, word = "channel_enable", "Enabled"
	}
	s.audit(r, action, id, s.Store.ReloadChannelsNow, saved)
	// Disabling is a pause, not a purge: the spool survives so anything queued
	// goes out when the channel comes back.
	note := fmt.Sprintf("%s %q.", word, id)
	if !on {
		note += " Its spool is kept, so queued messages will go out if you re-enable it."
	}
	s.ok(w, r, note)
}

func (s *Server) handleChannelSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	etag := r.FormValue("etag")
	submitted := r.FormValue("body")

	edit := func(src []byte) ([]byte, error) {
		// A textarea always submits CRLF, whatever the file uses.
		body := []byte(tomledit.Normalise(submitted, src))
		// The header belongs to the form, not the textarea. Typing over
		// [ntfy] would read to the outbox as "channel removed from config",
		// which settles the backlog and deletes the spool directory.
		if tomledit.HasTableHeader(body) {
			return nil, errors.New("settings must not contain a [table] header — the channel's name is not editable here, and a sub-table has to be added over SSH")
		}
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		original, err := tomledit.Body(src, id)
		if err != nil {
			return nil, err
		}
		page, err := editorPage(src, id)
		if err != nil {
			return nil, err
		}
		page = []byte(tomledit.Normalise(string(page), src))
		if bytes.Equal(body, page) {
			return src, nil // nothing typed; the form alone can change line endings
		}
		body, err = unmaskSecrets(body, page, original, src)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(body)) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
			body = append(body, '\n')
		}
		out, err := tomledit.ReplaceBody(src, id, body)
		if err != nil {
			return nil, err
		}
		if err := verifiedSpan(out, id); err != nil {
			return nil, err
		}
		if err := s.guardExec(src, out, id); err != nil {
			return nil, err
		}
		return out, tomledit.VerifyNeighbours(src, out, id)
	}

	if s.preview(w, r, s.Admin.Channels, etag, edit, &confirmView{
		Title:  fmt.Sprintf("Save settings for %q?", id),
		Action: "/admin/channels/" + id + "/settings",
		Fields: map[string]string{"body": submitted},
	}) {
		return
	}
	saved, err := s.apply(s.Admin.Channels, etag, edit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "channel_settings", id, s.Store.ReloadChannelsNow, saved)
	s.ok(w, r, fmt.Sprintf("Saved settings for %q.", id))
}

func (s *Server) handleChannelDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	etag := r.FormValue("etag")

	edit := func(src []byte) ([]byte, error) {
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		return tomledit.RemoveBlock(src, id)
	}

	// Removing a channel from config is materially different from disabling
	// it: the engine settles the backlog and removes the spool directory, except
	// that it never does so for the last one. Name that, and name anyone still
	// permitted to send to it.
	title := fmt.Sprintf("Delete channel %q?", id)
	warn := " Its spool will be settled and removed — anything still queued for it is gone."
	if s.onlyChannel(id) {
		warn = fmt.Sprintf(" It is the only channel, so its spool is kept: anything still queued goes to a new channel "+
			"called %q if you add one, and is dropped when any other channel is added or it expires.", id)
	}
	if holders := s.callersGranting(id); len(holders) > 0 {
		warn += fmt.Sprintf(" Still granted to: %s.", strings.Join(holders, ", "))
	}
	if s.preview(w, r, s.Admin.Channels, etag, edit, &confirmView{
		Title:       title + warn,
		Action:      "/admin/channels/" + id + "/delete",
		Destructive: true,
	}) {
		return
	}
	saved, err := s.apply(s.Admin.Channels, etag, edit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "channel_delete", id, s.Store.ReloadChannelsNow, saved)
	s.ok(w, r, fmt.Sprintf("Deleted %q.", id))
}

// onlyChannel reports whether id is all that channels.toml declares, disabled
// channels included.
func (s *Server) onlyChannel(id string) bool {
	types := s.declared()
	_, ok := types[id]
	return ok && len(types) == 1
}

// declared is the type of each channel in channels.toml as it is on disk, which the
// store can be behind. Nothing, for a file that cannot be read or does not parse.
func (s *Server) declared() map[string]string {
	src, _, err := s.Admin.Channels.Read()
	if err != nil {
		return nil
	}
	types, _ := config.DeclaredTypes(src, s.Admin.Channels.Path)
	return types
}

// callersGranting lists callers still permitted to send to a channel.
func (s *Server) callersGranting(id string) []string {
	var out []string
	for _, c := range s.Store.Keyring().Callers() {
		if c.Permitted(id) {
			out = append(out, c.ID)
		}
	}
	return out
}

// handleChannelTest fires the same canned send as the ops-port CTA, so a
// channel can be proven from the page that just configured it.
func (s *Server) handleChannelTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ch, exists := s.Store.Channels().Get(id)
	if !exists || !ch.Enabled {
		// The page can be ahead of the store, and offer a test the store would refuse.
		if set, _ := s.channelsOnDisk(); set != nil {
			if now, ok := set.Get(id); ok && now.Enabled {
				s.fail(w, r, fmt.Errorf("the change to channel %q is still being loaded, so nothing was sent; try again in a moment", id))
				return
			}
		}
	}
	if !exists {
		s.fail(w, r, fmt.Errorf("unknown channel %q", id))
		return
	}
	if !ch.Enabled {
		s.fail(w, r, fmt.Errorf("channel %q is disabled; enable it before testing", id))
		return
	}

	n := notify.Notification{
		Title:     "hubbub test",
		Message:   fmt.Sprintf("test send to channel %q at %s", id, time.Now().UTC().Format(time.RFC3339)),
		Priority:  notify.PriorityDefault,
		CallerID:  "admin-test",
		RequestID: notify.NewRequestID(),
		CreatedAt: time.Now().UTC(),
	}
	partial := s.Metrics.Partial(id)
	results := s.dispatch(n, []string{id}, true)
	_, result := statusFor(results)
	s.Log.Append(dlog.Record{
		Kind:      "request",
		RequestID: n.RequestID,
		CallerID:  n.CallerID,
		Result:    result,
		Channels:  results,
		Title:     n.Title,
	})
	notice := fmt.Sprintf("Test send to %q: %s (%s).", id, result, results[id])
	// It can have been another message at this moment. It is as true then.
	if results[id] == "ok" && s.Metrics.Partial(id) > partial {
		notice += " An address of this channel was refused. The service log says which one, and why."
	}
	s.ok(w, r, notice)
}

// --- callers ----------------------------------------------------------------

func (s *Server) handleCallerCreate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.FormValue("id"))
	etag := r.FormValue("etag")

	// Before interpolation, not after. The id goes into a `[<id>]` header as raw
	// text, so one carrying a newline splices a whole second caller table —
	// with a key of the submitter's choosing — into a file that then parses
	// perfectly and audits as a single create.
	if err := config.ValidCallerID(id); err != nil {
		s.fail(w, r, err)
		return
	}

	key := newKey()
	saved, err := s.apply(s.Admin.Keys, etag, func(src []byte) ([]byte, error) {
		if slices.Contains(tomledit.IDs(src), id) {
			return nil, fmt.Errorf("a caller called %q already exists", id)
		}
		// Deny by default: a new caller reaches nothing until it is granted
		// something. An explicit empty list is legal and is not the same as
		// omitting the field, which fails the load.
		block := fmt.Sprintf("%s\nkey = %s\nchannels = []\n", tomlHeader(id), tomlString(key))
		return tomledit.AppendBlock(src, []byte(block)), nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "caller_create", id, s.Store.ReloadKeysNow, saved)
	s.renderAdmin(w, r, &adminView{
		Notice: fmt.Sprintf("Created caller %q with no channel grants yet.", id),
		NewKey: &newKeyView{CallerID: id, Key: key},
	}, http.StatusOK)
}

func (s *Server) handleCallerGrants(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	etag := r.FormValue("etag")
	// None at all is a choice, not a field that went missing: a browser sends
	// nothing for a box that is not ticked. wholeForm and the ETag are what tell
	// it from a form that is not the page's own.
	granted := r.Form["channel"]

	// A grant naming a channel that does not exist is dead config that looks
	// live; the delivery result would be a silent "disabled". One that is saved and
	// not yet loaded does exist.
	known, declared := s.Store.Channels().IDs(), s.declared()
	for _, g := range granted {
		if _, ok := declared[g]; !ok && !slices.Contains(known, g) {
			s.fail(w, r, fmt.Errorf("no channel called %q", g))
			return
		}
	}
	slices.Sort(granted)

	saved, err := s.apply(s.Admin.Keys, etag, func(src []byte) ([]byte, error) {
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		ring, err := config.ParseKeys(src, s.Admin.Keys.Path)
		if err != nil {
			return nil, err
		}
		// In the file's own order, and only then what is new. Sorting them would
		// move entries away from the comments beside them.
		var channels []string
		if c, ok := findCaller(ring, id); ok { // not if it has no key
			channels = slices.DeleteFunc(slices.Clone(c.Channels), func(ch string) bool { return !slices.Contains(granted, ch) })
		}
		for _, g := range granted {
			if !slices.Contains(channels, g) {
				channels = append(channels, g)
			}
		}
		value := tomlStringArray(channels)
		out, err := tomledit.SetKeyInBlock(src, id, "channels", value)
		if err != nil {
			return nil, err
		}
		return out, tomledit.VerifySetting(src, out, id, "channels", value)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "caller_grants", id, s.Store.ReloadKeysNow, saved)
	list := "nothing"
	if len(granted) > 0 {
		list = strings.Join(granted, ", ")
	}
	s.ok(w, r, fmt.Sprintf("%q may now send to %s.", id, list))
}

// handleCallerRotate adds a second key without removing the first, which is
// what makes rotation a no-outage operation: add, flip the caller over, then
// revoke the old one.
func (s *Server) handleCallerRotate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	etag := r.FormValue("etag")

	key := newKey()
	saved, err := s.apply(s.Admin.Keys, etag, func(src []byte) ([]byte, error) {
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		ring, err := config.ParseKeys(src, s.Admin.Keys.Path)
		if err != nil {
			return nil, err
		}
		c, ok := findCaller(ring, id)
		if !ok {
			return nil, fmt.Errorf("no caller called %q", id)
		}
		value := tomlStringArray(append(slices.Clone(c.Keys), key))
		out, err := tomledit.SetKeyInBlock(src, id, "key", value)
		if err != nil {
			return nil, err
		}
		return out, tomledit.VerifySetting(src, out, id, "key", value)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "caller_rotate", id, s.Store.ReloadKeysNow, saved)
	s.renderAdmin(w, r, &adminView{
		Notice: fmt.Sprintf("Added a second key for %q. Both work now — move the caller over, then revoke the old one.", id),
		NewKey: &newKeyView{CallerID: id, Key: key},
	}, http.StatusOK)
}

func (s *Server) handleCallerRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	prefix, position := r.FormValue("prefix"), r.FormValue("position")
	etag := r.FormValue("etag")

	// Which key it is depends on the file, so edit fills in what to call it.
	var place string
	confirm := &confirmView{
		Action:      "/admin/callers/" + id + "/revoke",
		Destructive: true,
	}
	edit := func(src []byte) ([]byte, error) {
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		ring, err := config.ParseKeys(src, s.Admin.Keys.Path)
		if err != nil {
			return nil, err
		}
		c, ok := findCaller(ring, id)
		if !ok {
			return nil, fmt.Errorf("no caller called %q", id)
		}
		chosen, err := chooseKey(c, prefix, position)
		if err != nil {
			return nil, err
		}
		// A caller with no key at all fails the load, which would take every
		// other caller down with it. Deleting the caller is the operation
		// they actually want.
		if len(c.Keys) == 1 {
			return nil, fmt.Errorf("that is the only key %q has; delete the caller instead, or rotate first", id)
		}
		key := s.adminKeys(c)[chosen]
		place = key.Place
		confirm.Title = fmt.Sprintf("Revoke key %s from %q? Anything still using it starts getting 401s within seconds.", key.Label(), id)
		confirm.Fields = map[string]string{"prefix": key.Prefix, "position": strconv.Itoa(key.Position)}

		value := tomlStringArray(slices.Delete(slices.Clone(c.Keys), chosen, chosen+1))
		out, err := tomledit.SetKeyInBlock(src, id, "key", value)
		if err != nil {
			return nil, err
		}
		return out, tomledit.VerifySetting(src, out, id, "key", value)
	}

	if s.preview(w, r, s.Admin.Keys, etag, edit, confirm) {
		return
	}
	saved, err := s.apply(s.Admin.Keys, etag, edit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "caller_revoke", id, s.Store.ReloadKeysNow, saved)
	// "was", because the list under this notice is already the shorter one.
	if place != "" {
		place = " (was " + place + ")"
	}
	s.ok(w, r, fmt.Sprintf("Revoked key %s%s from %q.", prefix, place, id))
}

// chooseKey finds the key a revoke form means, as an index into the caller's
// keys. The position decides, since a prefix can fit several keys, and the
// prefix has to agree with it. A form without a position, from a page served
// before there was one, will do while only one key fits.
func chooseKey(c *config.Caller, prefix, position string) (int, error) {
	if position != "" {
		n, err := strconv.Atoi(position)
		there := err == nil && n >= 1 && n <= len(c.Keys)
		if there && garbled(prefixOf(c.Keys[n-1]), prefix) {
			return 0, fmt.Errorf("key %d of %q has a line break or another control character near its start, which a browser does not send back as it is; edit keys.toml by hand", n, c.ID)
		}
		if !there || prefixOf(c.Keys[n-1]) != prefix {
			return 0, fmt.Errorf("key %q of %q is not the one starting %s; reload the dashboard and choose the key again", position, c.ID, prefix)
		}
		return n - 1, nil
	}
	fits := func(k string) bool { return prefixOf(k) == prefix }
	first := slices.IndexFunc(c.Keys, fits)
	if first < 0 {
		return 0, fmt.Errorf("%q has no key starting %s", c.ID, prefix)
	}
	if slices.ContainsFunc(c.Keys[first+1:], fits) {
		return 0, fmt.Errorf("%q has more than one key starting %s; reload the dashboard and choose the key again", c.ID, prefix)
	}
	return first, nil
}

// garbled reports that a prefix with control characters in it came back changed
// in those alone. A form turns every line break into CRLF, and a page cannot hold
// a NUL at all.
func garbled(prefix, back string) bool {
	plain := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || r == unicode.ReplacementChar {
				return -1
			}
			return r
		}, s)
	}
	return strings.ContainsFunc(prefix, unicode.IsControl) && prefix != back && plain(prefix) == plain(back)
}

func (s *Server) handleCallerDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	etag := r.FormValue("etag")

	edit := func(src []byte) ([]byte, error) {
		if err := verifiedSpan(src, id); err != nil {
			return nil, err
		}
		return tomledit.RemoveBlock(src, id)
	}

	if s.preview(w, r, s.Admin.Keys, etag, edit, &confirmView{
		Title:       fmt.Sprintf("Delete caller %q? Every key it holds stops working immediately.", id),
		Action:      "/admin/callers/" + id + "/delete",
		Destructive: true,
	}) {
		return
	}
	saved, err := s.apply(s.Admin.Keys, etag, edit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "caller_delete", id, s.Store.ReloadKeysNow, saved)
	s.ok(w, r, fmt.Sprintf("Deleted caller %q.", id))
}

func findCaller(ring *config.Keyring, id string) (*config.Caller, bool) {
	for _, c := range ring.Callers() {
		if c.ID == id {
			return c, true
		}
	}
	return nil, false
}
