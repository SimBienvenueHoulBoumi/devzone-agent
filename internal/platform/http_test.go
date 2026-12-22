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
		t.Fatalf("NewHTTPClient : %v", err)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET avec CA_FILE : %v", err)
	}
	resp.Body.Close()
}

// TestNewHTTPClientMissingCAFile vérifie qu'un CA_FILE absent n'est pas une
// erreur : le client reste utilisable avec les racines système.
func TestNewHTTPClientMissingCAFile(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "absent.pem")

	client, err := NewHTTPClient(caPath)
	if err != nil {
		t.Fatalf("CA_FILE absent ne doit pas être une erreur : %v", err)
	}
	if client == nil {
		t.Fatal("client nul pour un CA_FILE absent")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET avec CA_FILE absent : %v", err)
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
		t.Fatalf("NewHTTPClient : %v", err)
	}
	resp, err := client.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("échec de vérification TLS attendu sans CA_FILE")
	}
}

func TestNewHTTPClientRejectsInvalidCAFile(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, []byte("pas un certificat"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHTTPClient(caPath); err == nil {
		t.Fatal("erreur attendue pour un CA_FILE sans certificat")
	}
}
