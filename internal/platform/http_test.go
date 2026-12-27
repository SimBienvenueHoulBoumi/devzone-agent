package platform

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestNewHTTPClientTrustsCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	caPath := filepath.Join(t.TempDir(), "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}
	if err := os.WriteFile(caPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	client, err := NewHTTPClient(caPath)
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET with CA_FILE: %v", err)
	}
	resp.Body.Close()
}

// TestNewHTTPClientMissingCAFile vérifie qu'un CA_FILE absent n'est pas une
// erreur : le client reste utilisable avec les racines système.
func TestNewHTTPClientMissingCAFile(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "absent.pem")

	client, err := NewHTTPClient(caPath)
	if err != nil {
		t.Fatalf("a missing CA_FILE must not be an error: %v", err)
	}
	if client == nil {
		t.Fatal("nil client for a missing CA_FILE")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET with a missing CA_FILE: %v", err)
	}
	resp.Body.Close()
}

// TestNewHTTPClientWithoutCAFileRejectsPrivateCA vérifie que, sans CA_FILE, le
// certificat du serveur de test (autorité inconnue des racines système) est refusé.
func TestNewHTTPClientWithoutCAFileRejectsPrivateCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client, err := NewHTTPClient("")
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	resp, err := client.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("TLS verification failure expected without CA_FILE")
	}
}

func TestNewHTTPClientRejectsInvalidCAFile(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHTTPClient(caPath); err == nil {
		t.Fatal("error expected for a CA_FILE without certificate")
	}
}
