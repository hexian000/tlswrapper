// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

package tlswrapper

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hexian000/gosnippets/formats"
	"github.com/hexian000/gosnippets/routines"
	"github.com/hexian000/gosnippets/slog"
	"github.com/hexian000/tlswrapper/v4/mux/identity"
)

type keyGenerator func() (pubKey any, key any, err error)

// newCertificate returns a leaf pair, or a self-signed CA when parent is nil.
// A non-empty identity is carried as a "tlswrapper:<identity>" URI SAN, which
// identity.verify checks for; an empty identity adds no URI SAN.
func newCertificate(parent *x509.Certificate, signKey any, sni, id string, pubKey any, key any) (certPEM []byte, keyPEM []byte, err error) {
	rawKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		err = fmt.Errorf("PKCS8 private key: %s", formats.Error(err))
		return
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: rawKey,
	})

	// Use a random 128-bit serial number: random serials are the X.509 norm and
	// avoid collisions when a batch of certificates is generated concurrently.
	serialMax := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialMax)
	if err != nil {
		err = fmt.Errorf("serial number: %s", formats.Error(err))
		return
	}

	now := time.Now()
	tmpl := x509.Certificate{
		NotBefore:    now,
		NotAfter:     now.AddDate(0, 0, 3652), // 10 years
		SerialNumber: serial,
		// Distinguish subjects even when certificates share the same SNI.
		Subject: pkix.Name{
			CommonName: sni,
			ExtraNames: []pkix.AttributeTypeAndValue{
				{
					Type:  asn1.ObjectIdentifier{2, 5, 4, 46}, // dnQualifier
					Value: strings.ToUpper(serial.Text(16)),
				},
			},
		},
		DNSNames: []string{sni},
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
			x509.ExtKeyUsageClientAuth,
		},
	}
	if id != "" {
		tmpl.URIs = []*url.URL{identity.URI(id)}
	}
	if parent == nil {
		// parent == nil means the generated certificate becomes its own signer.
		parent = &tmpl
		tmpl.BasicConstraintsValid = true
		tmpl.IsCA = true
		// Self-signed certificates also serve directly as TLS peers.
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign
		signKey = key
	}
	rawCert, err := x509.CreateCertificate(rand.Reader, &tmpl, parent, pubKey, signKey)
	if err != nil {
		return
	}
	certPEM = pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: rawCert,
	})
	return
}

func makeKeyGenerator(keytype string, keysize int) (keyGenerator, error) {
	switch keytype {
	case "rsa":
		bits := keysize
		if bits == 0 {
			bits = 4096
		}
		slog.Noticef("gencerts: keytype=%q keysize=%d", keytype, bits)
		return func() (any, any, error) {
			key, err := rsa.GenerateKey(rand.Reader, bits)
			if err != nil {
				return nil, nil, err
			}
			return &key.PublicKey, key, nil
		}, nil
	case "ecdsa":
		if keysize == 0 {
			keysize = 256
		}
		var curve elliptic.Curve
		switch keysize {
		case 224:
			curve = elliptic.P224()
		case 256:
			curve = elliptic.P256()
		case 384:
			curve = elliptic.P384()
		case 521:
			curve = elliptic.P521()
		default:
			return nil, errors.New("invalid key size")
		}
		slog.Noticef("gencerts: keytype=%q keysize=%d", keytype, keysize)
		return func() (any, any, error) {
			key, err := ecdsa.GenerateKey(curve, rand.Reader)
			if err != nil {
				return nil, nil, err
			}
			return &key.PublicKey, key, err
		}, nil
	case "ed25519":
		slog.Noticef("gencerts: keytype=%q", keytype)
		return func() (any, any, error) {
			pubKey, key, err := ed25519.GenerateKey(rand.Reader)
			return pubKey, key, err
		}, nil
	}
	return nil, errors.New("invalid key type")
}

func parsePEM(data []byte, blockType string) []byte {
	b := data
	for {
		p, rest := pem.Decode(b)
		if p == nil {
			return nil
		}
		if p.Type == blockType {
			return p.Bytes
		}
		b = rest
	}
}

func readKeyPair(name string) (*x509.Certificate, any, error) {
	certFile, keyFile := name+"-cert.pem", name+"-key.pem"
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, err
	}
	certDER := parsePEM(certPEM, "CERTIFICATE")
	if certDER == nil {
		return nil, nil, fmt.Errorf("%s: certificate not found", certFile)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, err
	}
	keyDER := parsePEM(keyPEM, "PRIVATE KEY")
	if keyDER == nil {
		return nil, nil, fmt.Errorf("%s: private key not found", keyFile)
	}
	key, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		return nil, nil, err
	}
	slog.Noticef("gencerts: read %q, %q", certFile, keyFile)
	return cert, key, nil
}

func writeKeyPair(name string, certPEM, keyPEM []byte) error {
	certFile, keyFile := name+"-cert.pem", name+"-key.pem"
	if err := os.WriteFile(certFile, certPEM, 0644); err != nil {
		return err
	}
	if err := os.WriteFile(keyFile, keyPEM, 0600); err != nil {
		return err
	}
	slog.Noticef("gencerts: write %q, %q", certFile, keyFile)
	return nil
}

func genCerts(f *AppFlags) int {
	keygen, err := makeKeyGenerator(f.KeyType, f.KeySize)
	if err != nil {
		slog.Fatalf("gencerts: %s", formats.Error(err))
		return 1
	}
	var parent *x509.Certificate
	var signKey any
	if f.Sign != "" {
		parent, signKey, err = readKeyPair(f.Sign)
		if err != nil {
			slog.Fatalf("gencerts: read certificate: %s", formats.Error(err))
			return 1
		}
	}
	names := strings.Split(f.GenCerts, ",")
	// A non-empty -identity list is paired positionally with -gencerts; each
	// entry becomes the certificate's URI SAN (an empty field adds none).
	// Omitting -identity leaves every certificate without an identity SAN.
	var identities []string
	if f.Identity != "" {
		identities = strings.Split(f.Identity, ",")
		if len(identities) != len(names) {
			slog.Fatalf("gencerts: -identity has %d entries, want %d to match -gencerts", len(identities), len(names))
			return 1
		}
	}
	g := routines.NewGroup()
	for i, name := range names {
		name := name
		id := ""
		if identities != nil {
			id = identities[i]
		}
		if err := g.Go(func() {
			pubKey, key, err := keygen()
			if err != nil {
				panic(fmt.Sprintf("generate key: %s", formats.Error(err)))
			}
			certPEM, keyPEM, err := newCertificate(parent, signKey, f.ServerName, id, pubKey, key)
			if err != nil {
				panic(fmt.Sprintf("gencerts %q: %s", name, formats.Error(err)))
			}
			if err := writeKeyPair(name, certPEM, keyPEM); err != nil {
				panic(fmt.Sprintf("gencerts %q: %s", name, formats.Error(err)))
			}
		}); err != nil {
			panic(err)
		}
	}
	if err := g.Wait(); err != nil {
		return 1
	}
	slog.Notice("gencerts: ok")
	return 0
}
