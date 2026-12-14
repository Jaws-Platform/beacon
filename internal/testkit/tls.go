package testkit

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

// Identity is a throwaway certificate and its key.
type Identity struct {
	Certificate tls.Certificate
	// PEM is the certificate followed by its private key, the form of
	// BEACON_SERVER_PEM and of the proxy's client secret.
	PEM string
	// Fingerprint is the lowercase hex SHA-256 of the certificate.
	Fingerprint string
}

// Authority is a throwaway certificate authority.
type Authority struct {
	PEM  string
	Pool *x509.CertPool
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	t    testing.TB
}

func template(name string) *x509.Certificate {
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	return &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}
}

func encode(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

// NewAuthority creates a certificate authority that lives for the test.
func NewAuthority(t testing.TB) *Authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := template("fixture authority")
	ca.IsCA, ca.BasicConstraintsValid, ca.KeyUsage = true, true, x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &Authority{PEM: encode("CERTIFICATE", der), Pool: pool, cert: cert, key: key, t: t}
}

func (a *Authority) issue(name string, usage x509.ExtKeyUsage, hosts ...string) Identity {
	a.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	leaf := template(name)
	leaf.KeyUsage, leaf.ExtKeyUsage = x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{usage}
	leaf.IPAddresses, leaf.DNSNames = []net.IP{net.IPv4(127, 0, 0, 1)}, hosts
	der, err := x509.CreateCertificate(rand.Reader, leaf, a.cert, &key.PublicKey, a.key)
	if err != nil {
		a.t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		a.t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return Identity{
		Certificate: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		PEM:         encode("CERTIFICATE", der) + encode("PRIVATE KEY", private),
		Fingerprint: hex.EncodeToString(sum[:]),
	}
}

// Server issues a server certificate for 127.0.0.1 and for the named hosts.
func (a *Authority) Server(hosts ...string) Identity {
	return a.issue("fixture origin", x509.ExtKeyUsageServerAuth, hosts...)
}

// Client issues a client certificate, such as the proxy's.
func (a *Authority) Client(name string) Identity { return a.issue(name, x509.ExtKeyUsageClientAuth) }
