// Package aci verifies Attested Confidential Inference reports and speaks the
// E2EE v2 and v2.1 field encryption, so a prompt can cross BitLLM peers sealed
// to a model server's TEE. Spec: github.com/Dstack-TEE/private-ai-gateway, spec/.
package aci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxSafe is the largest integer a JSON number may hold and still mean the
// same to every reader (I-JSON, RFC 7493): 2^53 - 1.
const maxSafe = 1<<53 - 1

// canonical returns the RFC 8785 (JCS) form of a JSON value decoded with
// UseNumber: members sorted by UTF-16 code unit, and every number written the
// way ECMAScript writes the double it reads as. That is also what the TEE's
// gateway does (serde_json_canonicalizer), so both sides get the same bytes
// for the same JSON, whatever spelling a number had on the wire.
func canonical(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeJCS(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// safeNumbers refuses a JSON value that holds an integer beyond ±(2^53 - 1),
// however it is written. A request body must be I-JSON (RFC 7493, spec
// §10.3): JCS writes such a number as the double next to it, so the digest
// would cover a number other than the one that is sent on.
func safeNumbers(v any) error {
	switch x := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return fmt.Errorf("the number %.40s does not fit a double", string(x))
		}
		return safeNumbers(f)
	case float64:
		if math.Abs(x) > maxSafe && x == math.Trunc(x) {
			return fmt.Errorf("the integer %v is beyond 2^53", x)
		}
	case int64:
		return safeNumbers(float64(x))
	case int:
		return safeNumbers(float64(x))
	case []any:
		for _, e := range x {
			if err := safeNumbers(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range x {
			if err := safeNumbers(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeJCS(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case json.Number:
		s, err := jcsNumber(string(x))
		if err != nil {
			return err
		}
		b.WriteString(s)
	case float64:
		s, err := es6Number(x)
		if err != nil {
			return err
		}
		b.WriteString(s)
	case int64:
		return writeJCS(b, float64(x))
	case int:
		return writeJCS(b, float64(x))
	case string:
		writeJCSString(b, x)
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeJCS(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, compareUTF16)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJCSString(b, k)
			b.WriteByte(':')
			if err := writeJCS(b, x[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("jcs: unsupported type %T", v)
	}
	return nil
}

// compareUTF16 orders two strings by their UTF-16 code units, as JCS sorts
// member names. For ASCII that is byte order. It differs from byte order only
// where a character beyond U+FFFF meets one from U+E000 to U+FFFF.
func compareUTF16(a, b string) int {
	ascii := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] >= utf8.RuneSelf {
				return false
			}
		}
		return true
	}
	if ascii(a) && ascii(b) {
		return strings.Compare(a, b)
	}
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

// jcsNumber is the JCS form of a JSON number token: of the double it reads as.
func jcsNumber(tok string) (string, error) {
	f, err := strconv.ParseFloat(tok, 64)
	if err != nil {
		return "", fmt.Errorf("jcs: number %.40s does not fit a double", tok)
	}
	return es6Number(f)
}

// es6Number writes a double as ECMAScript's Number::toString does, which is
// the number form of RFC 8785 §3.2.2.3: the shortest digits that read back as
// the same double, with an exponent only below 1e-6 and from 1e21.
func es6Number(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", fmt.Errorf("jcs: %v is not a JSON number", f)
	}
	if f == 0 {
		return "0", nil // also for -0
	}
	s := strconv.FormatFloat(math.Abs(f), 'e', -1, 64) // d.ddde±xx, shortest
	mant, exp, _ := strings.Cut(s, "e")
	e, _ := strconv.Atoi(exp)
	digits := strings.Replace(mant, ".", "", 1)
	k, n := len(digits), e+1 // the value is 0.digits × 10^n
	var out string
	switch {
	case k <= n && n <= 21:
		out = digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		out = digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		out = "0." + strings.Repeat("0", -n) + digits
	default:
		out = digits[:1]
		if k > 1 {
			out += "." + digits[1:]
		}
		if n-1 < 0 {
			out += "e-" + strconv.Itoa(1-n)
		} else {
			out += "e+" + strconv.Itoa(n-1)
		}
	}
	if f < 0 {
		out = "-" + out
	}
	return out, nil
}

func writeJCSString(b *bytes.Buffer, s string) {
	const hex = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			b.WriteString(`\u00`)
			b.WriteByte(hex[r>>4])
			b.WriteByte(hex[r&0xf])
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}
