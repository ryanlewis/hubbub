package tomledit

import "bytes"

// The hub asks for a byte range or for one key by name. The tests want the text
// itself and every key at once, found by the same scanner.

// Block returns a table's whole block, comments included.
func Block(src []byte, id string) ([]byte, error) {
	start, end, err := Span(src, id)
	if err != nil {
		return nil, err
	}
	return src[start:end], nil
}

// KeyLine is one `key = value` assignment found in a block body.
type KeyLine struct {
	Name  string
	Value string // the raw TOML value text, trailing comment included
	Start int    // byte offset of the assignment within the body
	End   int    // byte offset just past the assignment's last newline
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
