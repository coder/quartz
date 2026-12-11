package quartz

import "testing"

// A test package and the package it tests must map to the same path, so a deadline read in foo_test
// on a Mock created in foo does not warn.
func TestFuncPackage(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"example.com/x/foo.F":       "example.com/x/foo",
		"example.com/x/foo_test.G":  "example.com/x/foo",
		"example.com/x/foo.(*T).M":  "example.com/x/foo",
		"example.com/x/foo.F.func1": "example.com/x/foo",
		"example.com/x/foo.F[...]":  "example.com/x/foo",
		"example.com/x/a%2ev2.F":    "example.com/x/a%2ev2",
		"context.WithDeadlineCause": "context",
		"example.com/x/foo":         "",
		"main":                      "",
	}
	for fn, want := range tests {
		if got := funcPackage(fn); got != want {
			t.Errorf("funcPackage(%q) = %q, want %q", fn, got, want)
		}
	}
}
