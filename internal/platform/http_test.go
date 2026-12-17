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

func TestNewHTTPClientRejectsInvalidCAFile(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, []byte("pas un certificat"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHTTPClient(caPath); err == nil {
		t.Fatal("erreur attendue pour un CA_FILE sans certificat")
	}
}
