package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// The flag package quotes a refused value, whatever l2Flag.Set returns.
func TestAttack3RefusedL2FlagLeaksKey(t *testing.T) {
	for name, args := range map[string][]string{
		"no chain id": {"-l2", "https://rpc.example/v2/SECRETKEY"},
		"given twice": {"-l2", "10=https://a.example/x", "-l2", "10=https://rpc.example/v2/SECRETKEY"},
	} {
		var out, errs bytes.Buffer
		err := run(context.Background(), append([]string{"check"}, args...), strings.NewReader(""), &out, &errs)
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		if all := err.Error() + errs.String() + out.String(); strings.Contains(all, "SECRETKEY") {
			t.Errorf("%s: the key is printed: %s", name, strings.SplitN(all, "\n", 2)[0])
		}
	}
}
