// Package firewall keeps job containers away from the LAN, the host, cloud
// metadata and IPv6, by applying rules inside each job's own network
// namespace rather than on the host.
//
// For every job ghsr starts a "holder" container that owns a fresh network
// namespace on the pool's network (no capabilities, IPv6 disabled). A
// one-shot helper joins that namespace with only CAP_NET_ADMIN and loads
// the rules with iptables-restore; then the job container joins the same
// namespace with every capability dropped, so it can't change them. This
// works the same with Docker Engine on Linux, Docker Desktop, OrbStack,
// Colima and rootless Docker, and needs no root on the host.
package firewall

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// Blocked are the IPv4 destinations jobs may not reach.
var Blocked = []string{
	"0.0.0.0/8",      // "this network"; OrbStack's host alias lives here
	"10.0.0.0/8",     // RFC 1918
	"100.64.0.0/10",  // CGNAT: Tailscale and similar
	"169.254.0.0/16", // link-local, including 169.254.169.254 (cloud metadata)
	"172.16.0.0/12",  // RFC 1918, and Docker's own bridge networks
	"192.0.0.0/24",   // IETF protocol assignments
	"192.168.0.0/16", // RFC 1918; Docker Desktop's host.docker.internal
	"198.18.0.0/15",  // benchmarking; used by some VPNs and VM networks
	"224.0.0.0/4",    // multicast
	"240.0.0.0/4",    // reserved, broadcast
}

// Docker is what the firewall needs from Docker.
type Docker interface {
	StartHolder(ctx context.Context, name, image, network string, labels map[string]string) error
	Exec(ctx context.Context, name string, args ...string) (string, error)
	NetAdmin(ctx context.Context, image, netContainer string, stdin []byte, command string, args ...string) (string, error)
	RemoveForce(ctx context.Context, name string)
}

// Policy is what jobs may reach.
type Policy struct {
	AllowDNS []string // LAN resolvers allowed on port 53
	Block    []string // extra IPv4 CIDRs to block
}

// Netns applies a Policy inside each job's network namespace.
type Netns struct {
	Docker Docker
	Policy Policy
}

// Secure starts the holder for one job, applies the rules in its namespace
// and returns the --network value the job must use. cleanup removes the
// holder; call it after the job container is gone. On any error nothing is
// left running and the job must not start.
func (f *Netns) Secure(ctx context.Context, holder, image, network, gateway string, labels map[string]string) (jobNetwork string, cleanup func(), err error) {
	f.Docker.RemoveForce(ctx, holder)
	if err := f.Docker.StartHolder(ctx, holder, image, network, labels); err != nil {
		return "", nil, fmt.Errorf("starting the network holder: %w", err)
	}
	remove := func() { f.Docker.RemoveForce(context.Background(), holder) }
	defer func() {
		if err != nil {
			remove()
		}
	}()
	resolv, err := f.Docker.Exec(ctx, holder, "cat", "/etc/resolv.conf")
	if err != nil {
		return "", nil, fmt.Errorf("reading the job's resolv.conf: %w", err)
	}
	dns := append(append([]string{}, f.Policy.AllowDNS...), ExtServers(resolv)...)
	block := append(append([]string{}, f.Policy.Block...), gatewayCIDR(gateway)...)
	v4, v6 := Rules(dns, block)
	if out, err := f.Docker.NetAdmin(ctx, image, holder, v4, "iptables-restore"); err != nil {
		return "", nil, fmt.Errorf("applying IPv4 rules: %w %s", err, out)
	}
	if _, err := f.Docker.NetAdmin(ctx, image, holder, v6, "ip6tables-restore"); err != nil {
		// Without IPv6 support in the kernel there is nothing to filter;
		// anything else must have IPv6 disabled by the holder's sysctl.
		if v, cerr := f.Docker.Exec(ctx, holder, "cat", "/proc/sys/net/ipv6/conf/all/disable_ipv6"); cerr == nil && strings.TrimSpace(v) != "1" {
			return "", nil, fmt.Errorf("applying IPv6 rules: %w", err)
		}
	}
	return "container:" + holder, remove, nil
}

// Rules returns iptables-restore input for IPv4 and IPv6. IPv4: loopback
// and the DNS servers on port 53 are allowed, the blocked ranges rejected,
// everything else (the internet) allowed. IPv6: nothing but loopback.
func Rules(allowDNS, extraBlock []string) (v4, v6 []byte) {
	var b strings.Builder
	b.WriteString("*filter\n:INPUT ACCEPT [0:0]\n:FORWARD DROP [0:0]\n:OUTPUT ACCEPT [0:0]\n")
	b.WriteString("-A OUTPUT -o lo -j ACCEPT\n")
	seen := map[string]bool{}
	for _, d := range allowDNS {
		a, err := netip.ParseAddr(d)
		if err != nil || !a.Is4() || seen[d] {
			continue
		}
		seen[d] = true
		for _, proto := range []string{"udp", "tcp"} {
			fmt.Fprintf(&b, "-A OUTPUT -d %s/32 -p %s --dport 53 -j ACCEPT\n", a, proto)
		}
	}
	for _, c := range append(append([]string{}, Blocked...), extraBlock...) {
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() {
			continue
		}
		fmt.Fprintf(&b, "-A OUTPUT -d %s -j REJECT --reject-with icmp-net-unreachable\n", p.Masked())
	}
	b.WriteString("COMMIT\n")
	v6 = []byte("*filter\n:INPUT DROP [0:0]\n:FORWARD DROP [0:0]\n:OUTPUT DROP [0:0]\n-A INPUT -i lo -j ACCEPT\n-A OUTPUT -o lo -j ACCEPT\nCOMMIT\n")
	return []byte(b.String()), v6
}

var extServersRE = regexp.MustCompile(`(?m)^#\s*ExtServers:\s*\[([^\]]*)\]`)

// ExtServers returns the upstream DNS servers Docker's embedded resolver
// queries from inside the container's namespace, as listed in the
// container's resolv.conf. Servers written host(...) are queried from the
// host's namespace and need no rule.
func ExtServers(resolvConf string) []string {
	m := extServersRE.FindStringSubmatch(resolvConf)
	if m == nil {
		// No embedded resolver: the nameserver lines are used directly.
		var out []string
		for _, line := range strings.Split(resolvConf, "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" {
				if a, err := netip.ParseAddr(f[1]); err == nil && a.Is4() && !a.IsLoopback() {
					out = append(out, a.String())
				}
			}
		}
		return out
	}
	var out []string
	for _, s := range strings.Fields(m[1]) {
		if strings.HasPrefix(s, "host(") {
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
			out = append(out, a.String())
		} else if ap, err := netip.ParseAddrPort(s); err == nil && ap.Addr().Is4() {
			out = append(out, ap.Addr().String())
		}
	}
	return out
}

func gatewayCIDR(gw string) []string {
	if a, err := netip.ParseAddr(gw); err == nil && a.Is4() {
		return []string{a.String() + "/32"}
	}
	return nil
}
