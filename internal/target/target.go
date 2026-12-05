// Package target validates Looking Glass targets. It is used twice: on the
// hub (before a request ever reaches an agent) and again on the agent (after
// DNS resolution, so a hostname that resolves to 10.0.0.1 is still refused).
//
// Accepted input: a literal IPv4/IPv6 address, a domain name per RFC 1123
// (LDH labels), or — for the BGP tool only — an ASN like "AS13335".
// Nothing else: no spaces, no leading dashes, no shell metacharacters.
// Arguments are additionally always passed to exec.Command as an argv
// array, never through a shell.
package target

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Kind of a validated target.
type Kind int

const (
	KindIP Kind = iota + 1
	KindDomain
	KindASN
)

// Target is a normalized, validated target.
type Target struct {
	Raw  string
	Kind Kind
	Addr netip.Addr // for KindIP
	ASN  uint32     // for KindASN
}

var (
	ErrEmpty    = errors.New("пустая цель")
	ErrInvalid  = errors.New("цель должна быть IPv4/IPv6-адресом или доменным именем")
	ErrPrivate  = errors.New("приватные и служебные сети запрещены")
	ErrResolve  = errors.New("не удалось разрезолвить имя")
	ErrNoFamily = errors.New("у имени нет адреса нужного семейства")
)

// Parse validates s. allowASN enables "AS123" syntax (BGP tool).
func Parse(s string, allowASN bool) (Target, error) {
	s = strings.Trim(s, " ") // only spaces: tabs/newlines are rejected below
	if s == "" {
		return Target{}, ErrEmpty
	}
	if len(s) > 253 {
		return Target{}, ErrInvalid
	}
	// Fast reject of anything outside the union of the allowed alphabets.
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '-' || r == ':'
		if !ok {
			return Target{}, ErrInvalid
		}
	}
	if s[0] == '-' {
		return Target{}, ErrInvalid
	}
	if allowASN {
		u := strings.ToUpper(s)
		if strings.HasPrefix(u, "AS") && len(u) > 2 {
			n, err := strconv.ParseUint(u[2:], 10, 32)
			if err == nil && n > 0 {
				return Target{Raw: "AS" + strconv.FormatUint(n, 10), Kind: KindASN, ASN: uint32(n)}, nil
			}
		}
	}
	if a, err := netip.ParseAddr(s); err == nil {
		if a.Zone() != "" { // fe80::1%eth0 — never valid for us
			return Target{}, ErrInvalid
		}
		a = a.Unmap()
		return Target{Raw: a.String(), Kind: KindIP, Addr: a}, nil
	}
	if !IsDomain(s) {
		return Target{}, ErrInvalid
	}
	return Target{Raw: strings.ToLower(strings.TrimSuffix(s, ".")), Kind: KindDomain}, nil
}

// IsDomain reports whether s is a syntactically valid host name: at least two
// labels, each 1..63 chars of [a-z0-9-], not starting/ending with '-', and a
// TLD that is not purely numeric (so "1.2.3.999" is not a "domain").
func IsDomain(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	tld := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(tld); i++ {
		if tld[i] < '0' || tld[i] > '9' {
			allDigits = false
		}
	}
	return !allDigits
}

var blocked = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",       // "this" network
		"10.0.0.0/8",      // RFC1918
		"100.64.0.0/10",   // CGNAT, RFC6598
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local
		"172.16.0.0/12",   // RFC1918
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1
		"192.88.99.0/24",  // 6to4 relay anycast (deprecated)
		"192.168.0.0/16",  // RFC1918
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved + broadcast
		"::/128",          // unspecified
		"::1/128",         // loopback
		"::ffff:0:0/96",   // v4-mapped (we unmap first, belt and braces)
		"64:ff9b:1::/48",  // local-use NAT64
		"100::/64",        // discard-only
		"2001:db8::/32",   // documentation
		"2001::/23",       // IETF protocol assignments (Teredo, ORCHID…)
		"fc00::/7",        // unique local
		"fe80::/10",       // link-local
		"fec0::/10",       // site-local (deprecated)
		"ff00::/8",        // multicast
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// IsPublic reports whether a is a globally routable unicast address that we
// are willing to ping / trace.
func IsPublic(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap()
	for _, p := range blocked {
		if p.Contains(a) {
			return false
		}
	}
	return a.IsGlobalUnicast()
}

// Resolver is the subset of net.Resolver we need (mockable in tests).
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Resolve turns a validated target into a single public IP of the wanted
// family (0 = prefer IPv4, 4, 6). Every candidate must be public — if a name
// resolves to *any* private address we refuse it rather than silently pick
// another one, which keeps DNS-rebinding style tricks boring.
func Resolve(ctx context.Context, r Resolver, t Target, family int) (netip.Addr, error) {
	switch t.Kind {
	case KindIP:
		if family == 4 && !t.Addr.Is4() || family == 6 && !t.Addr.Is6() {
			return netip.Addr{}, fmt.Errorf("адрес %s не IPv%d", t.Addr, family)
		}
		if !IsPublic(t.Addr) {
			return netip.Addr{}, ErrPrivate
		}
		return t.Addr, nil
	case KindDomain:
		if r == nil {
			r = net.DefaultResolver
		}
		network := "ip"
		if family == 4 {
			network = "ip4"
		} else if family == 6 {
			network = "ip6"
		}
		addrs, err := r.LookupNetIP(ctx, network, t.Raw)
		if err != nil || len(addrs) == 0 {
			if family != 0 {
				return netip.Addr{}, ErrNoFamily
			}
			return netip.Addr{}, ErrResolve
		}
		var pick netip.Addr
		for _, a := range addrs {
			a = a.Unmap()
			if !IsPublic(a) {
				return netip.Addr{}, ErrPrivate
			}
			if !pick.IsValid() || (family == 0 && a.Is4() && !pick.Is4()) {
				pick = a
			}
		}
		return pick, nil
	}
	return netip.Addr{}, ErrInvalid
}
