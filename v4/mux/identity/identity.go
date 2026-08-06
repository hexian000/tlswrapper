// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

// Package identity binds a peer's handshake identity claim to its TLS
// certificate. An identity is carried as a URI subjectAltName of the form
// "tlswrapper:<percent-encoded-identity>"; identity.verify requires a peer that
// claims an identity to present a certificate naming it.
package identity

import (
	"crypto/x509"
	"fmt"
	"net/url"
	"strings"
)

// URIScheme is the scheme of the identity URI subjectAltName. The wire form of
// the SAN is URIScheme + ":" + the percent-encoded identity.
const URIScheme = "tlswrapper"

// URI builds the identity URI subjectAltName value for id. The identity is
// percent-encoded as a single path segment so any byte string can be carried in
// the IA5String a uniformResourceIdentifier requires.
func URI(id string) *url.URL {
	return &url.URL{Scheme: URIScheme, Opaque: url.PathEscape(id)}
}

// CertNames reports whether cert carries a URI subjectAltName naming id.
//
// The encoded value is decoded back to octets and compared byte for byte:
// percent-encoding is not canonical, so a certificate issued by other tooling
// may escape a different, equally valid set of octets for the same identity. A
// decoded value with an embedded NUL is rejected (the null-prefix certificate
// attack) rather than matched on its prefix.
func CertNames(cert *x509.Certificate, id string) bool {
	for _, u := range cert.URIs {
		if u.Scheme != URIScheme {
			continue
		}
		decoded, err := url.PathUnescape(u.Opaque)
		if err != nil {
			continue
		}
		if strings.IndexByte(decoded, 0) >= 0 {
			continue
		}
		if decoded == id {
			return true
		}
	}
	return false
}

// VerifyPeer decides whether a peer that claimed peerID may proceed. It returns
// nil to allow and a non-nil error to reject.
//
// When verification is disabled, or the peer claims no identity (peerID is
// empty), the peer is always allowed — an unidentified peer is unaffected. When
// verification is enabled and the peer claims a non-empty identity, the leaf of
// peerCerts must name it; an absent certificate chain is a hard failure so the
// control never silently passes on a plaintext session (fail-closed).
func VerifyPeer(enabled bool, peerID string, peerCerts []*x509.Certificate) error {
	if !enabled || peerID == "" {
		return nil
	}
	if len(peerCerts) == 0 {
		return fmt.Errorf("identity %q cannot be verified: no peer certificate", peerID)
	}
	if !CertNames(peerCerts[0], peerID) {
		return fmt.Errorf("peer identity %q not named by its certificate", peerID)
	}
	return nil
}
