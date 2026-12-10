package output

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

type row struct {
	Ref     string `json:"ref"`
	Subject string `json:"subject"`
	Size    int    `json:"size"`
	Unread  bool   `json:"unread"`
}

func TestMarshalTOON(t *testing.T) {
	type nested struct {
		Code string `json:"code"`
		Hint string `json:"hint,omitempty"`
	}
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"flat object", struct {
			A string `json:"a"`
			B int    `json:"b"`
			C bool   `json:"c"`
			D *int   `json:"d"`
		}{"x", 2, true, nil}, "a: x\nb: 2\nc: true\nd: null"},
		{"nested object", struct {
			Error nested `json:"error"`
		}{nested{"E", "do it"}}, "error:\n  code: E\n  hint: do it"},
		{"primitive array", struct {
			Tags []string `json:"tags"`
		}{[]string{"a", "b c", "d,e"}}, `tags[3]: a,b c,"d,e"`},
		{"empty array", struct {
			Tags []string `json:"tags"`
		}{[]string{}}, "tags[0]:"},
		{"tabular", struct {
			Results []row  `json:"results"`
			Next    string `json:"next_cursor"`
		}{[]row{{"me.h_1", "Hello", 18, true}, {"me.h_2", "Re: plans", 6, false}}, "c_2"},
			"results[2]{ref,subject,size,unread}:\n  me.h_1,Hello,18,true\n  me.h_2,\"Re: plans\",6,false\nnext_cursor: c_2"},
		{"list of non-uniform objects", struct {
			Items []any `json:"items"`
		}{[]any{
			map[string]any{"a": 1},
			struct {
				Name string   `json:"name"`
				Tags []string `json:"tags"`
			}{"n", []string{"x"}},
			"plain",
		}}, "items[3]:\n  - a: 1\n  - name: n\n    tags[1]: x\n  - plain"},
		{"root array", []int{1, 2, 3}, "[3]: 1,2,3"},
		{"quoting", struct {
			Empty   string `json:"empty"`
			Num     string `json:"num"`
			Bool    string `json:"bool"`
			Colon   string `json:"colon"`
			Dash    string `json:"dash"`
			Space   string `json:"space"`
			Newline string `json:"newline"`
			Quote   string `json:"quote"`
			Plain   string `json:"plain"`
			Unicode string `json:"unicode"`
		}{"", "42", "true", "a: b", "-x", " pad", "a\nb", `say "hi"`, "hello world", "héllo ✓"},
			"empty: \"\"\nnum: \"42\"\nbool: \"true\"\ncolon: \"a: b\"\ndash: \"-x\"\nspace: \" pad\"\nnewline: \"a\\nb\"\nquote: \"say \\\"hi\\\"\"\nplain: hello world\nunicode: héllo ✓"},
		{"odd key", map[string]int{"a b": 1}, `"a b": 1`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := MarshalTOON(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}
}

type textual struct {
	N int `json:"n"`
}

func (t textual) RenderText(w io.Writer) { io.WriteString(w, "human\n") }

func TestWriteFormats(t *testing.T) {
	for f, want := range map[Format]string{
		Text: "human\n",
		TOON: "n: 3\n",
		JSON: "{\"n\":3}\n",
	} {
		var b bytes.Buffer
		if err := Write(&b, f, textual{3}); err != nil {
			t.Fatal(err)
		}
		if b.String() != want {
			t.Errorf("%s: got %q want %q", f, b.String(), want)
		}
	}
}

func TestWriteErrorEnvelope(t *testing.T) {
	e := Errorf(ExitPermission, CodePermissionDenied, "profile %q does not allow %q", "triage", "send")
	e.Needed = "send"
	e.Hint = `ask the user to grant "send" to this profile`

	var b bytes.Buffer
	if err := WriteError(&b, TOON, e); err != nil {
		t.Fatal(err)
	}
	want := "error:\n  code: PERMISSION_DENIED\n  message: \"profile \\\"triage\\\" does not allow \\\"send\\\"\"\n  needed: send\n  hint: \"ask the user to grant \\\"send\\\" to this profile\"\n"
	if b.String() != want {
		t.Errorf("toon:\n%s\nwant:\n%s", b.String(), want)
	}

	b.Reset()
	WriteError(&b, JSON, e)
	if !strings.HasPrefix(b.String(), `{"error":{"code":"PERMISSION_DENIED","message":`) || strings.Contains(b.String(), "Exit") {
		t.Errorf("json: %s", b.String())
	}

	b.Reset()
	WriteError(&b, Text, e)
	if !strings.Contains(b.String(), "error: PERMISSION_DENIED") || !strings.Contains(b.String(), "needed: send") {
		t.Errorf("text: %s", b.String())
	}
}

func TestParseFormat(t *testing.T) {
	for _, ok := range []string{"text", "toon", "json"} {
		if _, err := ParseFormat(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	if _, err := ParseFormat("yaml"); err == nil {
		t.Error("yaml accepted")
	}
}
