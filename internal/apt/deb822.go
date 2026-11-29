// Package apt reads .deb files and maintains a signed apt repository.
package apt

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
)

// Paragraph is one deb822 stanza (a control file, or one entry of a Packages
// or Release file). Field order and multi-line values are preserved.
type Paragraph struct {
	names  []string
	values map[string]string // keyed by lower-case name
}

// Get returns the value of a field (case-insensitive name). For multi-line
// fields the continuation lines follow a "\n", keeping their leading space.
func (p *Paragraph) Get(name string) string {
	return p.values[strings.ToLower(name)]
}

// Has reports whether the field is present.
func (p *Paragraph) Has(name string) bool {
	_, ok := p.values[strings.ToLower(name)]
	return ok
}

// Set adds or replaces a field; new fields go at the end.
func (p *Paragraph) Set(name, value string) {
	key := strings.ToLower(name)
	if p.values == nil {
		p.values = map[string]string{}
	}
	if _, ok := p.values[key]; !ok {
		p.names = append(p.names, name)
	}
	p.values[key] = value
}

// Names returns the field names in order.
func (p *Paragraph) Names() []string { return append([]string(nil), p.names...) }

// Bytes serializes the paragraph, without the trailing blank line.
func (p *Paragraph) Bytes() []byte {
	var b bytes.Buffer
	for _, name := range p.names {
		v := p.values[strings.ToLower(name)]
		if v == "" || strings.HasPrefix(v, "\n") {
			fmt.Fprintf(&b, "%s:%s\n", name, v)
		} else {
			fmt.Fprintf(&b, "%s: %s\n", name, v)
		}
	}
	return b.Bytes()
}

// ParseParagraphs parses deb822 data: paragraphs separated by blank lines,
// "Name: value" fields, continuation lines starting with a space or tab.
func ParseParagraphs(data []byte) ([]Paragraph, error) {
	var (
		paras []Paragraph
		cur   *Paragraph
		last  string
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSuffix(sc.Text(), "\r")
		switch {
		case strings.TrimSpace(line) == "":
			cur, last = nil, ""
		case line[0] == ' ' || line[0] == '\t':
			if cur == nil || last == "" {
				return nil, fmt.Errorf("line %d: continuation line without a field", n)
			}
			cur.values[last] += "\n" + line
		case line[0] == '#' && cur == nil:
			// comment between paragraphs
		default:
			name, value, ok := strings.Cut(line, ":")
			if !ok || name == "" || strings.ContainsAny(name, " \t") {
				return nil, fmt.Errorf("line %d: expected \"Field: value\", got %q", n, line)
			}
			if cur == nil {
				paras = append(paras, Paragraph{values: map[string]string{}})
				cur = &paras[len(paras)-1]
			}
			key := strings.ToLower(name)
			if _, dup := cur.values[key]; dup {
				return nil, fmt.Errorf("line %d: duplicate field %s", n, name)
			}
			cur.names = append(cur.names, name)
			cur.values[key] = strings.TrimLeft(value, " \t")
			last = key
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return paras, nil
}

// JoinParagraphs serializes paragraphs separated by blank lines.
func JoinParagraphs(paras []Paragraph) []byte {
	var b bytes.Buffer
	for i := range paras {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.Write(paras[i].Bytes())
	}
	return b.Bytes()
}
