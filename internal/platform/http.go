// Package platform fournit le client HTTP de l'agent vers la plateforme.
package platform

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"time"
)

// requestTimeout borne les appels d'enregistrement ; la liaison WebSocket
// n'est pas concernée (son contexte est celui de l'agent).
const requestTimeout = 30 * time.Second

// NewHTTPClient retourne un client HTTP dont les racines de confiance sont les
// racines système, plus, si caFile n'est pas vide, l'autorité locale lue dans
// ce fichier PEM (CA_FILE).
func NewHTTPClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("lecture de CA_FILE impossible")
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("CA_FILE ne contient aucun certificat PEM valide")
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	}
	return &http.Client{Transport: transport, Timeout: requestTimeout}, nil
}
