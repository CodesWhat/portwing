// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
)

func TestParseSourceAllowlist(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name    string
		entries []string
		probe   string
		want    bool
	}{
		{"cidr hit", []string{"10.0.0.0/8"}, "10.4.5.6", true},
		{"cidr miss", []string{"10.0.0.0/8"}, "11.0.0.1", false},
		{"host bits are masked", []string{"10.1.2.3/8"}, "10.200.0.1", true},
		{"bare v4 is /32", []string{"192.0.2.1"}, "192.0.2.2", false},
		{"bare v4 hit", []string{"192.0.2.1"}, "192.0.2.1", true},
		{"bare v6 is /128", []string{"2001:db8::1"}, "2001:db8::2", false},
		{"v6 cidr hit", []string{"2001:db8::/32"}, "2001:db8:ffff::1", true},
		{"whitespace trimmed", []string{" 10.0.0.0/8 "}, "10.0.0.1", true},
		{"mapped probe hits v4 entry", []string{"10.0.0.0/8"}, "::ffff:10.0.0.5", true},
		{"mapped bare entry hits plain probe", []string{"::ffff:10.0.0.5"}, "10.0.0.5", true},
		{"mapped prefix entry hits plain probe", []string{"::ffff:10.0.0.0/104"}, "10.7.7.7", true},
		{"mapped prefix entry misses other", []string{"::ffff:10.0.0.0/104"}, "11.0.0.1", false},
		{"loopback v4 always", []string{"10.0.0.0/8"}, "127.0.0.1", true},
		{"loopback v6 always", []string{"10.0.0.0/8"}, "::1", true},
		{"mapped loopback always", []string{"10.0.0.0/8"}, "::ffff:127.0.0.1", true},
		{"zone on probe is dropped", []string{"fe80::/10"}, "fe80::1%eth0", true},
		{"any v4", []string{"0.0.0.0/0"}, "203.0.113.1", true},
		{"any v4 excludes v6", []string{"0.0.0.0/0"}, "2001:db8::1", false},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			list, err := ParseSourceAllowlist(tc.entries)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.entries, err)
			}
			if got := list.Admits(netip.MustParseAddr(tc.probe), netip.MustParseAddr(tc.probe)); got != tc.want {
				t.Errorf("Admits(%s) = %v, want %v", tc.probe, got, tc.want)
			}
		})
	}

	invalid := []string{
		"", "   ", "not-an-ip", "10.0.0.0/33", "10.0.0.256", "2001:db8::/129", "10.0.0.0/",
		"/8", "10.0.0.1/8/8", "fe80::1%eth0", "fe80::1%eth0/64", "::ffff:10.0.0.0/64", "https://10.0.0.1", "10.0.0.1:80",
	}
	for _, entry := range invalid {
		t.Run("invalid "+entry, func(t *testing.T) {
			t.Parallel()
			_, err := ParseSourceAllowlist([]string{"10.0.0.0/8", entry})
			if err == nil {
				t.Fatalf("entry %q parsed, want an error", entry)
			}
			if !strings.Contains(err.Error(), "invalid entry") {
				t.Errorf("error %q does not name the failure", err)
			}
		})
	}
	if _, err := ParseSourceAllowlist([]string{"10.0.0.0/33"}); err == nil || !strings.Contains(err.Error(), `"10.0.0.0/33"`) {
		t.Errorf("error %v does not name the entry", err)
	}
}

func TestSourceAllowlistLoopbackNeedsDirectPeer(t *testing.T) {
	t.Parallel()

	list, err := ParseSourceAllowlist([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		peer, client string
		want         bool
	}{
		{"direct v4 loopback", "127.0.0.1", "127.0.0.1", true},
		{"direct v6 loopback", "::1", "::1", true},
		{"direct mapped loopback", "::ffff:127.0.0.1", "127.0.0.1", true},
		{"direct loopback with zone", "::1%lo", "::1", true},
		{"outside peer forwarding loopback", "10.0.0.2", "127.0.0.1", false},
		{"outside peer forwarding mapped loopback", "10.0.0.2", "::ffff:127.0.0.1", false},
		{"loopback peer forwarding outside client", "127.0.0.1", "203.0.113.9", false},
		{"loopback peer forwarding other loopback", "127.0.0.1", "127.0.0.2", false},
		{"loopback peer forwarding listed client", "127.0.0.1", "10.1.1.1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := list.Admits(netip.MustParseAddr(tc.peer), netip.MustParseAddr(tc.client))
			if got != tc.want {
				t.Errorf("Admits(%s, %s) = %v, want %v", tc.peer, tc.client, got, tc.want)
			}
		})
	}
}

func TestSourceAllowlistEmptyRestrictsNothing(t *testing.T) {
	t.Parallel()

	for _, entries := range [][]string{nil, {}} {
		list, err := ParseSourceAllowlist(entries)
		if err != nil || list != nil {
			t.Fatalf("ParseSourceAllowlist(%v) = %v, %v; want nil, nil", entries, list, err)
		}
		if !list.Admits(netip.Addr{}, netip.MustParseAddr("203.0.113.1")) {
			t.Error("a nil list refused an address")
		}
	}
}

func TestSourceAllowlistRefusesInvalidAddress(t *testing.T) {
	t.Parallel()

	list, err := ParseSourceAllowlist([]string{"0.0.0.0/0"})
	if err != nil {
		t.Fatal(err)
	}
	if list.Admits(netip.Addr{}, netip.Addr{}) {
		t.Error("the zero address was admitted")
	}
}

func TestLoadAllowedCIDRs(t *testing.T) {
	t.Run("invalid entry fails load and names it", func(t *testing.T) {
		t.Setenv("ALLOWED_CIDRS", "10.0.0.0/8, bogus")
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "ALLOWED_CIDRS") || !strings.Contains(err.Error(), `"bogus"`) {
			t.Fatalf("Load error = %v, want ALLOWED_CIDRS naming bogus", err)
		}
	})
	t.Run("delimiters only fails closed", func(t *testing.T) {
		t.Setenv("ALLOWED_CIDRS", ", ,")
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "ALLOWED_CIDRS") {
			t.Fatalf("Load error = %v, want ALLOWED_CIDRS error", err)
		}
	})
	t.Run("empty means no restriction", func(t *testing.T) {
		t.Setenv("ALLOWED_CIDRS", "")
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.AllowedCIDRs) != 0 {
			t.Fatalf("AllowedCIDRs = %v, want none", cfg.AllowedCIDRs)
		}
	})
	t.Run("list is split and trimmed", func(t *testing.T) {
		t.Setenv("ALLOWED_CIDRS", "10.0.0.0/8, 192.0.2.1 ,2001:db8::/32")
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.AllowedCIDRs, "|"); got != "10.0.0.0/8|192.0.2.1|2001:db8::/32" {
			t.Fatalf("AllowedCIDRs = %q", got)
		}
	})
	t.Run("match-all entries warn but load", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		t.Setenv("ALLOWED_CIDRS", "10.0.0.0/8, 0.0.0.0/0, ::/0")
		if _, err := Load(); err != nil {
			t.Fatalf("Load: %v", err)
		}
		out := buf.String()
		for _, want := range []string{"allows every IPv4 address", "allows every IPv6 address"} {
			if !strings.Contains(out, want) {
				t.Errorf("log missing %q:\n%s", want, out)
			}
		}
		if strings.Count(out, "allows every") != 2 {
			t.Errorf("want exactly two match-all warnings:\n%s", out)
		}
	})
	t.Run("a narrow list logs no match-all warning", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		t.Setenv("ALLOWED_CIDRS", "10.0.0.0/8")
		if _, err := Load(); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if strings.Contains(buf.String(), "allows every") {
			t.Errorf("unexpected warning:\n%s", buf.String())
		}
	})
	t.Run("edge mode warns that the list is not applied", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		setEnv(t,
			"DRYDOCK_URL", "https://drydock.example.com",
			"PRIVATE_KEY_FILE", "/etc/portwing/agent.key",
			"ALLOWED_CIDRS", "10.0.0.0/8",
		)
		if _, err := Load(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), "edge mode has no inbound API listener") {
			t.Errorf("edge-mode warning not logged:\n%s", buf.String())
		}
	})
	t.Run("edge mode is accepted", func(t *testing.T) {
		setEnv(t,
			"DRYDOCK_URL", "https://drydock.example.com",
			"PRIVATE_KEY_FILE", "/etc/portwing/agent.key",
			"ALLOWED_CIDRS", "10.0.0.0/8",
		)
		if _, err := Load(); err != nil {
			t.Fatalf("edge mode with ALLOWED_CIDRS failed: %v", err)
		}
	})
}
