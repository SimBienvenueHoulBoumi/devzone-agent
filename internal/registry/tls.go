package registry

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Clés du Secret TLSSecret.
const (
	caCert  = "ca.crt"
	caKey   = "ca.key"
	tlsCert = "tls.crt"
	tlsKey  = "tls.key"
)

// Durées : la CA (que les nœuds reconnaissent) dure longtemps ; le certificat est refait avant sa fin.
const (
	caLifetime   = 10 * 365 * 24 * time.Hour
	certLifetime = 2 * 365 * 24 * time.Hour
	certRenew    = 30 * 24 * time.Hour
)

// ensureTLS garde la CA du Secret (la refaire obligerait à la redistribuer aux nœuds) et refait le certificat
// s'il manque, expire bientôt ou ne couvre pas l'adresse ip du nœud.
func ensureTLS(ctx context.Context, cs kubernetes.Interface, ip string) (map[string][]byte, error) {
	secrets := cs.CoreV1().Secrets(Namespace)
	existing, err := secrets.Get(ctx, TLSSecret, metav1.GetOptions{})
	found := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	data := map[string][]byte{}
	if found {
		data = existing.Data
	}
	ca, key, err := parseCA(data)
	if err != nil {
		if found && len(data[caCert]) > 0 {
			return nil, fmt.Errorf("secret %s/%s: %w", Namespace, TLSSecret, err)
		}
		if ca, key, data[caCert], data[caKey], err = newCA(); err != nil {
			return nil, err
		}
	}
	if !certValid(data[tlsCert], ca, ip) {
		if data[tlsCert], data[tlsKey], err = newCert(ca, key, ip); err != nil {
			return nil, err
		}
	} else if found {
		return data, nil
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: TLSSecret, Namespace: Namespace, Labels: labels()},
		Type: corev1.SecretTypeOpaque, Data: data}
	if found {
		s.ResourceVersion = existing.ResourceVersion
		_, err = secrets.Update(ctx, s, metav1.UpdateOptions{})
	} else {
		_, err = secrets.Create(ctx, s, metav1.CreateOptions{})
	}
	return data, err
}

func parseCA(data map[string][]byte) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cb, _ := pem.Decode(data[caCert])
	kb, _ := pem.Decode(data[caKey])
	if cb == nil || kb == nil {
		return nil, nil, errors.New("no CA")
	}
	ca, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, err
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return ca, key, nil
}

func serial() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)) }

func newCA() (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: "devzone registry CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(caLifetime),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	kd, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return ca, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), nil
}

// hosts : noms du certificat ; 127.0.0.1 et localhost servent à devzonectl, par une redirection de port.
func hosts(ip string) ([]net.IP, []string) {
	ips := []net.IP{net.ParseIP("127.0.0.1")}
	if p := net.ParseIP(ip); p != nil {
		ips = append(ips, p)
	}
	return ips, []string{"localhost", Name + "." + Namespace + ".svc", Name + "." + Namespace + ".svc.cluster.local"}
}

func newCert(ca *x509.Certificate, caKey *ecdsa.PrivateKey, ip string) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, nil, err
	}
	ips, dns := hosts(ip)
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: ip},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(certLifetime),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: ips, DNSNames: dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	kd, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), nil
}

// certValid : certificat signé par ca, valide encore plus de certRenew, couvrant ip.
func certValid(raw []byte, ca *x509.Certificate, ip string) bool {
	b, _ := pem.Decode(raw)
	if b == nil {
		return false
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil || time.Until(c.NotAfter) < certRenew {
		return false
	}
	if c.CheckSignatureFrom(ca) != nil {
		return false
	}
	return c.VerifyHostname(ip) == nil
}
