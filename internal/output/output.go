// Package output encodes command results and errors as text, TOON or JSON.
//
// TOON and JSON share one schema: a result is a Go value with json tags, JSON
// is its direct encoding and TOON is derived from that same JSON. The text
// form is for people and is not a stable interface (DESIGN.md §6).
package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Format is an output encoding.
type Format string

const (
	Text Format = "text"
	TOON Format = "toon"
	JSON Format = "json"
)

// ParseFormat validates a format name.
func ParseFormat(s string) (Format, error) {
	switch Format(s) {
	case Text, TOON, JSON:
		return Format(s), nil
	}
	return "", fmt.Errorf("unknown format %q (want text, toon or json)", s)
}

// TextRenderer is implemented by results that have a human-readable form.
type TextRenderer interface {
	RenderText(w io.Writer)
}

// Write encodes v to w in the given format.
func Write(w io.Writer, f Format, v any) error {
	switch f {
	case JSON:
		b, err := marshalJSON(v)
		if err != nil {
			return err
		}
		_, err = w.Write(append(b, '\n'))
		return err
	case TOON:
		s, err := MarshalTOON(v)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, s+"\n")
		return err
	default:
		if r, ok := v.(TextRenderer); ok {
			r.RenderText(w)
			return nil
		}
		// No text form defined: TOON is the most readable fallback.
		s, err := MarshalTOON(v)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, s+"\n")
		return err
	}
}

func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
