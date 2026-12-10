// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import "testing"

func TestPrivateGotoHost(t *testing.T) {
	for raw, private := range map[string]bool{
		"https://publisher.example/article":      false,
		"https://doi.org/10.1000/x":              false,
		"https://8.8.8.8/":                       false,
		"https://[2001:db8::1]/":                 false,
		"https://172.32.0.1/":                    false,
		"https://localhost/":                     true,
		"https://LOCALHOST:8443/x":               true,
		"https://localhost./":                    true,
		"https://app.localhost/":                 true,
		"https://printer.local/":                 true,
		"https://metadata.internal/":             true,
		"https://router.home.arpa/":              true,
		"https://127.0.0.1/":                     true,
		"https://127.8.9.10:443/":                true,
		"https://10.1.2.3/":                      true,
		"https://172.16.0.1/":                    true,
		"https://192.168.1.1/":                   true,
		"https://169.254.169.254/latest":         true,
		"https://0.0.0.0/":                       true,
		"https://0.1.2.3/":                       true,
		"https://[::1]/":                         true,
		"https://[::]/":                          true,
		"https://[fe80::1]/":                     true,
		"https://[fd12:3456::1]/":                true,
		"https://[::ffff:127.0.0.1]/":            true,
		"https://[::ffff:7f00:1]/":               true,
		"https://2130706433/":                    true, // 127.0.0.1 as one decimal number
		"https://0x7f000001/":                    true,
		"https://0177.0.0.1/":                    true, // octal
		"https://127.1/":                         true,
		"https://192.168.257/":                   true, // 192.168.1.1
		"https://10.0.0.1./":                     true,
		"https://%31%32%37.0.0.1/":               true, // percent-encoded host
		"https://1.2.3.4.5/":                     true, // not a valid address; never a public one
		"https://999.1.1.1/":                     true,
		"https://example.0x1/":                   true,
		"https://example.local.publisher.org/":   false,
		"https://notlocalhost/":                  false,
		"https://publisher.example.localhost.x/": false,
	} {
		if got := PrivateGotoHost(raw); got != private {
			t.Errorf("%s: private=%v, want %v", raw, got, private)
		}
	}
}
