package aci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"
)

// FuzzCanonicalJSON checks the JCS writer on JSON a peer can send: whatever
// the spelling, escapes or member order on the wire, the canonical bytes must
// be valid JSON that means the same thing, be stable when written again, and
// list object members in UTF-16 order.
func FuzzCanonicalJSON(f *testing.F) {
	for _, s := range []string{
		// Number forms from TestCanonicalJSON.
		"0", "-0", "-0.0", "1", "-1", "1.0", "1e0", "100", "1e2",
		"0.7", "-0.25", "0.00012", "0.000001", "1e-7", "0.0000001",
		"1.5e-7", "1e21", "1e20", "1E+2", "5e-324",
		"1.7976931348623157e308", "9007199254740991", "-9007199254740991",
		"333333333.3333333", "1424953923781206.2", "9.999999999999997e22",
		"1e23", "4.5", "0.002", "2.5e-5", "123.456e3", "1.0E-5",
		"1796073845", "9007199254740993", "18446744073709551615",
		"123456789012345680000", "1e400", "1e-400",
		// The plain/exponent boundary and its neighbours, both signs.
		"0.000001", "0.0000011", "9.99e-7", "1e20", "1e21",
		"-0.000001", "-0.0000011", "-9.99e-7", "-1e20", "-1e21",
		// Member order, escapes and text from TestCanonicalJSON.
		`{"\u20ac":"Euro Sign","\r":"Carriage Return","\ufb33":"Hebrew Letter Dalet With Dagesh","1":"One","\ud83d\ude00":"Emoji: Grinning Face","\u0080":"Control","\u00f6":"Latin Small Letter O With Diaeresis"}`,
		`{"s":"\u003c\/tag\u003e \"q\" \\ \u0007 \u2028 é 中"}`,
		`{"a\b\f\n\r\t\"\\\u0000\u001f<>&": [true, false, null, {"z": -1.5, "y": [1e21, 0.000001]}]}`,
		// Hostile shapes a peer can send.
		`[]`, `"x"`, `true`, `null`, `{}`, `[[]]`, `{"a":{"b":{"c":1}}}`,
		`123`, `[[[[[[[[[[1]]]]]]]]]]`, `{"a":1,"a":2}`, `not json`, ``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Skip("not one JSON value")
		}
		if _, err := d.Token(); err != io.EOF {
			t.Skip("text after the JSON value")
		}
		out, err := canonical(v)
		if err != nil {
			// The only value that cannot be written is a number that does
			// not fit a float64.
			if !fzAciHasUnfitNumber(v) {
				t.Fatalf("canonical failed on %s with no number out of float64 range: %v", data, err)
			}
			return
		}
		if !json.Valid(out) {
			t.Fatalf("canonical(%s) = %s is not valid JSON", data, out)
		}
		// The output must decode to the same value as the input.
		d2 := json.NewDecoder(bytes.NewReader(out))
		d2.UseNumber()
		var back any
		if err := d2.Decode(&back); err != nil {
			t.Fatalf("canonical output %s does not decode: %v", out, err)
		}
		if _, err := d2.Token(); err != io.EOF {
			t.Fatalf("canonical output %s has trailing text", out)
		}
		fzAciSameValue(t, v, back, "$")
		// Writing the canonical form again must give the same bytes.
		again, err := canonical(back)
		if err != nil {
			t.Fatalf("canonical of canonical output %s: %v", out, err)
		}
		if !bytes.Equal(again, out) {
			t.Fatalf("canonical is not idempotent: %s -> %s -> %s", data, out, again)
		}
		// Object members must be in UTF-16 code unit order in the output.
		if err := fzAciCheckOrder(out); err != nil {
			t.Fatalf("canonical(%s) = %s: %v", data, out, err)
		}
	})
}

// fzAciHasUnfitNumber reports whether v holds a number that strconv cannot
// read as a finite float64.
func fzAciHasUnfitNumber(v any) bool {
	switch x := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err != nil || math.IsInf(f, 0) || math.IsNaN(f)
	case []any:
		for _, e := range x {
			if fzAciHasUnfitNumber(e) {
				return true
			}
		}
	case map[string]any:
		for _, e := range x {
			if fzAciHasUnfitNumber(e) {
				return true
			}
		}
	}
	return false
}

// fzAciSameValue compares two JSON-decoded values: same structure and strings,
// and numbers equal as float64 (so -0 equals 0).
func fzAciSameValue(t *testing.T, a, b any, path string) {
	t.Helper()
	switch x := a.(type) {
	case nil:
		if b != nil {
			t.Fatalf("%s: null became %#v", path, b)
		}
	case bool:
		y, ok := b.(bool)
		if !ok || x != y {
			t.Fatalf("%s: %v became %#v", path, x, b)
		}
	case string:
		y, ok := b.(string)
		if !ok || x != y {
			t.Fatalf("%s: string %q became %#v", path, x, b)
		}
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			t.Fatalf("%s: number %s became %#v", path, x, b)
		}
		fa, errA := strconv.ParseFloat(string(x), 64)
		fb, errB := strconv.ParseFloat(string(y), 64)
		if errA != nil || errB != nil {
			t.Fatalf("%s: number %s / %s: %v %v", path, x, y, errA, errB)
		}
		if fa != fb { // -0 == 0 in Go
			t.Fatalf("%s: number %s (%v) became %s (%v)", path, x, fa, y, fb)
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			t.Fatalf("%s: list of %d became %#v", path, len(x), b)
		}
		for i := range x {
			fzAciSameValue(t, x[i], y[i], fmt.Sprintf("%s[%d]", path, i))
		}
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			t.Fatalf("%s: object of %d members became %#v", path, len(x), b)
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok {
				t.Fatalf("%s: member %q is missing", path, k)
			}
			fzAciSameValue(t, xv, yv, path+"."+k)
		}
	default:
		t.Fatalf("%s: unexpected type %T", path, a)
	}
}

// fzAciCheckOrder walks the JSON in out with a token decoder and checks that
// the members of every object are in strictly increasing UTF-16 code unit
// order.
func fzAciCheckOrder(out []byte) error {
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber()
	var walk func() error
	walk = func() error {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			if n, ok := tok.(json.Number); ok {
				return fzAciCheckNumberToken(string(n))
			}
			return nil
		}
		switch delim {
		case '{':
			prev, first := "", true
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return err
				}
				key, ok := kt.(string)
				if !ok {
					return fmt.Errorf("object key is %T, not a string", kt)
				}
				if !first && !fzAciUTF16Less(prev, key) {
					return fmt.Errorf("members %q and %q are not in UTF-16 order", prev, key)
				}
				first, prev = false, key
				if err := walk(); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil || end != json.Delim('}') {
				return fmt.Errorf("object not closed: %v %v", end, err)
			}
		case '[':
			for d.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil || end != json.Delim(']') {
				return fmt.Errorf("list not closed: %v %v", end, err)
			}
		default:
			return fmt.Errorf("unexpected delimiter %v", delim)
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("text after the JSON value")
	}
	return nil
}

// fzAciUTF16Less reports whether a sorts before b by UTF-16 code units.
func fzAciUTF16Less(a, b string) bool {
	ua := utf16.Encode([]rune(a))
	ub := utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// fzAciCheckNumberToken checks one number token as RFC 8785 writes it: zero is
// "0", plain decimal from 1e-6 up to below 1e21, and an exponent with an
// explicit sign and no leading zero outside that range, with one digit before
// the point in exponent form and no trailing zero after a decimal point. The
// digest and MAC cover these bytes, so the spelling matters.
func fzAciCheckNumberToken(tok string) error {
	f, err := strconv.ParseFloat(tok, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return fmt.Errorf("number %s does not read as a finite double", tok)
	}
	if tok == "0" {
		return nil
	}
	if f == 0 {
		return fmt.Errorf("number %s: zero is written 0", tok)
	}
	body := strings.TrimPrefix(tok, "-")
	mant, exp, hasExp := body, "", false
	if i := strings.IndexByte(body, 'e'); i >= 0 {
		mant, exp, hasExp = body[:i], body[i+1:], true
	}
	if strings.ContainsAny(mant, "+-") {
		return fmt.Errorf("number %s: sign or + inside the mantissa", tok)
	}
	if hasExp {
		if exp == "" || (exp[0] != '+' && exp[0] != '-') {
			return fmt.Errorf("number %s: exponent needs an explicit sign", tok)
		}
		digits := exp[1:]
		if digits == "" || digits[0] == '0' {
			return fmt.Errorf("number %s: exponent has a leading zero or no digits", tok)
		}
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				return fmt.Errorf("number %s: bad exponent", tok)
			}
		}
	}
	intPart, frac, hasDot := mant, "", false
	if i := strings.IndexByte(mant, '.'); i >= 0 {
		intPart, frac, hasDot = mant[:i], mant[i+1:], true
	}
	if intPart == "" || (intPart[0] == '0' && len(intPart) > 1) {
		return fmt.Errorf("number %s: no integer digit or a leading zero", tok)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return fmt.Errorf("number %s: bad integer digits", tok)
		}
	}
	if hasExp && len(intPart) != 1 {
		return fmt.Errorf("number %s: exponent form needs one digit before the point", tok)
	}
	if hasDot {
		if frac == "" {
			return fmt.Errorf("number %s: no digits after the decimal point", tok)
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return fmt.Errorf("number %s: bad fraction digits", tok)
			}
		}
		if frac[len(frac)-1] == '0' {
			return fmt.Errorf("number %s: trailing zero after the decimal point", tok)
		}
	}
	a := math.Abs(f)
	wantExp := a < 1e-6 || a >= 1e21
	if hasExp != wantExp {
		return fmt.Errorf("number %s: exponent is %v, want %v for its value", tok, hasExp, wantExp)
	}
	return nil
}
