package tomledit

import (
	"bytes"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// setValue gives one `key = value` assignment a new value, and leaves the rest
// of its lines alone: the comment after a value is where an operator says why it
// is what it is. A list that stays a list is edited element by element, for the
// comments between them.
func setValue(assignment []byte, value, eol string) ([]byte, error) {
	w := &walker{src: assignment}
	if _, err := w.name(); err != nil {
		return nil, err
	}
	if w.peek() != '=' {
		return nil, w.lost("'='")
	}
	w.i++
	w.space(nil, false)
	start := w.i
	if w.peek() != '[' || !strings.HasPrefix(value, "[") {
		if err := w.value(nil); err != nil {
			return nil, err
		}
		return splice(assignment, start, w.i, []byte(value)), nil
	}

	old, err := w.list()
	if err != nil {
		return nil, err
	}
	wanted, err := (&walker{src: []byte(value)}).list()
	if err != nil {
		return nil, err
	}
	margin := assignment[:len(assignment)-len(bytes.TrimLeft(assignment, " \t"))]
	var b bytes.Buffer
	b.WriteByte('[')
	for _, p := range old.become(wanted, string(margin), eol) {
		b.WriteString(p.text)
	}
	b.WriteByte(']')
	return splice(assignment, start, w.i, b.Bytes()), nil
}

type partKind int

const (
	partSpace partKind = iota
	partNewline
	partComment
	partComma
	partElement
)

type part struct {
	kind partKind
	text string
}

// list is everything between a list's brackets, in order. Every comment in it is
// followed by a newline, and an edit has to leave it so.
type list []part

// list reads the list that starts here.
func (w *walker) list() (list, error) {
	var l list
	w.i++
	for {
		start, kind := w.i, partElement
		switch c := w.peek(); {
		case c == ']':
			w.i++
			return l, nil
		case c == ',':
			kind = partComma
			w.i++
		case c == '\n' || at(w.src, w.i, "\r\n"):
			kind = partNewline
			w.i += bytes.IndexByte(w.src[w.i:], '\n') + 1
		case c == '#':
			kind = partComment
			w.until("\r\n")
		case c == ' ' || c == '\t':
			kind = partSpace
			for w.peek() == ' ' || w.peek() == '\t' {
				w.i++
			}
		default:
			if err := w.value(nil); err != nil {
				return nil, err
			}
		}
		l = append(l, part{kind, string(w.src[start:w.i])})
	}
}

// become is the list with the elements of wanted, in that order. An element
// they share is not touched; one that is only in wanted goes in at the end.
func (l list) become(wanted list, margin, eol string) list {
	var want []string
	for _, p := range wanted {
		if p.kind == partElement {
			want = append(want, p.text)
		}
	}
	var gone []int
	for i := l.next(partElement, 0); i < len(l); i = l.next(partElement, i+1) {
		if len(want) > 0 && sameValue(l[i].text, want[0]) {
			want = want[1:]
		} else {
			gone = append(gone, i)
		}
	}
	// From the end, so that what is still to go is where it was, and beside the
	// comments it was beside.
	for _, i := range slices.Backward(gone) {
		l = l.without(i)
	}
	if len(want) > 0 {
		l = l.with(want, margin, eol)
	}
	return l
}

// next is the index of the first part of a kind from i on, or len(l).
func (l list) next(kind partKind, i int) int {
	for i < len(l) && l[i].kind != kind {
		i++
	}
	return i
}

// last is the index of the last part of a kind before i, or -1.
func (l list) last(kind partKind, i int) int {
	for i--; i >= 0 && l[i].kind != kind; i-- {
	}
	return i
}

// without takes out the element at i with one of the commas beside it. The
// comment on its line describes it and goes too, unless another element is still
// on that line. Comments on lines of their own stay.
func (l list) without(i int) list {
	lineStart, lineEnd := l.last(partNewline, i)+1, l.next(partNewline, i)
	drop := make([]bool, len(l))
	drop[i] = true

	// Either comma will do between two elements, so the one on the element's own
	// line goes. Only the comma after the first one has to, wherever it is. After
	// the last one it may be the comma on the line above that is left over, which
	// is legal, and leaves that line as it was.
	before, after := l.last(partComma, i), l.next(partComma, i)
	switch {
	case after < len(l) && (after < lineEnd || before < lineStart):
		drop[after] = true
		for j := i + 1; j < after; j++ {
			drop[j] = drop[j] || l[j].kind == partSpace && after < lineEnd
		}
		if after+1 < len(l) && l[after+1].kind == partSpace {
			drop[after+1] = true
		}
	case before >= lineStart:
		for j := before; j < i; j++ {
			drop[j] = true
		}
	}

	// An element before this one is beside the comment too, unless this one is a
	// string over several lines, which puts them on different ones.
	previous := l.last(partElement, i) >= lineStart
	beside := previous && !strings.Contains(l[i].text, "\n")
	if l.next(partElement, i+1) >= lineEnd && !beside {
		alone := !previous
		for j := lineStart; j < lineEnd; j++ {
			alone = alone && (drop[j] || l[j].kind != partComma)
		}
		for j := lineStart; j < lineEnd; j++ {
			drop[j] = drop[j] || l[j].kind == partComment || alone
		}
		for j := lineEnd - 1; lineEnd < len(l) && j >= lineStart && (drop[j] || l[j].kind == partSpace); j-- {
			drop[j] = true
		}
		if alone && lineStart > 0 && lineEnd < len(l) {
			drop[lineEnd] = true
		}
	}

	out := make(list, 0, len(l))
	for j, p := range l {
		if !drop[j] {
			out = append(out, p)
		}
	}
	return out
}

// with adds elements after the last one: on lines of their own if that is
// followed by a line break, and beside it if not.
func (l list) with(add []string, margin, eol string) list {
	last := l.last(partElement, len(l))
	comma := l.next(partComma, last+1)
	trailing := comma < len(l)
	if last >= 0 && !trailing {
		// Straight after the element, as its comment would swallow it.
		comma = last + 1
		l = slices.Insert(slices.Clone(l), comma, part{partComma, ","})
	}
	from := comma + 1
	if last < 0 {
		// What there is are comments, and the new elements go under them.
		from = max(l.last(partNewline, len(l)), 0)
		trailing = from < len(l)
	}

	var in list
	if nl := l.next(partNewline, from); nl < len(l) {
		indent := l.indent(margin)
		for i, text := range add {
			in = append(in, part{partSpace, indent}, part{partElement, text})
			if trailing || i < len(add)-1 {
				in = append(in, part{partComma, ","})
			}
			in = append(in, part{partNewline, eol})
		}
		return slices.Insert(slices.Clone(l), nl+1, in...)
	}
	for i, text := range add {
		if last >= 0 || i > 0 {
			in = append(in, part{partSpace, " "})
		}
		in = append(in, part{partElement, text})
		if last >= 0 && trailing || i < len(add)-1 {
			in = append(in, part{partComma, ","})
		}
	}
	if last < 0 {
		return in
	}
	return slices.Insert(slices.Clone(l), from, in...)
}

// indent is what the last element that starts a line has before it. Without
// one, a comment's will do, and then two spaces more than the setting's own.
func (l list) indent(margin string) string {
	for _, kind := range []partKind{partElement, partComment} {
		for i := l.last(kind, len(l)); i >= 0; i = l.last(kind, i) {
			switch {
			case i > 0 && l[i-1].kind == partNewline:
				return ""
			case i > 1 && l[i-1].kind == partSpace && l[i-2].kind == partNewline:
				return l[i-1].text
			}
		}
	}
	return margin + "  "
}

// sameValue compares two elements by what they mean, since one string can be
// written several ways.
func sameValue(x, y string) bool {
	if x == y {
		return true
	}
	var a, b map[string]any
	_, errA := toml.Decode("v = "+x, &a)
	_, errB := toml.Decode("v = "+y, &b)
	return errA == nil && errB == nil && equalAny(a, b)
}
