// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

package identity

import (
	"crypto/x509"
	"net/url"
	"testing"
)

func TestURIRoundTrip(t *testing.T) {
	for _, id := range []string{"peer", "peer a", "a/b:c", "", "café"} {
		u := URI(id)
		if u.Scheme != URIScheme {
			t.Fatalf("scheme = %q, want %q", u.Scheme, URIScheme)
		}
		// The SAN as it appears on the wire must parse back to the same URL,
		// and CertNames must recover the original identity from it.
		parsed, err := url.Parse(u.String())
		if err != nil {
			t.Fatalf("parse %q: %v", u.String(), err)
		}
		cert := &x509.Certificate{URIs: []*url.URL{parsed}}
		if !CertNames(cert, id) {
			t.Errorf("CertNames did not recover identity %q from SAN %q", id, u.String())
		}
	}
}

func TestVerifyPeer(t *testing.T) {
	named := []*x509.Certificate{{URIs: []*url.URL{URI("peer")}}}
	unnamed := []*x509.Certificate{{}}
	tests := []struct {
		name    string
		enabled bool
		peerID  string
		certs   []*x509.Certificate
		wantErr bool
	}{
		{"disabled-passes", false, "peer", unnamed, false},
		{"empty-claim-passes", true, "", unnamed, false},
		{"named-passes", true, "peer", named, false},
		{"unnamed-rejected", true, "peer", unnamed, true},
		{"mismatch-rejected", true, "other", named, true},
		{"no-cert-fail-closed", true, "peer", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyPeer(tc.enabled, tc.peerID, tc.certs)
			if (err != nil) != tc.wantErr {
				t.Errorf("VerifyPeer(%v, %q, ...) err = %v, wantErr = %v", tc.enabled, tc.peerID, err, tc.wantErr)
			}
		})
	}
}

func TestCertNames(t *testing.T) {
	mustURL := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		return u
	}
	tests := []struct {
		name string
		uris []*url.URL
		id   string
		want bool
	}{
		{"match", []*url.URL{mustURL("tlswrapper:peer")}, "peer", true},
		{"mismatch", []*url.URL{mustURL("tlswrapper:peer")}, "other", false},
		{"encoded-match", []*url.URL{mustURL("tlswrapper:peer%20a")}, "peer a", true},
		{"wrong-scheme", []*url.URL{mustURL("https://peer")}, "peer", false},
		{"no-uris", nil, "peer", false},
		{"one-of-many", []*url.URL{mustURL("spiffe://x/y"), mustURL("tlswrapper:peer")}, "peer", true},
		{"null-prefix-rejected", []*url.URL{mustURL("tlswrapper:peer%00.evil")}, "peer", false},
		{"empty-identity", []*url.URL{mustURL("tlswrapper:")}, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cert := &x509.Certificate{URIs: tc.uris}
			if got := CertNames(cert, tc.id); got != tc.want {
				t.Errorf("CertNames(%v, %q) = %v, want %v", tc.uris, tc.id, got, tc.want)
			}
		})
	}
}
