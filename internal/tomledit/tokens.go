package tomledit

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
)

// Token is one comment, or one value that holds no others: a string, a number,
// a boolean or a date, wherever in the file it is written.
type Token struct {
	Start, End int // byte offsets into the source, quotes included
	// Path is the names that lead to the value, table id first, unquoted. A
	// comment has the path of the value it sits inside, or of what it follows on
	// the same line, and none when it stands on its own.
	Path    []string
	Comment bool
	Inside  bool     // a comment within a value, not after it
	Table   []string // for a comment on its own, the table it is in
	Above   []string // and the table it stands directly above, if any
}

// Tokens lists every value and comment in a file, in order.
//
// The scanner in this package finds lines, which is what splicing needs. Hiding
// a credential needs the value instead, in whichever of TOML's spellings it was
// written: inline, dotted, quoted, or over several lines. Like the scanner this
// is a locator and not a judge of what is legal. Pass it text the parser has
// accepted, and hold what is done with the answer to the parser again.
func Tokens(src []byte) ([]Token, error) {
	w := &walker{src: src}
	if bytes.HasPrefix(src, bom) {
		w.i = len(bom)
	}
	for {
		w.space(nil, true)
		if w.i >= len(src) {
			return w.out, nil
		}
		if w.peek() == '[' {
			next, before := w.i, len(w.out)
			for w.peek() == '[' {
				w.i++
			}
			path, err := w.name()
			if err != nil {
				return nil, err
			}
			for i := before - 1; i >= 0 && w.out[i].Path == nil && bytes.Count(src[w.out[i].End:next], []byte("\n")) == 1; i-- {
				w.out[i].Above, next = path, w.out[i].Start
			}
			w.table = path
			for w.peek() == ']' {
				w.i++
			}
			w.space(path, false)
			continue
		}
		if err := w.assignment(w.table); err != nil {
			return nil, err
		}
	}
}

type walker struct {
	src   []byte
	i     int
	out   []Token
	table []string
}

func (w *walker) peek() byte {
	if w.i < len(w.src) {
		return w.src[w.i]
	}
	return 0
}

func (w *walker) lost(want string) error {
	return fmt.Errorf("line %d: expected %s", 1+bytes.Count(w.src[:w.i], []byte("\n")), want)
}

// space skips blanks and records any comment, stopping at the end of the line
// unless newlines is set.
func (w *walker) space(path []string, newlines bool) {
	for w.i < len(w.src) {
		switch c := w.src[w.i]; {
		case c == ' ' || c == '\t' || newlines && (c == '\n' || c == '\r'):
			w.i++
		case c == '#':
			end := len(w.src)
			if nl := bytes.IndexByte(w.src[w.i:], '\n'); nl >= 0 {
				end = w.i + nl
			}
			text := bytes.TrimRight(w.src[w.i:end], "\r")
			t := Token{Start: w.i, End: w.i + len(text), Path: path, Comment: true, Inside: newlines && path != nil}
			if path == nil {
				t.Table = w.table
			}
			w.out = append(w.out, t)
			w.i = end
		default:
			return
		}
	}
}

// name reads a dotted name, each part bare or quoted.
func (w *walker) name() ([]string, error) {
	var parts []string
	for {
		w.space(nil, false)
		start := w.i
		switch w.peek() {
		case '"':
			w.i = skipBasic(w.src, w.i)
			s, err := unquoteBasic(string(w.src[start:w.i]))
			if err != nil {
				return nil, w.lost("a name")
			}
			parts = append(parts, s)
		case '\'':
			w.i = skipLiteral(w.src, w.i)
			parts = append(parts, strings.Trim(string(w.src[start:w.i]), "'"))
		default:
			w.until(" \t\r\n.=[]{},#\"'")
			if w.i == start {
				return nil, w.lost("a name")
			}
			parts = append(parts, string(w.src[start:w.i]))
		}
		w.space(nil, false)
		if w.peek() != '.' {
			return parts, nil
		}
		w.i++
	}
}

func (w *walker) until(stop string) {
	for w.i < len(w.src) && strings.IndexByte(stop, w.src[w.i]) < 0 {
		w.i++
	}
}

func (w *walker) assignment(under []string) error {
	name, err := w.name()
	if err != nil {
		return err
	}
	if w.peek() != '=' {
		return w.lost("'='")
	}
	w.i++
	path := slices.Concat(under, name)
	w.space(path, false)
	if err := w.value(path); err != nil {
		return err
	}
	w.space(path, false)
	return nil
}

func (w *walker) value(path []string) error {
	start := w.i
	switch c := w.peek(); c {
	case '[', '{':
		w.i++
		for {
			w.space(path, true)
			switch w.peek() {
			case ']', '}':
				w.i++
				return nil
			case ',':
				w.i++
				continue
			}
			var err error
			if c == '[' {
				err = w.value(path)
			} else {
				err = w.assignment(path)
			}
			if err != nil {
				return err
			}
		}
	case '"', '\'':
		w.str(c)
	default:
		w.until(",]}#\r\n")
		w.i = start + len(bytes.TrimRight(w.src[start:w.i], " \t"))
		if w.i == start {
			return w.lost("a value")
		}
	}
	w.out = append(w.out, Token{Start: start, End: w.i, Path: path})
	return nil
}

// str moves past the string that starts at a quote.
func (w *walker) str(quote byte) {
	delim := strings.Repeat(string(quote), 3)
	if !at(w.src, w.i, delim) {
		if quote == '"' {
			w.i = skipBasic(w.src, w.i)
		} else {
			w.i = skipLiteral(w.src, w.i)
		}
		return
	}
	for w.i += 3; w.i < len(w.src); w.i++ {
		if quote == '"' && w.src[w.i] == '\\' {
			w.i++
		} else if at(w.src, w.i, delim) {
			w.i = skipRun(w.src, w.i)
			return
		}
	}
	w.i = len(w.src)
}
