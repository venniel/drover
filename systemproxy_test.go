package main

import "testing"

func TestProxyServerString(t *testing.T) {
	cases := []struct {
		host  string
		port  int
		socks bool
		want  string
	}{
		{"127.0.0.1", 2080, false, "http=127.0.0.1:2080;https=127.0.0.1:2080"},
		{" 127.0.0.1 ", 1080, true, "socks=127.0.0.1:1080"},
		{"localhost", 7890, false, "http=localhost:7890;https=localhost:7890"},
		{"::1", 2080, false, "http=[::1]:2080;https=[::1]:2080"},
		{"[::1]", 2080, false, "http=[::1]:2080;https=[::1]:2080"},
		{"::1", 1080, true, "socks=[::1]:1080"},
	}
	for _, c := range cases {
		if got := proxyServerString(c.host, c.port, c.socks); got != c.want {
			t.Errorf("proxyServerString(%q, %d, %v) = %q, want %q",
				c.host, c.port, c.socks, got, c.want)
		}
	}
}
