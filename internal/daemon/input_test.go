package daemon

import "testing"

func TestTypedTextHasNoControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"hello": "hello", " a\r\nb ": "a\nb", "a\x1b[201~\rb\x03": "a[201~b", "\x1b\r\n": "", "é ✓ 日本": "é ✓ 日本", "\u009b1m": "1m",
	} {
		if got := typed(in); got != want {
			t.Errorf("%q became %q, not %q", in, got, want)
		}
	}
}
