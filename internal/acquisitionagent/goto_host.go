// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"net/netip"
	"strconv"
	"strings"
)

// PrivateGotoHost reports whether a goto address names, or may name, a host
// inside the user's own network or machine: localhost and the .localhost,
// .local, .internal and .home.arpa names, or an IP literal in a loopback,
// private, link-local, unique-local or unspecified range. IPv4 is read the
// way a browser reads a host, so decimal, hexadecimal, octal and shortened
// forms count. A host a browser cannot parse (percent-encoded, or a dotted
// number that is not an address) also counts, since no public site uses one.
// Page text is untrusted: a model answer must not steer the user's browser to
// such a host. An address that is not a valid goto address counts as private.
func PrivateGotoHost(raw string) bool {
	host, ok := GotoURLHost(raw)
	if !ok || strings.Contains(host, "%") {
		return true
	}
	if strings.HasPrefix(host, "[") {
		addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
		return err != nil || privateAddr(addr)
	}
	host = strings.TrimSuffix(host, ".")
	if host == "localhost" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	addr, isIPv4, valid := browserIPv4(host)
	if !isIPv4 {
		return false
	}
	return !valid || privateAddr(addr)
}

func privateAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.Zone() != "" || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsUnspecified() {
		return true
	}
	// 0.0.0.0/8 is "this network"; browsers reach the local host through it.
	return addr.Is4() && addr.As4()[0] == 0
}

// browserIPv4 follows the WHATWG URL host parser: a host whose last label is
// a number is an IPv4 address, written with up to four parts in decimal,
// 0x hexadecimal or leading-zero octal, the last part filling the remaining
// bytes. isIPv4 reports that the host is read as an address at all; valid,
// that the address parsed.
func browserIPv4(host string) (addr netip.Addr, isIPv4, valid bool) {
	parts := strings.Split(host, ".")
	if _, ok := ipv4Number(parts[len(parts)-1]); !ok {
		return netip.Addr{}, false, false
	}
	if len(parts) > 4 {
		return netip.Addr{}, true, false
	}
	var value uint64
	for i, part := range parts {
		n, ok := ipv4Number(part)
		if !ok {
			return netip.Addr{}, true, false
		}
		if i < len(parts)-1 {
			if n > 255 {
				return netip.Addr{}, true, false
			}
			value |= n << (8 * uint(3-i))
			continue
		}
		if n >= 1<<(8*uint(5-len(parts))) {
			return netip.Addr{}, true, false
		}
		value |= n
	}
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)}), true, true
}

func ipv4Number(part string) (uint64, bool) {
	base := 10
	switch {
	case part == "":
		return 0, false
	case strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X"):
		part, base = part[2:], 16
		if part == "" {
			return 0, true
		}
	case len(part) > 1 && part[0] == '0':
		part, base = part[1:], 8
	}
	n, err := strconv.ParseUint(part, base, 64)
	return n, err == nil
}
