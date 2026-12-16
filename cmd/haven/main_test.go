package main

import "testing"

func TestRunExitCodes(t *testing.T) {
	cases := map[string]struct {
		args []string
		want int
	}{
		"no args":     {nil, 2},
		"version":     {[]string{"version"}, 0},
		"help":        {[]string{"help"}, 0},
		"not built":   {[]string{"deploy"}, 1},
		"unknown cmd": {[]string{"launch"}, 2},
	}
	for name, c := range cases {
		if got := run(c.args); got != c.want {
			t.Errorf("%s: run(%v) = %d, want %d", name, c.args, got, c.want)
		}
	}
}
