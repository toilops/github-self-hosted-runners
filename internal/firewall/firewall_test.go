package firewall

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRulesOrderAndContent(t *testing.T) {
	v4, v6 := Rules([]string{"192.168.1.1", "192.168.1.1", "bogus", "fd00::1"}, []string{"203.0.113.0/24", "172.20.0.1/32"})
	s := string(v4)
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if lines[0] != "*filter" || lines[len(lines)-1] != "COMMIT" {
		t.Fatalf("not iptables-restore input:\n%s", s)
	}
	idx := func(sub string) int {
		return slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, sub) })
	}
	lo, dns, lan := idx("-o lo -j ACCEPT"), idx("-d 192.168.1.1/32 -p udp --dport 53 -j ACCEPT"), idx("-d 192.168.0.0/16 -j REJECT")
	if lo < 0 || dns < 0 || lan < 0 || !(lo < dns && dns < lan) {
		t.Errorf("want loopback, then DNS, then the LAN block:\n%s", s)
	}
	if strings.Count(s, "192.168.1.1/32 -p udp") != 1 || strings.Contains(s, "bogus") || strings.Contains(s, "fd00") {
		t.Errorf("DNS list not cleaned:\n%s", s)
	}
	for _, want := range []string{"169.254.0.0/16", "10.0.0.0/8", "100.64.0.0/10", "172.16.0.0/12", "198.18.0.0/15", "203.0.113.0/24", "172.20.0.1/32"} {
		if !strings.Contains(s, "-d "+want+" -j REJECT") {
			t.Errorf("%s not blocked", want)
		}
	}
	if !strings.Contains(string(v6), ":OUTPUT DROP") || !strings.Contains(string(v6), "-A OUTPUT -o lo -j ACCEPT") {
		t.Errorf("IPv6 not closed:\n%s", v6)
	}
}

func TestExtServers(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []string
	}{
		"embedded, LAN upstream": {"nameserver 127.0.0.11\noptions ndots:0\n\n# Based on host file: '/etc/resolv.conf' (internal resolver)\n# ExtServers: [192.168.1.1 8.8.8.8]\n", []string{"192.168.1.1", "8.8.8.8"}},
		"host namespace":         {"nameserver 127.0.0.11\n# ExtServers: [host(127.0.0.53)]\n", nil},
		"desktop":                {"nameserver 127.0.0.11\n# ExtServers: [host(192.168.65.7)]\n", nil},
		"no embedded resolver":   {"nameserver 10.0.0.2\nnameserver 127.0.0.1\n", []string{"10.0.0.2"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ExtServers(tc.in); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

type fakeDocker struct {
	holders, removed []string
	netAdmin         []string
	failV4, failV6   bool
	ipv6Disabled     string
}

func (f *fakeDocker) StartHolder(_ context.Context, name, _, _ string, _ map[string]string) error {
	f.holders = append(f.holders, name)
	return nil
}
func (f *fakeDocker) Exec(_ context.Context, _ string, args ...string) (string, error) {
	if strings.Contains(strings.Join(args, " "), "disable_ipv6") {
		return f.ipv6Disabled, nil
	}
	return "nameserver 127.0.0.11\n# ExtServers: [192.168.1.53]\n", nil
}
func (f *fakeDocker) NetAdmin(_ context.Context, _, _ string, stdin []byte, cmd string, _ ...string) (string, error) {
	f.netAdmin = append(f.netAdmin, cmd+":"+string(stdin))
	if (cmd == "iptables-restore" && f.failV4) || (cmd == "ip6tables-restore" && f.failV6) {
		return "", errors.New("nope")
	}
	return "", nil
}
func (f *fakeDocker) RemoveForce(_ context.Context, name string) { f.removed = append(f.removed, name) }

func TestSecure(t *testing.T) {
	d := &fakeDocker{}
	fw := &Netns{Docker: d}
	net, cleanup, err := fw.Secure(context.Background(), "h", "img", "ghsr-ui", "172.20.0.1", nil)
	if err != nil || net != "container:h" {
		t.Fatalf("%q %v", net, err)
	}
	if !strings.Contains(d.netAdmin[0], "-d 192.168.1.53/32 -p udp --dport 53 -j ACCEPT") || !strings.Contains(d.netAdmin[0], "-d 172.20.0.1/32 -j REJECT") {
		t.Errorf("upstream DNS or gateway missing:\n%s", d.netAdmin[0])
	}
	cleanup()
	if d.removed[len(d.removed)-1] != "h" {
		t.Errorf("holder not removed: %v", d.removed)
	}
}

func TestSecureFailsClosed(t *testing.T) {
	d := &fakeDocker{failV4: true}
	if _, _, err := (&Netns{Docker: d}).Secure(context.Background(), "h", "img", "n", "", nil); err == nil {
		t.Fatal("IPv4 failure ignored")
	}
	if n := len(d.removed); n < 2 || d.removed[n-1] != "h" {
		t.Errorf("holder left running: %v", d.removed)
	}
	// IPv6 rules may fail only if IPv6 is disabled in the namespace.
	d = &fakeDocker{failV6: true, ipv6Disabled: "1"}
	if _, _, err := (&Netns{Docker: d}).Secure(context.Background(), "h", "img", "n", "", nil); err != nil {
		t.Errorf("IPv6 disabled, rules optional: %v", err)
	}
	d = &fakeDocker{failV6: true, ipv6Disabled: "0"}
	if _, _, err := (&Netns{Docker: d}).Secure(context.Background(), "h", "img", "n", "", nil); err == nil {
		t.Error("IPv6 enabled and unfiltered, but accepted")
	}
}
