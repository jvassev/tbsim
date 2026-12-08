package size

import "testing"

func TestParse(t *testing.T) {
	cases := map[string]int64{
		"512":  512,
		"4MiB": 4 << 20,
		"100T": 100 << 40,
		"1K":   1 << 10,
		" 2G ": 2 << 30,
		"0":    0,
		// The largest that still fits.
		"8388607T": 8388607 << 40,
	}
	for text, want := range cases {
		got, err := Parse(text)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if got != want {
			t.Fatalf("%q is %d, want %d", text, got, want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for _, text := range []string{
		"",
		"lots",
		"-1",
		"4MB",
		"1.5G",
		// Over what an int64 holds, which used to wrap round to a size that
		// looked fine.
		"9999999T",
		"9223372036854775807K",
	} {
		if _, err := Parse(text); err == nil {
			t.Fatalf("%q was accepted", text)
		}
	}
}
