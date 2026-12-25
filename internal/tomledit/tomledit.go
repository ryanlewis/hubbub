// Package tomledit performs comment-preserving, line-level edits on the
// top-level tables of a TOML file.
//
// It exists because hubbub's operational files are hand-edited and their
// comments are load-bearing documentation — the whole reason the project took
// a TOML dependency at all. A decode/re-encode round trip through
// BurntSushi's encoder drops every comment and sorts every key, so one
// dashboard click would turn an operator's annotated file into an
// unrecognisable diff. Edits here are splices into the original bytes: the
// regions nobody touched come out the other side byte-identical.
//
// The locator below is deliberately *not* trusted. Every span it produces is
// checked against the real TOML parser before a caller may write it (Verify),
// so this is a locator with an independent oracle rather than a second TOML
// implementation that has to be correct on its own. That distinction is what
// makes the pragmatic shortcuts in the scanner safe: when it is wrong, the
// parser says so and the edit is refused.
package tomledit

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// ErrNotFound is returned when no top-level table with the given id exists.
var ErrNotFound = errors.New("no such table")

// ErrUnsupported is returned for a table this package refuses to edit —
// dotted-key entries with no header, and tables that own sub-tables. Both are
// legal TOML that a line-level splice cannot handle without risking a silent
// half-edit, so they are pushed back to the operator rather than guessed at.
var ErrUnsupported = errors.New("table shape not supported by the editor")

// bom is the UTF-8 byte-order mark, written as an escape because a literal
// one in this file would be a BOM in the middle of a Go source file.
var bom = []byte("\ufeff")

type lineKind int

const (
	kindBlank lineKind = iota
	kindComment
	kindHeader
	kindOther
)

type line struct {
	start, end int // byte offsets into src; end is exclusive and past the newline
	kind       lineKind
	// structural records that the line *began* outside any string and at
	// bracket depth zero. A line inside a multi-line string or a multi-line
	// array is a value continuation, never a header, however much it looks
	// like one — `[ -z "$1" ]` in a shell snippet is the case this exists for.
	structural bool
	// path and array are a kindHeader's names, unquoted, and whether it is a
	// [[x]]. The names stay apart because ["home.phone"] is a table of its own
	// and [home.phone] is part of [home].
	path  []string
	array bool
}

// simple reports whether a line is a plain [x] header, in any spelling. [[x]] is
// an array of tables and [a.b] is a sub-table, and conflating either with [x]
// would let an edit land on the wrong thing.
func (l line) simple() bool {
	return l.kind == kindHeader && len(l.path) == 1 && !l.array
}

type mlKind int

const (
	mlNone mlKind = iota
	mlBasic
	mlLiteral
)

// scan walks the source once, classifying each physical line and carrying
// string/bracket state across line boundaries.
func scan(src []byte) []line {
	var lines []line
	ml := mlNone
	depth := 0
	for pos := 0; pos < len(src); {
		end := len(src)
		if nl := bytes.IndexByte(src[pos:], '\n'); nl >= 0 {
			end = pos + nl + 1
		}
		raw := src[pos:end]
		l := line{start: pos, end: end, structural: ml == mlNone && depth == 0}
		if l.structural {
			l.kind, l.path, l.array = classify(raw)
		} else {
			l.kind = kindOther
		}
		ml, depth = advance(raw, ml, depth)
		lines = append(lines, l)
		pos = end
	}
	return lines
}

// advance updates multi-line-string and bracket state across one line.
func advance(raw []byte, ml mlKind, depth int) (mlKind, int) {
	for i := 0; i < len(raw); {
		switch ml {
		case mlBasic:
			switch {
			case raw[i] == '\\':
				i += 2 // an escaped delimiter must not close the string
			case at(raw, i, `"""`):
				ml = mlNone
				i = skipRun(raw, i)
			default:
				i++
			}
		case mlLiteral:
			if at(raw, i, "'''") {
				ml = mlNone
				i = skipRun(raw, i)
				continue
			}
			i++
		default:
			switch c := raw[i]; c {
			case '#':
				return ml, depth // rest of the line is a comment
			case '"':
				if at(raw, i, `"""`) {
					ml = mlBasic
					i += 3
					continue
				}
				i = skipBasic(raw, i)
			case '\'':
				if at(raw, i, "'''") {
					ml = mlLiteral
					i += 3
					continue
				}
				i = skipLiteral(raw, i)
			case '[', '{':
				depth++
				i++
			case ']', '}':
				if depth > 0 {
					depth--
				}
				i++
			default:
				i++
			}
		}
	}
	return ml, depth
}

func at(b []byte, i int, s string) bool {
	return i+len(s) <= len(b) && string(b[i:i+len(s)]) == s
}

// skipRun consumes a run of the byte at b[i]. A multi-line string may end in
// quotes of its own (`"""say "hi""""`), so what closes it is the last three of
// the run, not the first.
func skipRun(b []byte, i int) int {
	j := i
	for j < len(b) && b[j] == b[i] {
		j++
	}
	return j
}

// skipBasic consumes a single-line basic string starting at the quote in b[i].
// An unterminated string runs to end of line; the parser rejects that anyway,
// and Verify is what turns it into a refusal rather than a bad splice.
func skipBasic(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		case '\n':
			return j
		}
	}
	return len(b)
}

// skipLiteral consumes a single-line literal string. Literal strings have no
// escape sequences at all, so the first closing quote wins.
func skipLiteral(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		if b[j] == '\'' || b[j] == '\n' {
			if b[j] == '\n' {
				return j
			}
			return j + 1
		}
	}
	return len(b)
}

func classify(raw []byte) (kind lineKind, path []string, array bool) {
	// A byte-order mark is only ever legal at offset 0, where it sits on the
	// same line as the first header and would otherwise hide it.
	t := bytes.Trim(bytes.TrimPrefix(raw, bom), " \t\r\n")
	switch {
	case len(t) == 0:
		return kindBlank, nil, false
	case t[0] == '#':
		return kindComment, nil, false
	case t[0] == '[':
		if path, array, ok := parseHeader(t); ok {
			return kindHeader, path, array
		}
	}
	return kindOther, nil, false
}

// parseHeader reads a table header, honouring quoted names.
func parseHeader(t []byte) (path []string, array, ok bool) {
	open, end := "[", "]"
	if at(t, 0, "[[") {
		open, end = "[[", "]]"
	}
	w := walker{src: t, i: len(open)}
	path, err := w.name()
	if err != nil || !at(t, w.i, end) {
		return nil, false, false
	}
	// Anything after the closing bracket other than whitespace or a comment
	// means this is not a header line we understand.
	rest := bytes.TrimLeft(t[w.i+len(end):], " \t")
	if len(rest) > 0 && rest[0] != '#' {
		return nil, false, false
	}
	return path, end == "]]", true
}

// unquoteBasic leans on the TOML parser rather than hand-rolling escape
// handling for a case that is already rare.
func unquoteBasic(s string) (string, error) {
	var v struct {
		K string `toml:"k"`
	}
	if _, err := toml.Decode("k = "+s, &v); err != nil {
		return "", err
	}
	return v.K, nil
}

// IDs lists the simple top-level table ids in source order.
func IDs(src []byte) []string {
	var ids []string
	for _, l := range scan(src) {
		if l.simple() {
			ids = append(ids, l.path[0])
		}
	}
	return ids
}

// Span reports the byte range of a table's whole block: its leading comment
// run, its header, and its body.
//
// Three boundary rules carry the weight here, the first two written against the
// shipped example files:
//
//   - The block ENDS before any trailing run of blank lines and comments.
//     example/channels.toml is [ntfy] followed by forty lines of commented-out
//     [email] documentation running to EOF. A naive "spans to the next table
//     or EOF" rule deletes all of it on the first edit, produces valid TOML,
//     and passes every validation there is — silent, total documentation loss.
//   - A leading comment run that starts at line 1 of the file is file-level
//     preamble, never the block's. example/keys.toml is one blank line away
//     from RemoveBlock("dev") eating its own how-to.
//   - A comment run that touches the next header is that table's, though nothing
//     separates it from this one's last value either.
//
// Comments *between* values stay inside the block: only the trailing run is
// excluded. Anything excluded merely stays in the file, so the failure
// direction is "a comment was left behind", never "a comment was deleted".
func Span(src []byte, id string) (start, end int, err error) {
	lines := scan(src)
	h := -1
	for i, l := range lines {
		switch {
		case l.kind != kindHeader || l.path[0] != id:
		case l.simple() && h >= 0:
			// The parser refuses the file, but its text is still shown.
			return 0, 0, fmt.Errorf("%w: %q is defined twice; edit the file by hand", ErrUnsupported, id)
		case l.simple():
			h = i
		case len(l.path) == 1:
			return 0, 0, fmt.Errorf("%w: %q is an array of tables; edit the file by hand", ErrUnsupported, id)
		case h >= 0:
			// Refuse a table that owns sub-tables. Splicing [x] while [x.y] lives
			// further down would edit half an entity and leave the rest orphaned.
			return 0, 0, fmt.Errorf("%w: %q owns the sub-table %q; edit the file by hand", ErrUnsupported, id, strings.Join(l.path, "."))
		}
	}
	if h < 0 {
		return 0, 0, fmt.Errorf("%w: %q", ErrNotFound, id)
	}

	first := h
	for first > 0 && lines[first-1].structural && lines[first-1].kind == kindComment {
		first--
	}
	if first == 0 {
		first = h // the run reaches the top of the file: preamble, not ours
	}

	next := len(lines)
	for i := h + 1; i < len(lines); i++ {
		if lines[i].structural && lines[i].kind == kindHeader {
			next = i
			break
		}
	}

	last := trimTrailing(lines, h, next)
	return lines[first].start, lines[last].end, nil
}

// BodySpan reports the byte range of a table's body — everything after the
// header line, up to the same end as Span.
//
// The dashboard edits this, not Span: if the header were in the textarea an
// operator could rename [ntfy] to [ntfy2] by typing, which reads to the outbox
// engine as "channel removed from config" and makes it settle the backlog and
// delete the spool directory. Queued notifications gone, no warning. Keeping
// the header out of reach removes that hazard entirely.
func BodySpan(src []byte, id string) (start, end int, err error) {
	lines := scan(src)
	blockStart, blockEnd, err := Span(src, id)
	if err != nil {
		return 0, 0, err
	}
	for _, l := range lines {
		if l.start >= blockStart && l.simple() && l.path[0] == id {
			return l.end, max(l.end, blockEnd), nil
		}
	}
	return 0, 0, fmt.Errorf("%w: %q", ErrNotFound, id)
}

// trimTrailing walks back from the line before next, dropping the comment run
// that touches the header there, trailing blank lines, and any comment run that
// a blank line separates from the body. It loops because a file can end with
// several such runs — channels.toml ends with two.
func trimTrailing(lines []line, h, next int) int {
	m := next - 1
	isBlank := func(i int) bool { return lines[i].structural && lines[i].kind == kindBlank }
	isComment := func(i int) bool { return lines[i].structural && lines[i].kind == kindComment }
	for next < len(lines) && m > h && isComment(m) {
		m--
	}
	for {
		for m > h && isBlank(m) {
			m--
		}
		if m <= h || !isComment(m) {
			break
		}
		j := m
		for j > h && isComment(j) {
			j--
		}
		if !isBlank(j) {
			break // the run is attached to the body, not trailing
		}
		m = j
	}
	if m < h {
		m = h
	}
	return m
}

// Block returns a table's whole block, comments included.
func Block(src []byte, id string) ([]byte, error) {
	start, end, err := Span(src, id)
	if err != nil {
		return nil, err
	}
	return src[start:end], nil
}

// Body returns a table's body — the part the dashboard puts in a textarea.
func Body(src []byte, id string) ([]byte, error) {
	start, end, err := BodySpan(src, id)
	if err != nil {
		return nil, err
	}
	return src[start:end], nil
}

// Leading returns the comments directly above a table's header, at the top of the
// file too, where they are not part of its block.
func Leading(src []byte, id string) ([]byte, error) {
	start, _, err := BodySpan(src, id)
	if err != nil {
		return nil, err
	}
	lines := scan(src[:start])
	h := len(lines) - 1
	first := h
	for first > 0 && lines[first-1].kind == kindComment {
		first--
	}
	return src[lines[first].start:lines[h].start], nil
}

// Trailing returns the comments and blank lines between a table's block and the
// next header. No edit to the table reaches them, but they can still be about
// it, which matters for what is shown of it.
func Trailing(src []byte, id string) ([]byte, error) {
	_, end, err := BodySpan(src, id)
	if err != nil {
		return nil, err
	}
	rest := src[end:]
	for _, l := range scan(rest) {
		if l.kind != kindBlank && l.kind != kindComment {
			return rest[:l.start], nil
		}
	}
	return rest, nil
}

// ReplaceBody swaps a table's body, leaving its header, its leading comments
// and every other byte of the file untouched.
//
// A block ends at a blank line with only comments after it. Comments at the end
// of the new body are the block's own, and past that line the next edit would
// not find them, so the blank lines above them are taken out. Where the next
// table follows directly, they get a blank line below, or they would be its.
func ReplaceBody(src []byte, id string, body []byte) ([]byte, error) {
	start, end, err := BodySpan(src, id)
	if err != nil {
		return nil, err
	}
	eol := dominantEOL(src)
	body = normalise(body, eol)
	apart := false
	for {
		out := splice(src, start, end, body)
		in, err := Body(out, id)
		if err != nil || !bytes.HasPrefix(body, in) {
			return nil, fmt.Errorf("the new settings do not read back as the %q block: %w", id, cmp.Or(err, ErrUnsupported))
		}
		rest := body[len(in):]
		comments := rest
		for _, l := range scan(rest) {
			if l.kind != kindBlank {
				break
			}
			comments = rest[l.end:]
		}
		if len(comments) == 0 {
			return out, nil
		}
		if len(comments) == len(rest) && !apart {
			apart = true
			body = append(bytes.TrimRight(body, "\r\n"), eol+eol...)
			continue
		}
		if len(comments) == len(rest) {
			return nil, fmt.Errorf("%w: the end of the new settings would be left outside the %q block", ErrUnsupported, id)
		}
		body = slices.Concat(in, comments)
	}
}

// ReplaceBlock swaps a table's whole block.
func ReplaceBlock(src []byte, id string, block []byte) ([]byte, error) {
	start, end, err := Span(src, id)
	if err != nil {
		return nil, err
	}
	block = normalise(block, dominantEOL(src))
	return splice(src, start, end, block), nil
}

// RemoveBlock deletes a table's block, along with the blank line that
// separated it from what follows so removals don't accumulate gaps.
func RemoveBlock(src []byte, id string) ([]byte, error) {
	start, end, err := Span(src, id)
	if err != nil {
		return nil, err
	}
	lines := scan(src)
	for _, l := range lines {
		if l.start == end && l.structural && l.kind == kindBlank {
			end = l.end
			break
		}
	}
	out := splice(src, start, end, nil)
	// Removing the last block can leave the file ending in blank lines.
	if start >= len(out) {
		out = append(bytes.TrimRight(out, " \t\r\n"), []byte(dominantEOL(src))...)
	}
	return out, nil
}

// AppendBlock adds a new table at the end of the file, separated by one blank
// line. A file that does not end in a newline gets one first — otherwise the
// new header would be glued onto the last value line.
func AppendBlock(src []byte, block []byte) []byte {
	eol := dominantEOL(src)
	block = normalise(block, eol)
	if !bytes.HasSuffix(block, []byte(eol)) {
		block = append(block, []byte(eol)...)
	}
	if len(bytes.TrimSpace(src)) == 0 {
		return block
	}
	out := bytes.TrimRight(src, " \t\r\n")
	out = append(out, []byte(eol+eol)...)
	return append(out, block...)
}

// SetKeyInBlock sets one key inside a table, preserving the position of every
// other key and every in-block comment, the ones beside the old value included;
// see setValue. A commented-out `# port = 587` is not the key: only structural
// lines count.
func SetKeyInBlock(src []byte, id, key, value string) ([]byte, error) {
	start, end, err := BodySpan(src, id)
	if err != nil {
		return nil, err
	}
	eol := dominantEOL(src)
	body := src[start:end]

	lines := scan(body)
	for i, l := range lines {
		if !l.structural || l.kind != kindOther {
			continue
		}
		name, ok := keyOf(body[l.start:l.end])
		if !ok || name != key {
			continue
		}
		// The whole value, not just its first line: a hand-written `key = [`
		// array can be spread over several.
		valueEnd := logicalEnd(lines, i)
		repl, err := setValue(body[l.start:valueEnd], value, eol)
		if err != nil {
			return nil, fmt.Errorf("%w: cannot find the value of %q: %v", ErrUnsupported, key, err)
		}
		return splice(src, start+l.start, start+valueEnd, repl), nil
	}

	// Absent: insert at the top of the body, where a reader looks first. The
	// header may be the last line of a file that does not end in a newline.
	assign := key + " = " + value + eol
	if !bytes.HasSuffix(src[:start], []byte("\n")) {
		assign = eol + assign
	}
	return splice(src, start, start, []byte(assign)), nil
}

// KeyLine is one `key = value` assignment found in a block body.
type KeyLine struct {
	Name  string
	Value string // the raw TOML value text, trailing comment included
	Start int    // byte offset of the assignment within the body
	End   int    // byte offset just past the assignment's last newline
}

// logicalEnd extends a structural line's span over the continuation lines of a
// value that does not fit on one line — a multi-line string, or an array with
// its elements one per line. Those lines are not structural, and the assignment
// they belong to is not finished until they are done.
//
// Spans have to cover the whole value or a caller that rewrites one will leave
// the tail of the old value behind.
func logicalEnd(lines []line, i int) int {
	end := lines[i].end
	for j := i + 1; j < len(lines) && !lines[j].structural; j++ {
		end = lines[j].end
	}
	return end
}

// KeyLines lists the structural assignments in a block body.
//
// Structural is the operative word: a commented-out `# password = "..."` is
// not an assignment, and neither is a line inside a multi-line string that
// happens to contain an equals sign.
func KeyLines(body []byte) []KeyLine {
	var out []KeyLine
	lines := scan(body)
	for i, l := range lines {
		if !l.structural || l.kind != kindOther {
			continue
		}
		name, ok := keyOf(body[l.start:l.end])
		if !ok {
			continue
		}
		// The span covers the whole value, however many lines it takes — see
		// logicalEnd. keyOf already proved the first '=' in it is the assignment.
		end := logicalEnd(lines, i)
		_, rhs, _ := bytes.Cut(body[l.start:end], []byte("="))
		out = append(out, KeyLine{
			Name:  name,
			Value: string(bytes.Trim(rhs, " \t\r\n")),
			Start: l.start,
			End:   end,
		})
	}
	return out
}

// keyOf reads the bare key from a `key = value` line. Quoted keys are left
// alone: the dashboard only ever sets keys it names itself.
func keyOf(raw []byte) (string, bool) {
	lhs, _, found := bytes.Cut(raw, []byte("="))
	if !found {
		return "", false
	}
	k := string(bytes.Trim(lhs, " \t"))
	if k == "" || strings.ContainsAny(k, "\"'.[]#") {
		return "", false
	}
	return k, true
}

func splice(src []byte, start, end int, repl []byte) []byte {
	out := make([]byte, 0, len(src)-(end-start)+len(repl))
	out = append(out, src[:start]...)
	out = append(out, repl...)
	return append(out, src[end:]...)
}

// dominantEOL reports the line ending the file already uses. TOML accepts
// CRLF, and a file that uses it must keep using it: a mixed file confuses the
// next person to open it in an editor that shows ^M.
func dominantEOL(src []byte) string {
	crlf := bytes.Count(src, []byte("\r\n"))
	lf := bytes.Count(src, []byte("\n")) - crlf
	if crlf > lf {
		return "\r\n"
	}
	return "\n"
}

// Normalise converts submitted text to a file's line endings.
//
// This is not optional tidying. The HTML spec requires form submission to
// normalise <textarea> line breaks to CRLF, so *every* dashboard save arrives
// with CRLF regardless of what the file on disk uses — and a scanner
// comparing against "[ntfy]" would then never match a single line.
func Normalise(s string, src []byte) string {
	return string(normalise([]byte(s), dominantEOL(src)))
}

func normalise(b []byte, eol string) []byte {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	b = bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
	if eol != "\n" {
		b = bytes.ReplaceAll(b, []byte("\n"), []byte(eol))
	}
	return b
}

// HasTableHeader reports whether submitted body text contains a table header,
// which the dashboard rejects: the header is the form's to own, not the
// textarea's. Catches both a renamed table and a pasted sub-table.
func HasTableHeader(body []byte) bool {
	for _, l := range scan(body) {
		if l.structural && l.kind == kindHeader {
			return true
		}
	}
	return false
}

// Verify checks a located span against the real TOML parser, which is the
// whole reason the scanner above is allowed to be pragmatic.
//
// The three regions of a correct split each parse on their own, and the middle
// defines exactly the target table. A span that landed inside a multi-line
// string, a multi-line array or an inline table breaks at least one of those,
// because the text either side of the cut is then syntactically truncated.
// The parser's opinion is independent of the scanner's, so this is a real
// check and not a restatement of the same assumption.
func Verify(src []byte, start, end int, id string) error {
	if start < 0 || end < start || end > len(src) {
		return fmt.Errorf("span [%d,%d) out of range for %d bytes", start, end, len(src))
	}
	var discard map[string]any
	if _, err := toml.Decode(string(src[:start]), &discard); err != nil {
		return fmt.Errorf("text before %q does not parse on its own: %w", id, err)
	}
	if _, err := toml.Decode(string(src[end:]), &discard); err != nil {
		return fmt.Errorf("text after %q does not parse on its own: %w", id, err)
	}
	var mid map[string]any
	if _, err := toml.Decode(string(src[start:end]), &mid); err != nil {
		return fmt.Errorf("the %q block does not parse on its own: %w", id, err)
	}
	if len(mid) != 1 {
		return fmt.Errorf("the %q block defines %d top-level tables, expected exactly 1", id, len(mid))
	}
	if _, ok := mid[id]; !ok {
		return fmt.Errorf("the located block defines something other than %q", id)
	}
	return nil
}

// VerifyNeighbours checks that an edit changed only the table it claimed to.
// Comment loss it cannot see — a comment has no semantics — but "you ate the
// neighbour" it catches every time.
func VerifyNeighbours(before, after []byte, id string) error {
	_, _, err := verifyNeighbours(before, after, id)
	return err
}

// VerifySetting checks that an edit gave one setting of one table the value it
// was meant to, as TOML text, and changed nothing else in the file. It is
// VerifyNeighbours for the edits that name a single setting, where a change to
// anything else is never what was asked for.
func VerifySetting(before, after []byte, id, key, value string) error {
	b, a, err := verifyNeighbours(before, after, id)
	if err == nil {
		bt, _ := b[id].(map[string]any)
		at, ok := a[id].(map[string]any)
		if !ok {
			err = fmt.Errorf("editing %q would remove it", id)
		} else {
			err = onlyDiffers(bt, at, key, "setting")
		}
		var want map[string]any
		if _, bad := toml.Decode("v = "+value, &want); err == nil && (bad != nil || !equalAny(at[key], want["v"])) {
			err = fmt.Errorf("editing %q would leave it without its new value", key)
		}
	}
	if err != nil {
		return fmt.Errorf("%w — nothing was saved; edit the file by hand instead", err)
	}
	return nil
}

// verifyNeighbours is VerifyNeighbours, handing back what it decoded.
func verifyNeighbours(before, after []byte, id string) (b, a map[string]any, err error) {
	if _, err := toml.Decode(string(before), &b); err != nil {
		return nil, nil, fmt.Errorf("original does not parse: %w", err)
	}
	if _, err := toml.Decode(string(after), &a); err != nil {
		return nil, nil, fmt.Errorf("result does not parse: %w", err)
	}
	return b, a, onlyDiffers(b, a, id, "table")
}

// onlyDiffers reports the first entry other than name that is not the same in
// both; what is the word for an entry.
func onlyDiffers(before, after map[string]any, name, what string) error {
	for k, bv := range before {
		if k == name {
			continue
		}
		av, ok := after[k]
		if !ok {
			return fmt.Errorf("editing %q would delete the unrelated %s %q", name, what, k)
		}
		if !equalAny(bv, av) {
			return fmt.Errorf("editing %q would change the unrelated %s %q", name, what, k)
		}
	}
	for k := range after {
		if k == name {
			continue
		}
		if _, ok := before[k]; !ok {
			return fmt.Errorf("editing %q would add the unrelated %s %q", name, what, k)
		}
	}
	return nil
}

// equalAny compares decoded TOML values, and has to find every value equal to
// itself: one that is not blocks each edit to the rest of the file. That rules
// out reflect.DeepEqual for the whole of it, because of NaN, and == for the
// rest, because of dates (a time.Time holds a pointer) and arrays of tables.
func equalAny(x, y any) bool {
	switch xv := x.(type) {
	case map[string]any:
		yv, ok := y.(map[string]any)
		return ok && maps.EqualFunc(xv, yv, equalAny)
	case []any:
		yv, ok := y.([]any)
		return ok && slices.EqualFunc(xv, yv, equalAny)
	case []map[string]any:
		yv, ok := y.([]map[string]any)
		return ok && slices.EqualFunc(xv, yv, func(a, b map[string]any) bool { return equalAny(a, b) })
	case float64:
		yv, ok := y.(float64)
		return ok && (xv == yv || math.IsNaN(xv) && math.IsNaN(yv))
	default:
		return reflect.DeepEqual(x, y)
	}
}
