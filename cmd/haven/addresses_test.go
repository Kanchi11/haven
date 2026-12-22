package main

import "testing"

func TestAddresses(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		env           map[string]string
		server, login string
	}{
		{nil, "http://127.0.0.1:8090", "http://login.localhost:8080"},
		{map[string]string{"HAVEN_DOMAIN": "16-58-235-58.sslip.io"}, "https://api.16-58-235-58.sslip.io", "https://login.16-58-235-58.sslip.io"},
		{map[string]string{"HAVEN_DOMAIN": " https://example.com/ "}, "https://api.example.com", "https://login.example.com"},
		{map[string]string{"HAVEN_DOMAIN": "example.com", "HAVEN_SERVER": "http://127.0.0.1:9"}, "http://127.0.0.1:9", "https://login.example.com"},
	}
	for _, tc := range cases {
		s, l := addresses(env(tc.env))
		if s != tc.server || l != tc.login {
			t.Errorf("%v: %s %s, want %s %s", tc.env, s, l, tc.server, tc.login)
		}
	}
}
