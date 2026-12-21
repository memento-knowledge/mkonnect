package websignin

import (
	"testing"
	"time"
)

func TestExtractHiddenFields(t *testing.T) {
	tests := []struct {
		name string
		page string
		want map[string]string
		ok   bool
	}{
		{"double quotes", `<input type="hidden" name="csrf" value="a1">`, map[string]string{"csrf": "a1"}, true},
		{"single quotes, reversed order", `<INPUT value='b&amp;2' NAME='csrf'/>`, map[string]string{"csrf": "b&2"}, true},
		{"unquoted", `<input name=csrf value=c3>`, map[string]string{"csrf": "c3"}, true},
		{"same value twice", `<input name="csrf" value="d"><input name="csrf" value="d">`, map[string]string{"csrf": "d"}, true},
		{"different values twice", `<input name="csrf" value="d"><input name="csrf" value="e">`, nil, false},
		{"missing", `<input name="other" value="x">`, nil, false},
		{"not an input tag", `<inputs name="csrf" value="x">`, nil, false},
		{"unterminated", `<input name="csrf" value="x`, map[string]string{"csrf": "x"}, true},
		{"Latin-1 bytes before the field", "<p>\xe9\xe9\xe9</p><input type=\"hidden\" name=\"csrf\" value=\"abc\">", map[string]string{"csrf": "abc"}, true},
		{"letters whose lower case is longer", `<h1>GİRİŞ</h1><input type="hidden" name="csrf" value="abc">`, map[string]string{"csrf": "abc"}, true},
		{"letters whose lower case is shorter", " x<INPUT \u212avalue='a'>x<input name=csrf value=k>", map[string]string{"csrf": "k"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := extractHiddenFields(tt.page, []string{"csrf"})
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if ok && got["csrf"] != tt.want["csrf"] {
				t.Fatalf("got %q, want %q", got["csrf"], tt.want["csrf"])
			}
		})
	}
}

func FuzzExtractHiddenFields(f *testing.F) {
	for _, seed := range []string{
		`<input type="hidden" name="csrf" value="a1">`,
		`<input name=csrf value='x'`,
		`<input<input name="csrf"`,
		`<input name="csrf" value="&#x41;">`,
		"<input\x00name=csrf>",
		" x<INPUT \u212avalue='a'>x",
		"<p>\xe9</p><input name=csrf value=a>",
		"<h1>G\u0130R\u0130\u015e</h1><input name=csrf>",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, page string) {
		got, ok := extractHiddenFields(page, []string{"csrf", "state"})
		if ok && (len(got) != 2) {
			t.Fatalf("a usable result must name every field, got %v", got)
		}
	})
}

func TestJWTExpiry(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	if got, ok := jwtExpiry(jwt(float64(exp.Unix()))); !ok || !got.Equal(exp) {
		t.Fatalf("got %v %v, want %v", got, ok, exp)
	}
	for name, tok := range map[string]string{
		"opaque":             "opaque-token",
		"two segments":       "a.b",
		"milliseconds exp":   jwt(float64(exp.UnixMilli())),
		"no exp":             "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ4In0.s",
		"non-object payload": "eyJhbGciOiJub25lIn0.WzFd.s",
	} {
		if _, ok := jwtExpiry(tok); ok {
			t.Errorf("%s: must not read as a bounded JWT", name)
		}
	}
}
