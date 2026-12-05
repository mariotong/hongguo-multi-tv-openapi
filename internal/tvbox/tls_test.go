package tvbox

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A source CDN node still serving a lapsed certificate plays; a forged
// certificate, or one for another host, does not.
func TestTolerantTLSAcceptsOnlyExpiry(t *testing.T) {
	t.Parallel()
	ca, caKey := testCert(t, nil, nil, "test CA", time.Now().Add(-48*time.Hour), time.Now().Add(48*time.Hour), true, nil)
	other, otherKey := testCert(t, nil, nil, "other CA", time.Now().Add(-48*time.Hour), time.Now().Add(48*time.Hour), true, nil)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	ip := []net.IP{net.ParseIP("127.0.0.1")}

	cases := []struct {
		name   string
		issuer *x509.Certificate
		key    *ecdsa.PrivateKey
		ips    []net.IP
		expiry time.Time
		ok     bool
	}{
		{"expired, trusted CA", ca, caKey, ip, time.Now().Add(-24 * time.Hour), true},
		{"valid, trusted CA", ca, caKey, ip, time.Now().Add(24 * time.Hour), true},
		{"valid, unknown CA", other, otherKey, ip, time.Now().Add(24 * time.Hour), false},
		{"expired, other host", ca, caKey, []net.IP{net.ParseIP("10.9.8.7")}, time.Now().Add(-24 * time.Hour), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			leaf, leafKey := testCert(t, tc.issuer, tc.key, "node", tc.expiry.Add(-90*24*time.Hour), tc.expiry, false, tc.ips)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: leafKey}}}
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			client := &http.Client{Transport: &http.Transport{DialTLSContext: tolerantDialTLS(roots), ForceAttemptHTTP2: true}}
			resp, err := client.Get(srv.URL)
			if err == nil {
				resp.Body.Close()
			}
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if err == nil && resp.ProtoMajor != 2 {
				t.Fatalf("spoke %s, want HTTP/2", resp.Proto)
			}
		})
	}
}

func testCert(t *testing.T, issuer *x509.Certificate, issuerKey *ecdsa.PrivateKey, cn string, from, until time.Time, isCA bool, ips []net.IP) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: cn}, NotBefore: from, NotAfter: until,
		IPAddresses: ips, BasicConstraintsValid: true, IsCA: isCA,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	parent, signer := tmpl, key
	if issuer != nil {
		parent, signer = issuer, issuerKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert, key
}
