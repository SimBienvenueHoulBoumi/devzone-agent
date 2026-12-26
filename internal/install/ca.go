package install

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// CAPath : route où la plateforme publie l'autorité de son certificat (devzone-sentinel).
const CAPath = "/api/agents/ca.crt"

const caFetchTimeout = 15 * time.Second

var pinRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// NormalizePin accepte l'empreinte SHA-256 en hexadécimal, majuscules ou séparateurs « : » compris.
func NormalizePin(pin string) (string, error) {
	p := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(pin), ":", ""))
	if !pinRe.MatchString(p) {
		return "", errors.New("--ca-sha256: want the 64 hexadecimal characters of a SHA-256 fingerprint")
	}
	return p, nil
}

// FetchPinnedCA télécharge l'autorité publiée par la plateforme et ne la renvoie (PEM) que si l'empreinte
// SHA-256 de sa forme DER est pin. Pourquoi sans vérifier le TLS au premier appel : c'est l'autorité qu'on
// cherche ; la confiance vient de l'empreinte, donnée par la console à un administrateur connecté. La plateforme
// doit ensuite répondre avec un certificat signé par cette autorité.
func FetchPinnedCA(ctx context.Context, platform, pin string) ([]byte, error) {
	pin, err := NormalizePin(pin)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(platform, "/") + CAPath
	// #nosec G402 -- autorité vérifiée par son empreinte juste après, rien d'autre n'est lu de cette connexion.
	raw, err := get(ctx, url, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
	if err != nil {
		return nil, fmt.Errorf("platform certificate authority: %w", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("platform certificate authority: not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("platform certificate authority: %w", err)
	}
	sum := sha256.Sum256(cert.Raw)
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(pin)) != 1 {
		return nil, errors.New("platform certificate authority does not match --ca-sha256: do not install, check the console address")
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	if _, err := get(ctx, url, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}); err != nil {
		return nil, fmt.Errorf("platform certificate is not signed by the pinned authority: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), nil
}

func get(ctx context.Context, url string, cfg *tls.Config) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, caFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, Proxy: http.ProxyFromEnvironment}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<10))
}
