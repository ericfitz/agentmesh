package messages

import "testing"

// TestRule_glossary_02_Line: the characters glossary-02 refuses, one by one,
// and the neighbors it allows.
func TestRule_glossary_02_Line(t *testing.T) {
	refused := []rune{0, 1, 9, 10, 13, 0x1f, 0x7f, 0x80, 0x85, 0x9f, 0x2028, 0x2029, 0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069, 0x200e, 0x200f, 0x061c}
	for _, r := range refused {
		if line("a" + string(r) + "b") {
			t.Errorf("U+%04X is allowed in a line", r)
		}
	}
	allowed := []rune{' ', '~', 0xa0, 0xa1, 0x200b, 0x200c, 0x200d, 0x2027, 0x202f, 0x2065, 0x206a, 0x061b, 0x061d, 0xfeff, '€', 0x1f469}
	for _, r := range allowed {
		if !line("a" + string(r) + "b") {
			t.Errorf("U+%04X is refused in a line", r)
		}
	}
	if !line("") {
		t.Error("the empty line is refused")
	}
	if line("a\xffb") {
		t.Error("invalid UTF-8 is a line")
	}
}

func TestPadded(t *testing.T) {
	for n, want := range map[int]int{1: 8, 8: 8, 9: 16, 16: 16, 17: 32, 200: 256, 500: 512} {
		in := make([]int64, n)
		for i := range in {
			in[i] = int64(i + 1)
		}
		got := padded(in)
		if len(got) != want {
			t.Errorf("padded(%d) has %d values, want %d", n, len(got), want)
		}
		for i, v := range got {
			if i < n && v != in[i] || i >= n && v != in[n-1] {
				t.Fatalf("padded(%d)[%d] = %d", n, i, v)
			}
		}
	}
}
