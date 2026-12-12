// Package canonical reproduces the encodings Beacon has always written to
// durable state and signed identities: compact, key-sorted, ASCII-only JSON and
// microsecond UTC timestamps. Stored events and signed approval IDs depend on
// these bytes, so they must not drift from the v0.9 controller.
package canonical

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Decode parses exactly one JSON value, keeping numbers as json.Number.
func Decode(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("expected one JSON value")
	}
	return value, nil
}

// JSON encodes a value as compact JSON with sorted object keys and every
// non-ASCII character escaped. Values that are not already decoded JSON are
// first passed through encoding/json.
func JSON(value any) ([]byte, error) {
	var out bytes.Buffer
	if err := write(&out, value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Equal reports whether two JSON-compatible values have the same canonical form.
func Equal(a, b any) bool {
	left, errLeft := JSON(a)
	right, errRight := JSON(b)
	return errLeft == nil && errRight == nil && bytes.Equal(left, right)
}

func write(out *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case string:
		writeString(out, v)
	case json.Number:
		return writeNumber(out, v)
	case int:
		out.WriteString(strconv.Itoa(v))
	case int64:
		out.WriteString(strconv.FormatInt(v, 10))
	case []any:
		out.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := write(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.Sort(keys) // byte order of UTF-8 is code point order
		out.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			writeString(out, key)
			out.WriteByte(':')
			if err := write(out, v[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		decoded, err := Decode(raw)
		if err != nil {
			return err
		}
		return write(out, decoded)
	}
	return nil
}

func writeNumber(out *bytes.Buffer, number json.Number) error {
	text := number.String()
	if !strings.ContainsAny(text, ".eE") {
		integer, ok := new(big.Int).SetString(text, 10)
		if !ok {
			return fmt.Errorf("invalid JSON integer %q", text)
		}
		out.WriteString(integer.String())
		return nil
	}
	float, err := number.Float64()
	if err != nil {
		return err
	}
	out.WriteString(floatRepr(float))
	return nil
}

// floatRepr prints the shortest round-trip form with the same switch to
// exponent notation as the original controller's runtime.
func floatRepr(value float64) string {
	mantissa, exponentText, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e")
	exponent, _ := strconv.Atoi(exponentText)
	if exponent < -4 || exponent >= 16 {
		sign := "+"
		if exponent < 0 {
			sign, exponent = "-", -exponent
		}
		return fmt.Sprintf("%se%s%02d", mantissa, sign, exponent)
	}
	text := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.Contains(text, ".") {
		text += ".0"
	}
	return text
}

func writeString(out *bytes.Buffer, text string) {
	out.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"':
			out.WriteString(`\"`)
		case r == '\\':
			out.WriteString(`\\`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\b':
			out.WriteString(`\b`)
		case r == '\f':
			out.WriteString(`\f`)
		case r < 0x20 || (r >= 0x7f && r < 0x10000):
			fmt.Fprintf(out, `\u%04x`, r)
		case r >= 0x10000:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(out, `\u%04x\u%04x`, high, low)
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
}

// Now truncates a clock reading to the microsecond precision PostgreSQL keeps.
func Now(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// Time formats an instant as the journal has always stored it:
// 2026-05-01T10:00:00+00:00, with microseconds only when they are non-zero.
func Time(t time.Time) string {
	t = Now(t)
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05-07:00")
	}
	return t.Format("2006-01-02T15:04:05.000000-07:00")
}

// ParseTime reads an ISO 8601 instant with an explicit offset, as stored in
// the journal or signed by an owner.
func ParseTime(text string) (time.Time, error) {
	if len(text) > 10 && text[10] == ' ' {
		text = text[:10] + "T" + text[11:]
	}
	// PostgreSQL prints whole-hour offsets without minutes.
	if n := len(text); n > 3 && (text[n-3] == '+' || text[n-3] == '-') {
		text += ":00"
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, err
	}
	return Now(parsed), nil
}

// PostgresTime formats an instant the way the v1 API has always returned
// timestamptz columns: PostgreSQL's UTC text form.
func PostgresTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.999999") + "+00"
}

var base64Text = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)

// Base64 decodes padded standard base64 and rejects any other character,
// including the line breaks a lenient decoder would skip.
func Base64(text string) ([]byte, bool) {
	if !base64Text.MatchString(text) {
		return nil, false
	}
	decoded, err := base64.StdEncoding.DecodeString(text)
	return decoded, err == nil
}

// SHA256 returns the lowercase hex SHA-256 of data.
func SHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
