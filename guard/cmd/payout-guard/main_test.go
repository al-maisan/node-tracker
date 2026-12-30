package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunRefusesBadInput(t *testing.T) {
	root := "0x" + strings.Repeat("11", 32)
	for name, args := range map[string][]string{
		"no command":      nil,
		"unknown command": {"pay"},
		"no checkpoint":   {"check", "-exec", "http://x", "-beacon", "http://x"},
		"no endpoints":    {"check", "-checkpoint", root},
		"bad URL":         {"check", "-exec", "ftp://x", "-beacon", "http://x", "-checkpoint", root},
		"too frequent":    {"watch", "-exec", "http://x", "-beacon", "http://x", "-checkpoint", root, "-every", "1s"},
		"stray argument":  {"check", "-exec", "http://x", "-beacon", "http://x", "-checkpoint", root, "x"},
	} {
		var out, errs bytes.Buffer
		if err := run(context.Background(), args, strings.NewReader(""), &out, &errs); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every line gets an answer, even without any reachable source.
func TestBadLinesAreAnswered(t *testing.T) {
	var out, errs bytes.Buffer
	args := []string{"check", "-exec", "http://127.0.0.1:1", "-beacon", "http://127.0.0.1:1", "-checkpoint", "0x" + strings.Repeat("11", 32)}
	if err := run(context.Background(), args, strings.NewReader("{\"id\":\"a\",\"to\":null}\n\nnot json\n"), &out, &errs); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), `"CANNOT_TELL"`); n != 2 || !strings.Contains(out.String(), `"id":"a"`) {
		t.Errorf("got %s", out.String())
	}
}
