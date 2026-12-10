package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MarshalTOON encodes v as TOON (Token-Oriented Object Notation, spec v3).
//
// The value is first encoded as JSON, so TOON output always carries exactly
// the data and field order of the JSON output. Only encoding is implemented;
// pmx never reads TOON.
func MarshalTOON(v any) (string, error) {
	b, err := marshalJSON(v)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	node, err := decodeOrdered(dec)
	if err != nil {
		return "", err
	}
	var e toonEncoder
	e.root(node)
	return strings.TrimRight(e.b.String(), "\n"), nil
}

// field is one key of an object; objects keep their JSON key order.
type field struct {
	key string
	val any
}

type object []field

func decodeOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := object{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				val, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				obj = append(obj, field{kt.(string), val})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return obj, nil
		case '[':
			arr := []any{}
			for dec.More() {
				val, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return arr, nil
		}
		return nil, fmt.Errorf("unexpected delimiter %v", t)
	default:
		return tok, nil
	}
}

type toonEncoder struct {
	b strings.Builder
}

func (e *toonEncoder) line(depth int, s string) {
	e.b.WriteString(strings.Repeat("  ", depth))
	e.b.WriteString(s)
	e.b.WriteByte('\n')
}

func (e *toonEncoder) root(v any) {
	switch t := v.(type) {
	case object:
		e.fields(0, t)
	case []any:
		e.array(0, "", t)
	default:
		e.line(0, primitive(t))
	}
}

func (e *toonEncoder) fields(depth int, obj object) {
	for _, f := range obj {
		e.field(depth, toonKey(f.key), f.val)
	}
}

// field writes "key: value" in whichever shape the value needs.
func (e *toonEncoder) field(depth int, key string, v any) {
	switch t := v.(type) {
	case object:
		e.line(depth, key+":")
		e.fields(depth+1, t)
	case []any:
		e.array(depth, key, t)
	default:
		e.line(depth, key+": "+primitive(t))
	}
}

// array writes an array header and body. prefix is the key (or "- " marker
// content) that precedes the "[N]" header.
func (e *toonEncoder) array(depth int, prefix string, arr []any) {
	head := fmt.Sprintf("%s[%d]", prefix, len(arr))
	if len(arr) == 0 {
		e.line(depth, head+":")
		return
	}
	if allPrimitive(arr) {
		parts := make([]string, len(arr))
		for i, v := range arr {
			parts[i] = primitive(v)
		}
		e.line(depth, head+": "+strings.Join(parts, ","))
		return
	}
	if cols, ok := tabular(arr); ok {
		keys := make([]string, len(cols))
		for i, c := range cols {
			keys[i] = toonKey(c)
		}
		e.line(depth, head+"{"+strings.Join(keys, ",")+"}:")
		for _, v := range arr {
			obj := v.(object)
			cells := make([]string, len(cols))
			for i, c := range cols {
				cells[i] = primitive(lookup(obj, c))
			}
			e.line(depth+1, strings.Join(cells, ","))
		}
		return
	}
	e.line(depth, head+":")
	for _, v := range arr {
		e.listItem(depth+1, v)
	}
}

func (e *toonEncoder) listItem(depth int, v any) {
	switch t := v.(type) {
	case object:
		if len(t) == 0 {
			e.line(depth, "-")
			return
		}
		// First field sits on the hyphen line, the rest align under it.
		var sub toonEncoder
		sub.field(0, toonKey(t[0].key), t[0].val)
		first := strings.Split(strings.TrimRight(sub.b.String(), "\n"), "\n")
		e.line(depth, "- "+first[0])
		for _, l := range first[1:] {
			e.line(depth+1, l)
		}
		e.fields(depth+1, t[1:])
	case []any:
		var sub toonEncoder
		sub.array(0, "", t)
		lines := strings.Split(strings.TrimRight(sub.b.String(), "\n"), "\n")
		e.line(depth, "- "+lines[0])
		for _, l := range lines[1:] {
			e.line(depth+1, l)
		}
	default:
		e.line(depth, "- "+primitive(t))
	}
}

func isPrimitive(v any) bool {
	switch v.(type) {
	case object, []any:
		return false
	}
	return true
}

func allPrimitive(arr []any) bool {
	for _, v := range arr {
		if !isPrimitive(v) {
			return false
		}
	}
	return true
}

// tabular reports whether arr is a uniform array of flat objects, and returns
// the column order (taken from the first row).
func tabular(arr []any) ([]string, bool) {
	first, ok := arr[0].(object)
	if !ok || len(first) == 0 {
		return nil, false
	}
	cols := make([]string, len(first))
	for i, f := range first {
		cols[i] = f.key
	}
	for _, v := range arr {
		obj, ok := v.(object)
		if !ok || len(obj) != len(cols) {
			return nil, false
		}
		for _, c := range cols {
			if !has(obj, c) || !isPrimitive(lookup(obj, c)) {
				return nil, false
			}
		}
	}
	return cols, true
}

func has(obj object, key string) bool {
	for _, f := range obj {
		if f.key == key {
			return true
		}
	}
	return false
}

func lookup(obj object, key string) any {
	for _, f := range obj {
		if f.key == key {
			return f.val
		}
	}
	return nil
}

func primitive(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	case string:
		return toonString(t)
	}
	return toonString(fmt.Sprint(v))
}

var (
	bareKey     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)
	numericLike = regexp.MustCompile(`^-?\d+(\.\d+)?([eE][+-]?\d+)?$`)
)

func toonKey(k string) string {
	if bareKey.MatchString(k) {
		return k
	}
	return quote(k)
}

// toonString quotes s only when a bare token would be ambiguous.
func toonString(s string) string {
	if s == "" || s != strings.TrimSpace(s) ||
		s == "true" || s == "false" || s == "null" ||
		numericLike.MatchString(s) || strings.HasPrefix(s, "-") ||
		strings.ContainsAny(s, ",:\"\\[]{}") || hasControl(s) {
		return quote(s)
	}
	return s
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				// The spec defines only the five escapes above. Other control
				// characters have no place in pmx output, so drop them.
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
