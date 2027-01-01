package online

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The proof of a published file of this repository: devzonectl_linux_arm64.tar.gz of v0.39.0.
const (
	publishedDigest = "b540a37389dc9e36439d900f29f912e5a444102619efc40f82fe709c68543c45"
	publishedBy     = "https://github.com/SimBienvenueHoulBoumi/devzone-agent/.github/workflows/devzonectl.yml@refs/tags/v0.39.0"
)

func TestVerifyDigest(t *testing.T) {
	proof, err := os.ReadFile("testdata/bundle.json")
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := hex.DecodeString(publishedDigest)
	if err := verifyDigest(proof, digest, publishedBy); err != nil {
		t.Fatalf("a genuine signature was refused: %v", err)
	}
	other := append([]byte{digest[0] ^ 1}, digest[1:]...)
	for name, err := range map[string]error{
		"changed content":  verifyDigest(proof, other, publishedBy),
		"another workflow": verifyDigest(proof, digest, signer),
		"another branch":   verifyDigest(proof, digest, strings.Replace(publishedBy, "refs/tags/v0.39.0", "refs/heads/main", 1)),
		"another owner":    verifyDigest(proof, digest, strings.Replace(publishedBy, "SimBienvenueHoulBoumi", "someone", 1)),
		"no proof":         verifyDigest([]byte(`{}`), digest, publishedBy),
	} {
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestReadRefusesAListSignedForSomethingElse(t *testing.T) {
	proof, err := os.ReadFile("testdata/bundle.json")
	if err != nil {
		t.Fatal(err)
	}
	genuine, _ := json.Marshal(signedList{Payload: []byte(`{"revision":99,"services":{}}`), Bundle: proof})
	for name, body := range map[string]string{
		"genuine proof of another file": string(genuine),
		"no proof":                      `{"payload":"e30="}`,
		"page of an error":              "<html>",
		"too large":                     strings.Repeat(" ", maxSize+1),
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		if list, err := read(context.Background(), srv.Client(), srv.URL); err == nil {
			t.Errorf("%s: %+v accepted", name, list)
		}
		srv.Close()
	}
}
