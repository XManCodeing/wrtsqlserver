package devtunnel

import "testing"

func TestValidServerSpec(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"*:17001", true},
		{"*:7000", true},
		{"8.8.8.8:17001", true},
		{"", false},
		{"*:6379", false},
		{"*:18080", false},
		{"*:017001", false},
		{"*:", false},
		{"*:0", false},
		{"*:65536", false},
		{"1.2.3.4", false},
	} {
		if got := validServerSpec(tc.in, false); got != tc.want {
			t.Fatalf("%q: got %v want %v", tc.in, got, tc.want)
		}
	}
}

func TestManualLANTargetPolicy(t *testing.T) {
	s := Status{Isolated: true, Targets: []string{"10.1.1.2:8080"}, TargetLAN: "192.168.10.0/24", ExcludeHosts: []string{"192.168.10.1", "192.168.10.10"}}
	for _, allowed := range []string{"192.168.10.57:11434", "192.168.10.254:65535", "192.168.10.2:1", "10.1.1.2:8080"} {
		if !s.PermitsTarget(allowed) {
			t.Errorf("rejected %s", allowed)
		}
	}
	for _, denied := range []string{"192.168.10.0:80", "192.168.10.255:80", "192.168.10.1:80", "192.168.10.10:80",
		"192.168.10.57:0", "192.168.10.57:65536", "192.168.10.57:080", "192.168.10.57:6379", "192.168.10.57:16379", "192.168.10.57:18080",
		"192.168.11.57:11434", "10.1.1.2:8081", "127.0.0.1:80", "[::1]:80", "model.local:80", "https://192.168.10.57:443", "8.8.8.8:80"} {
		if s.PermitsTarget(denied) {
			t.Errorf("accepted %s", denied)
		}
	}
	s.Isolated = false
	if s.PermitsTarget("192.168.10.57:11434") {
		t.Fatal("accepted unverified policy")
	}
	for _, prefix := range []string{"0.0.0.0/0", "192.168.10.1/24", "192.168.10.0/31", "10.0.0.0/8", "172.31.254.0/24", "8.8.8.0/24", "fd00::/64"} {
		if (policy{TargetLAN: prefix, ExcludeHosts: []string{"192.168.10.1"}}).validTargetScope() {
			t.Errorf("accepted invalid LAN %s", prefix)
		}
	}
}

func TestPermitsWildcardServer(t *testing.T) {
	t.Parallel()
	p := policy{Server: "*:17001", Targets: []string{"192.168.10.140:5173"}}
	if !p.permits("8.8.8.8:17001", "192.168.10.140:5173") {
		t.Fatal("wildcard should allow any public IPv4 on the approved port")
	}
	if p.permits("8.8.8.8:17002", "192.168.10.140:5173") {
		t.Fatal("wrong port must be denied")
	}
	if p.permits("8.8.8.8:17001", "192.168.10.141:5173") {
		t.Fatal("unapproved target must be denied")
	}
	pinned := policy{Server: "8.8.8.8:17001", Targets: []string{"192.168.10.140:5173"}}
	if pinned.permits("1.1.1.1:17001", "192.168.10.140:5173") {
		t.Fatal("pinned server must stay exact")
	}
}
