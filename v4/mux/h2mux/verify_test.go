// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

package h2mux

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"testing"
	"time"

	mux "github.com/hexian000/tlswrapper/v4/mux"
	"github.com/hexian000/tlswrapper/v4/mux/identity"
)

// selfSignedIDCert builds a self-signed leaf (its own CA, mirroring the
// authcerts trust model) for "example.com". When id is non-empty the leaf
// carries a "tlswrapper:<id>" URI SAN. It returns the keypair and the parsed
// leaf for use as a trusted root.
func selfSignedIDCert(t *testing.T, id string) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{"example.com"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	if id != "" {
		tmpl.URIs = []*url.URL{identity.URI(id)}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalECPrivateKey: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("tls.X509KeyPair: %v", err)
	}
	return cert, leaf
}

// mutualVerifyTLS builds server/client TLS configs that require and verify each
// other's certificate, each leaf trusted as a root, so the TLS handshake always
// succeeds and only the identity URI SAN differs between cases.
func mutualVerifyTLS(t *testing.T, serverCertID, clientCertID string) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	srvCert, srvLeaf := selfSignedIDCert(t, serverCertID)
	cliCert, cliLeaf := selfSignedIDCert(t, clientCertID)
	pool := x509.NewCertPool()
	pool.AddCert(srvLeaf)
	pool.AddCert(cliLeaf)
	serverTLS = &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS13,
	}
	clientTLS = &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
		ServerName:   "example.com",
		MinVersion:   tls.VersionTLS13,
	}
	return serverTLS, clientTLS
}

// tryVerifyPair establishes an h2mux session pair over TCP loopback and returns
// the client-side and server-side errors, closing any session that came up.
func tryVerifyPair(t *testing.T, clientCfg, serverCfg *Config) (cliErr, srvErr error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type result struct {
		sess mux.Session
		err  error
	}
	srvCh := make(chan result, 1)
	go func() {
		raw, err := l.Accept()
		if err != nil {
			srvCh <- result{nil, err}
			return
		}
		sess, err := Server(ctx, raw, serverCfg)
		srvCh <- result{sess, err}
	}()

	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	cliSess, cliErr := Client(ctx, raw, clientCfg)
	res := <-srvCh
	if cliSess != nil {
		_ = cliSess.Close()
	}
	if res.sess != nil {
		_ = res.sess.Close()
	}
	return cliErr, res.err
}

func TestVerifyIdentity(t *testing.T) {
	tests := []struct {
		name         string
		side         string // side whose verification result is asserted
		serverCertID string
		serverClaim  string
		clientCertID string
		clientClaim  string
		wantErr      bool
	}{
		{"server-accepts-matching-client", "server", "", "srv", "cli", "cli", false},
		{"server-rejects-missing-uri", "server", "", "srv", "", "cli", true},
		{"server-rejects-mismatched-uri", "server", "", "srv", "bob", "cli", true},
		{"server-allows-anonymous-client", "server", "", "srv", "", "", false},
		{"client-accepts-matching-server", "client", "srv", "srv", "cli", "cli", false},
		{"client-rejects-missing-uri", "client", "", "srv", "cli", "cli", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			serverTLS, clientTLS := mutualVerifyTLS(t, tc.serverCertID, tc.clientCertID)
			serverCfg := &Config{
				LocalID:        tc.serverClaim,
				TLSConfig:      serverTLS,
				VerifyIdentity: tc.side == "server",
			}
			clientCfg := &Config{
				LocalID:        tc.clientClaim,
				TLSConfig:      clientTLS,
				VerifyIdentity: tc.side == "client",
			}
			cliErr, srvErr := tryVerifyPair(t, clientCfg, serverCfg)
			gotErr := srvErr
			if tc.side == "client" {
				gotErr = cliErr
			}
			if (gotErr != nil) != tc.wantErr {
				t.Fatalf("%s verify err = %v, wantErr = %v (cliErr=%v, srvErr=%v)",
					tc.side, gotErr, tc.wantErr, cliErr, srvErr)
			}
		})
	}
}
