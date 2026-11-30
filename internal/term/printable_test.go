package term

import "testing"

func TestPrintable(t *testing.T) {
	if got := Printable("a\x1b[2Jb\nc\u202ed \u009b\x7fé"); got != "a?[2Jb?c?d ??é" {
		t.Errorf("got %q", got)
	}
}
