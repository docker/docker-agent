package ansiline

import "testing"

func TestPlainFrame(t *testing.T) {
	t.Parallel()

	const input = "\x1b[1;31mhi\x1b[0m \t\n  hello world \n"
	const want = "hi\n  hello world\n"
	if got := PlainFrame(input); got != want {
		t.Errorf("PlainFrame = %q, want %q", got, want)
	}
}
