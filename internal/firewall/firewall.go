// Package firewall keeps job containers away from the LAN, the cloud
// metadata endpoint and the host, using Docker's DOCKER-USER iptables chain.
// It works only where Docker runs on this host's Linux kernel; with Docker
// Desktop, OrbStack or Colima the containers live in a VM these rules can't
// reach.
package firewall

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"
)

const comment = "ghsr egress"

// Blocked are the destinations jobs may not reach: link-local (including
// 169.254.169.254, the cloud metadata service), RFC 1918 private ranges and
// CGNAT (Tailscale and similar).
var Blocked = []string{"169.254.0.0/16", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10"}

// Runner runs a command (iptables) and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// IPTables applies the rules with iptables.
type IPTables struct {
	Run Runner
}

// New returns an IPTables that runs the real iptables.
func New() *IPTables { return &IPTables{Run: execRunner} }

// Rules returns the iptables rule specs (without -I/-C and chain) for a
// subnet, in insertion order: DROPs first, then the exceptions, since each
// is inserted at the top of the chain and so ends up above the DROPs.
func Rules(subnet string, allowDNS []string) [][]string {
	var rules [][]string
	for _, dst := range Blocked {
		rules = append(rules, []string{"DOCKER-USER", "-s", subnet, "-d", dst, "-j", "DROP"})
	}
	// Traffic within the runner's own network.
	rules = append(rules, []string{"DOCKER-USER", "-s", subnet, "-d", subnet, "-j", "RETURN"})
	for _, dns := range allowDNS {
		for _, proto := range []string{"udp", "tcp"} {
			rules = append(rules, []string{"DOCKER-USER", "-s", subnet, "-d", dns, "-p", proto, "--dport", "53", "-j", "RETURN"})
		}
	}
	// The host itself: sshd, databases, anything listening on its addresses.
	rules = append(rules, []string{"INPUT", "-s", subnet, "-m", "conntrack", "--ctstate", "NEW", "-j", "DROP"})
	for i := range rules {
		rules[i] = append(rules[i], "-m", "comment", "--comment", comment)
	}
	return rules
}

// Apply adds any missing rules for subnet. It is idempotent, and cheap
// enough to run before every job (Docker flushes DOCKER-USER on restart).
func (f *IPTables) Apply(ctx context.Context, subnet string, allowDNS []string) error {
	if _, _, err := net.ParseCIDR(subnet); err != nil || strings.Contains(subnet, ":") {
		return fmt.Errorf("not an IPv4 subnet: %q", subnet)
	}
	for _, d := range allowDNS {
		if ip := net.ParseIP(d); ip == nil || ip.To4() == nil {
			return fmt.Errorf("not an IPv4 address: %q", d)
		}
	}
	if out, err := f.Run(ctx, "iptables", "-w", "-n", "-L", "DOCKER-USER"); err != nil {
		return fmt.Errorf("no DOCKER-USER chain (is Docker running with iptables enabled, and is ghsr running as root?): %s", strings.TrimSpace(string(out)))
	}
	for _, r := range Rules(subnet, allowDNS) {
		if _, err := f.Run(ctx, "iptables", append([]string{"-w", "-C"}, r...)...); err == nil {
			continue
		}
		if out, err := f.Run(ctx, "iptables", append([]string{"-w", "-I"}, r...)...); err != nil {
			return fmt.Errorf("iptables -I %s: %s", strings.Join(r, " "), strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// Remove deletes the rules for subnet (used by `ghsr down`).
func (f *IPTables) Remove(ctx context.Context, subnet string, allowDNS []string) {
	for _, r := range Rules(subnet, allowDNS) {
		for {
			if _, err := f.Run(ctx, "iptables", append([]string{"-w", "-D"}, r...)...); err != nil {
				break
			}
		}
	}
}
