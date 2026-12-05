package target

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestParseValid(t *testing.T) {
	cases := map[string]Kind{
		"1.1.1.1":                KindIP,
		"8.8.8.8":                KindIP,
		"2606:4700:4700::1111":   KindIP,
		"::ffff:1.1.1.1":         KindIP,
		"example.com":            KindDomain,
		"Example.COM.":           KindDomain,
		"xn--d1acpjx3f.xn--p1ai": KindDomain,
		"a-b.c-d.museum":         KindDomain,
		" one.one.one.one ":      KindDomain,
	}
	for in, want := range cases {
		got, err := Parse(in, false)
		if err != nil || got.Kind != want {
			t.Errorf("Parse(%q) = %+v, %v; want kind %v", in, got, err, want)
		}
	}
	if got, _ := Parse("::ffff:1.1.1.1", false); got.Raw != "1.1.1.1" {
		t.Errorf("v4-mapped not unmapped: %q", got.Raw)
	}
}

func TestParseInvalid(t *testing.T) {
	bad := []string{
		"", " ", "-c 100 1.1.1.1", "-f", "--help", "1.1.1.1; rm -rf /", "a.com && id",
		"$(id).com", "`id`.com", "a.com|cat", "a com", "localhost", "foo", "1.2.3.999",
		"-example.com", "example-.com", "ex_ample.com", "a..com", ".com", "fe80::1%eth0",
		"http://a.com", "a.com/x", "1.1.1.1\n", "a.com\x00", "AS13335", "пример.рф",
		string(make([]byte, 300)),
	}
	for _, in := range bad {
		if got, err := Parse(in, false); err == nil {
			t.Errorf("Parse(%q) accepted: %+v", in, got)
		}
	}
}

func TestParseASN(t *testing.T) {
	got, err := Parse("as13335", true)
	if err != nil || got.Kind != KindASN || got.ASN != 13335 || got.Raw != "AS13335" {
		t.Fatalf("got %+v %v", got, err)
	}
	for _, s := range []string{"AS0", "AS", "AS99999999999", "AS-1"} {
		if g, err := Parse(s, true); err == nil && g.Kind == KindASN {
			t.Errorf("%q accepted as ASN", s)
		}
	}
}

func TestIsPublic(t *testing.T) {
	pub := []string{"1.1.1.1", "8.8.8.8", "81.90.20.19", "2606:4700:4700::1111", "2a00:1450:4001::1"}
	priv := []string{
		"10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", "127.0.0.1", "127.8.8.8",
		"169.254.169.254", "100.64.0.1", "0.0.0.0", "255.255.255.255", "224.0.0.1",
		"192.0.2.1", "198.18.0.1", "::1", "::", "fe80::1", "fc00::1", "fd12:3456::1",
		"ff02::1", "2001:db8::1", "::ffff:10.0.0.1", "::ffff:127.0.0.1",
	}
	for _, s := range pub {
		if !IsPublic(netip.MustParseAddr(s)) {
			t.Errorf("%s should be public", s)
		}
	}
	for _, s := range priv {
		if IsPublic(netip.MustParseAddr(s)) {
			t.Errorf("%s should be blocked", s)
		}
	}
}

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, a := range f[host] {
		if network == "ip4" && !a.Is4() || network == "ip6" && !a.Is6() {
			continue
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil, errors.New("nxdomain")
	}
	return out, nil
}

func TestResolve(t *testing.T) {
	r := fakeResolver{
		"good.example":   {netip.MustParseAddr("2606:4700::1"), netip.MustParseAddr("1.1.1.1")},
		"rebind.example": {netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("10.0.0.1")},
		"v4only.example": {netip.MustParseAddr("8.8.8.8")},
	}
	ctx := context.Background()
	mustT := func(s string) Target {
		tg, err := Parse(s, false)
		if err != nil {
			t.Fatal(err)
		}
		return tg
	}

	if a, err := Resolve(ctx, r, mustT("good.example"), 0); err != nil || a.String() != "1.1.1.1" {
		t.Errorf("auto prefers v4: %v %v", a, err)
	}
	if a, err := Resolve(ctx, r, mustT("good.example"), 6); err != nil || !a.Is6() {
		t.Errorf("v6: %v %v", a, err)
	}
	if _, err := Resolve(ctx, r, mustT("rebind.example"), 0); !errors.Is(err, ErrPrivate) {
		t.Errorf("rebind must be refused, got %v", err)
	}
	if _, err := Resolve(ctx, r, mustT("v4only.example"), 6); !errors.Is(err, ErrNoFamily) {
		t.Errorf("want ErrNoFamily, got %v", err)
	}
	if _, err := Resolve(ctx, r, mustT("missing.example"), 0); !errors.Is(err, ErrResolve) {
		t.Errorf("want ErrResolve, got %v", err)
	}
	if _, err := Resolve(ctx, r, mustT("192.168.0.1"), 0); !errors.Is(err, ErrPrivate) {
		t.Errorf("literal private must be refused, got %v", err)
	}
	if _, err := Resolve(ctx, r, mustT("1.1.1.1"), 6); err == nil {
		t.Errorf("v4 literal with family 6 must fail")
	}
}
