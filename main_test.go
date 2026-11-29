package main

import "testing"

func TestParsePrefixCommand(t *testing.T) {
	for _, tc := range []struct{ prefix, message, name, query string }{
		{"m!", "m!p Song title", "play", "Song title"},
		{".", ".play Song title", "play", "Song title"},
		{".", ".play residuals && .skip", "play && skip", "residuals"},
		{"m!", "m!p residuals   &&   m!skip", "play && skip", "residuals"},
		{".", ".play && .skip", "play && skip", ""},
		{".", ".play me && you", "play", "me && you"},
		{".", ".v 30", "volume", "30"},
		{".", ".q", "queue", ""},
		{"m!", "m!q", "queue", ""},
		{".", ".l Song title", "lyrics", "Song title"},
		{".", ".f 5", "fade", "5"},
		{"m!", "m!fade 10", "fade", "10"},
		{".", "m!play Song title", "", ""},
		{".", " !info ", "info", ""},
		{"!", "!play Song title", "play", "Song title"},
		{"!", "!info", "info", ""},
	} {
		name, query := parsePrefixCommand(tc.message, tc.prefix)
		if name != tc.name || query != tc.query {
			t.Errorf("parsePrefixCommand(%q, %q) = %q, %q", tc.message, tc.prefix, name, query)
		}
	}
}
