package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// checkFieldNames refuses a request in which an object names a field twice,
// counting names that differ only by case as the same.
//
// JSON readers disagree on what such a request says. Go's matches names
// whatever their case and keeps the last, others keep the first, or see two
// fields. Parts of a request are passed on as sent, so without this the router
// could check one reading and a backend act on the other: an image part that
// also says "Type":"text" would pass as text.
//
// It looks at the request's own fields and at everything in its messages and
// tools, except what is the caller's own data, where names that differ by case
// are legitimate. body must be valid JSON.
func checkFieldNames(body []byte) error {
	if tooDeep(body) {
		return fmt.Errorf("the request is nested more than %d levels deep", maxDepth)
	}
	s := fieldScanner{b: body}
	s.space()
	if s.i >= len(s.b) || s.b[s.i] != '{' {
		return nil
	}
	return s.object(func(name string) bool {
		switch name {
		case "MESSAGES", "INPUT", "SYSTEM", "TOOLS":
			return true
		}
		return false
	})
}

// maxDepth is how deeply a request may nest: far beyond any real one, and well
// inside what encoding/json will write once it is wrapped for a client.
const maxDepth = 1000

func tooDeep(body []byte) bool {
	depth, inString := 0, false
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case inString:
			if c == '\\' {
				i++
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
		case c == '{' || c == '[':
			if depth++; depth > maxDepth {
				return true
			}
		case c == '}' || c == ']':
			depth--
		}
	}
	return false
}

// callersData are the fields within messages and tools that hold tool inputs
// and JSON schemas, as foldName gives them.
var callersData = map[string]bool{
	"INPUT":          true,
	"ARGUMENTS":      true,
	"INPUT_SCHEMA":   true,
	"INPUT_EXAMPLES": true,
	"OUTPUT_SCHEMA":  true,
	"PARAMETERS":     true,
	"SCHEMA":         true,
}

func checkedWithin(name string) bool { return !callersData[name] }

// fieldScanner walks JSON already known to be valid, once and without
// decoding it, since a request can be many megabytes of text and images.
type fieldScanner struct {
	b []byte
	i int
}

func (s *fieldScanner) space() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\r', '\n':
			s.i++
		default:
			return
		}
	}
}

// str returns the string at i, quotes included, and moves past it.
func (s *fieldScanner) str() []byte {
	start := s.i
	for s.i++; ; {
		n := bytes.IndexByte(s.b[s.i:], '"')
		if n < 0 {
			s.i = len(s.b)
			return s.b[start:]
		}
		s.i += n + 1
		// The quote is escaped if an odd number of backslashes precede it.
		slashes := 0
		for j := s.i - 2; j > start && s.b[j] == '\\'; j-- {
			slashes++
		}
		if slashes%2 == 0 {
			return s.b[start:s.i]
		}
	}
}

// skip moves past the value at i.
func (s *fieldScanner) skip() {
	depth := 0
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case '"':
			s.str()
			if depth == 0 {
				return
			}
			continue
		case '{', '[':
			depth++
		case '}', ']':
			if depth == 0 { // the end of what holds a number or literal
				return
			}
			depth--
			if depth == 0 {
				s.i++
				return
			}
		case ',':
			if depth == 0 {
				return
			}
		}
		s.i++
	}
}

// value checks the value at i and everything in it.
func (s *fieldScanner) value() error {
	switch s.b[s.i] {
	case '{':
		return s.object(checkedWithin)
	case '[':
		s.i++
		for n := 0; ; n++ {
			if s.space(); s.i >= len(s.b) {
				return nil
			}
			if s.b[s.i] == ']' {
				s.i++
				return nil
			}
			if err := s.value(); err != nil {
				return at(fmt.Sprintf("[%d]", n), err)
			}
			if s.space(); s.i < len(s.b) && s.b[s.i] == ',' {
				s.i++
			}
		}
	default:
		s.skip()
		return nil
	}
}

// object checks the names in the object at i, and the values of those that
// within accepts.
func (s *fieldScanner) object(within func(name string) bool) error {
	seen := make(map[string]string, 8)
	for s.i++; ; {
		if s.space(); s.i >= len(s.b) {
			return nil
		}
		switch s.b[s.i] {
		case '}':
			s.i++
			return nil
		case ',':
			s.i++
			continue
		}
		name := fieldName(s.str())
		folded := foldName(name)
		if first, dup := seen[folded]; dup {
			if first == name {
				return &fieldError{msg: fmt.Sprintf("field %q is given twice", clip(name))}
			}
			return &fieldError{msg: fmt.Sprintf("fields %q and %q differ only by case", clip(first), clip(name))}
		}
		seen[folded] = name
		s.space()
		s.i++ // the colon
		if s.space(); s.i >= len(s.b) {
			return nil
		}
		if !within(folded) {
			s.skip()
			continue
		}
		if err := s.value(); err != nil {
			return at("."+clip(name), err)
		}
	}
}

// fieldError is an ambiguous field and where it is.
type fieldError struct{ path, msg string }

func (e *fieldError) Error() string {
	if e.path == "" {
		return e.msg
	}
	return strings.TrimPrefix(e.path, ".") + ": " + e.msg
}

func at(step string, err error) error {
	if e, ok := err.(*fieldError); ok && len(e.path) < 200 {
		e.path = step + e.path
	}
	return err
}

// clip keeps a caller's field name from filling the error and the log.
func clip(name string) string {
	if len(name) > 64 {
		return strings.ToValidUTF8(name[:64], "") + "..."
	}
	return name
}

func fieldName(quoted []byte) string {
	inner := quoted[1 : len(quoted)-1]
	if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
		return string(inner)
	}
	var name string
	if json.Unmarshal(quoted, &name) != nil {
		return string(inner)
	}
	return name
}

// foldName maps names encoding/json takes for the same field to one string.
// Upper-casing alone would miss the few letters, such as the long s, that fold
// to an ASCII one.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf {
			if 'a' <= r && r <= 'z' {
				r -= 'a' - 'A'
			}
			return r
		}
		for {
			next := unicode.SimpleFold(r)
			if next <= r { // wrapped round to the smallest
				return next
			}
			r = next
		}
	}, name)
}
