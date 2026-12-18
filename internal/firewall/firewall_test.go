package firewall

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeIPTables records rules and answers -C from them.
type fakeIPTables struct {
	rules []string
	calls []string
}

func (f *fakeIPTables) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[0] != "-w" {
		return nil, errors.New("missing -w")
	}
	op, rule := args[1], strings.Join(args[2:], " ")
	switch op {
	case "-n":
		return nil, nil
	case "-C":
		for _, r := range f.rules {
			if r == rule {
				return nil, nil
			}
		}
		return []byte("no such rule"), errors.New("exit 1")
	case "-I":
		f.rules = append([]string{rule}, f.rules...)
		return nil, nil
	case "-D":
		for i, r := range f.rules {
			if r == rule {
				f.rules = append(f.rules[:i], f.rules[i+1:]...)
				return nil, nil
			}
		}
		return nil, errors.New("exit 1")
	}
	return nil, errors.New("unexpected " + op)
}

func TestApplyIsIdempotentAndOrdered(t *testing.T) {
	f := &fakeIPTables{}
	fw := &IPTables{Run: f.run}
	ctx := context.Background()
	if err := fw.Apply(ctx, "172.18.0.0/16", []string{"192.168.1.1"}); err != nil {
		t.Fatal(err)
	}
	n := len(f.rules)
	if n != len(Blocked)+1+2+1 {
		t.Fatalf("%d rules: %v", n, f.rules)
	}
	if err := fw.Apply(ctx, "172.18.0.0/16", []string{"192.168.1.1"}); err != nil {
		t.Fatal(err)
	}
	if len(f.rules) != n {
		t.Fatalf("second Apply added rules: %d -> %d", n, len(f.rules))
	}
	// The DNS exception must sit above the DROP for 192.168/16 in DOCKER-USER.
	dnsAt, dropAt := -1, -1
	for i, r := range f.rules {
		if strings.Contains(r, "-d 192.168.1.1 -p udp") {
			dnsAt = i
		}
		if strings.Contains(r, "-d 192.168.0.0/16 -j DROP") {
			dropAt = i
		}
	}
	if dnsAt < 0 || dropAt < 0 || dnsAt > dropAt {
		t.Errorf("DNS exception at %d, LAN drop at %d: %v", dnsAt, dropAt, f.rules)
	}
	fw.Remove(ctx, "172.18.0.0/16", []string{"192.168.1.1"})
	if len(f.rules) != 0 {
		t.Errorf("Remove left %v", f.rules)
	}
}

func TestApplyRejectsBadInput(t *testing.T) {
	fw := &IPTables{Run: (&fakeIPTables{}).run}
	for _, tc := range []struct {
		subnet string
		dns    []string
	}{{"nope", nil}, {"fd00::/64", nil}, {"172.18.0.0/16", []string{"dns.local"}}} {
		if err := fw.Apply(context.Background(), tc.subnet, tc.dns); err == nil {
			t.Errorf("Apply(%q, %v) succeeded", tc.subnet, tc.dns)
		}
	}
}
