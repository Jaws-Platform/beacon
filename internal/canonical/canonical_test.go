package canonical

import (
	"testing"
	"time"
)

// The expected strings were produced by the v0.9.1 Python controller's
// encoders: json.dumps(sort_keys=True, separators=(",", ":")),
// datetime.isoformat and base64.b64decode(validate=True).
// u is a JSON escape of one UTF-16 code unit.
func u(hex string) string { return "\\u" + hex }

func TestJSONMatchesThePythonEncoding(t *testing.T) {
	// Latin, a line separator, a newline, a quote, a backslash, markup
	// characters, DEL, a control character and a character beyond the BMP.
	source := `{"b":[1,2.5,true,null,"` + "é" + u("2028") + `\n\"\\/<>&` + u("007f") + u("0001") + "😀" + `"],` +
		`"a":{"z":1e20,"y":-0.0,"x":1.0,"w":100000000000000000000,"v":1e-7,"u":123456789012345678},"":""}`
	want := `{"":"","a":{"u":123456789012345678,"v":1e-07,"w":100000000000000000000,"x":1.0,"y":-0.0,"z":1e+20},` +
		`"b":[1,2.5,true,null,"` + u("00e9") + u("2028") + `\n\"\\/<>&` + u("007f") + u("0001") + u("d83d") + u("de00") + `"]}`
	decoded, err := Decode([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := JSON(decoded)
	if err != nil || string(encoded) != want {
		t.Fatalf("canonical JSON = %s, %v\nwant            %s", encoded, err, want)
	}
	again, _ := Decode(encoded)
	if !Equal(decoded, again) || Equal(decoded, map[string]any{}) {
		t.Fatal("the canonical form does not round-trip")
	}
	// Go values encode like the JSON they stand for.
	typed, err := JSON(map[string]any{"n": int64(3), "s": []string{"x"}, "f": false, "z": nil, "m": map[string]string{"k": "v"}})
	if err != nil || string(typed) != `{"f":false,"m":{"k":"v"},"n":3,"s":["x"],"z":null}` {
		t.Fatalf("typed values = %s, %v", typed, err)
	}
	for _, malformed := range []string{"", "{", `{"a":1} {}`, `{"a":1}x`, "nul"} {
		if _, err := Decode([]byte(malformed)); err == nil {
			t.Errorf("%q was decoded", malformed)
		}
	}
}

func TestTimesMatchTheJournalAndTheAPI(t *testing.T) {
	whole := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	for instant, want := range map[time.Time][2]string{
		whole:                              {"2026-05-01T09:00:00+00:00", "2026-05-01 09:00:00+00"},
		whole.Add(123400 * 1000):           {"2026-05-01T09:00:00.123400+00:00", "2026-05-01 09:00:00.1234+00"},
		whole.Add(5 * 1000):                {"2026-05-01T09:00:00.000005+00:00", "2026-05-01 09:00:00.000005+00"},
		whole.Add(5*1000 + 999):            {"2026-05-01T09:00:00.000005+00:00", "2026-05-01 09:00:00.000005+00"},
		whole.In(time.FixedZone("", 7200)): {"2026-05-01T09:00:00+00:00", "2026-05-01 09:00:00+00"},
	} {
		if got := Time(instant); got != want[0] {
			t.Errorf("Time(%s) = %s, want %s", instant, got, want[0])
		}
		if got := PostgresTime(Now(instant)); got != want[1] {
			t.Errorf("PostgresTime(%s) = %s, want %s", instant, got, want[1])
		}
	}
	for text, want := range map[string]time.Time{
		"2026-05-01T09:00:00+00:00": whole, "2026-05-01T09:00:00.123400+00:00": whole.Add(123400 * 1000),
		"2026-05-01T11:00:00+02:00": whole, "2026-05-01T09:00:00Z": whole, "2026-05-01 09:00:00+00": whole,
		"2026-05-01 09:00:00.1234+00": whole.Add(123400 * 1000),
	} {
		if got, err := ParseTime(text); err != nil || !got.Equal(want) {
			t.Errorf("ParseTime(%s) = %s, %v", text, got, err)
		}
	}
	for _, text := range []string{"", "2026-05-01", "2026-05-01T09:00:00", "yesterday"} {
		if _, err := ParseTime(text); err == nil {
			t.Errorf("ParseTime(%q) was accepted", text)
		}
	}
}

func TestBase64IsStrict(t *testing.T) {
	for text, want := range map[string]string{"YQ==": "a", "/+8=": "\xff\xef", "": ""} {
		if decoded, ok := Base64(text); !ok || string(decoded) != want {
			t.Errorf("Base64(%q) = %q, %v", text, decoded, ok)
		}
	}
	for _, text := range []string{"YQ", "YQ= =", "YQ==\n", "-_8=", "YQ==YQ=="} {
		if _, ok := Base64(text); ok {
			t.Errorf("Base64(%q) was accepted", text)
		}
	}
	if SHA256([]byte("abc")) != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal("SHA256 changed")
	}
}
