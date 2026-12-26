package install

import (
	"context"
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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// caServer publie son propre certificat (autosigné, autorité de lui-même) comme le fait la console.
func caServer(t *testing.T, published func(*httptest.Server) []byte) (*httptest.Server, string) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != CAPath {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(published(srv))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	return srv, hex.EncodeToString(sum[:])
}

func ownCert(s *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

func TestFetchPinnedCATrustsTheMatchingAuthority(t *testing.T) {
	srv, pin := caServer(t, ownCert)
	ca, err := FetchPinnedCA(context.Background(), srv.URL, strings.ToUpper(pin[:2])+":"+pin[2:])
	if err != nil {
		t.Fatal(err)
	}
	if string(ca) != string(ownCert(srv)) {
		t.Error("returned authority differs from the published one")
	}
}

func TestFetchPinnedCARefusesAnotherAuthority(t *testing.T) {
	srv, pin := caServer(t, ownCert)
	other := strings.Repeat("0", 64)
	if _, err := FetchPinnedCA(context.Background(), srv.URL, other); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("err = %v", err)
	}
	// Autorité publiée conforme à l'empreinte, mais la plateforme répond avec un autre certificat.
	impostor := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(ownCert(srv))
	}))
	impostor.TLS = &tls.Config{Certificates: []tls.Certificate{otherCert(t)}}
	impostor.StartTLS()
	t.Cleanup(impostor.Close)
	if _, err := FetchPinnedCA(context.Background(), impostor.URL, pin); err == nil || !strings.Contains(err.Error(), "not signed by the pinned") {
		t.Errorf("impostor err = %v", err)
	}
	if _, err := FetchPinnedCA(context.Background(), srv.URL, "abc"); err == nil {
		t.Error("short pin accepted")
	}
}

// otherCert : certificat autosigné pour 127.0.0.1, distinct de celui de httptest.
func otherCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "impostor"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
