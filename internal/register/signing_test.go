package register

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestEnsureIdentityRejectsMissingOrInvalidSigningKey(t *testing.T) {
	tests := []struct {
		name string
		body map[string]string
	}{
		{"missing key", map[string]string{"clusterId": "cl-42", "agentToken": agentTokenValue}},
		{"key outside base64url", map[string]string{"clusterId": "cl-42", "agentToken": agentTokenValue, "signingPublicKey": "!!!"}},
		{"short key", map[string]string{"clusterId": "cl-42", "agentToken": agentTokenValue, "signingPublicKey": base64.RawURLEncoding.EncodeToString(make([]byte, 31))}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(tt.body)
			}))
			defer srv.Close()

			client := fake.NewClientset(newSecret(map[string][]byte{keyRegistrationToken: []byte(regToken)}))
			var logs bytes.Buffer
			reg := newRegistrar(t, client, srv.URL, &logs)

			_, err := reg.EnsureIdentity(context.Background(), regToken)
			if !errors.Is(err, ErrInvalidSigningKey) {
				t.Fatalf("error = %v, want ErrInvalidSigningKey", err)
			}
			secret, _ := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
			if _, ok := secret.Data[keyAgentToken]; ok {
				t.Error("no agentToken must be stored without a valid public key")
			}
			if string(secret.Data[keyRegistrationToken]) != regToken {
				t.Error("registration token must not change after this refusal")
			}
			if _, ok := secret.Data[keySigningPublicKey]; ok {
				t.Error("no invalid key must be stored")
			}
			assertNoToken(t, logs.String())
		})
	}
}

func TestEnsureAlreadyRegisteredSkipsPlatform(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := fake.NewClientset(newSecret(map[string][]byte{
		keyAgentToken:       []byte(agentTokenValue),
		keyClusterID:        []byte("cl-42"),
		keySigningPublicKey: []byte(testSigningPublicKey),
	}))
	reg := newRegistrar(t, client, srv.URL, &bytes.Buffer{})

	identity, err := reg.EnsureIdentity(context.Background(), "")
	if err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	if identity.AgentToken != agentTokenValue || identity.ClusterID != "cl-42" || identity.SigningPublicKey != testSigningPublicKey || calls != 0 {
		t.Errorf("identity = %+v, calls = %d; want existing Secret with no call", identity, calls)
	}
}

func TestEnsureAlreadyRegisteredLegacySecretKeepsWorking(t *testing.T) {
	client := fake.NewClientset(newSecret(map[string][]byte{
		keyAgentToken: []byte(agentTokenValue),
		keyClusterID:  []byte("cl-42"),
	}))
	reg := newRegistrar(t, client, "http://unused", &bytes.Buffer{})

	identity, err := reg.EnsureIdentity(context.Background(), "")
	if err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	if identity.AgentToken != agentTokenValue || identity.ClusterID != "cl-42" || identity.SigningPublicKey != "" {
		t.Errorf("legacy identity = %+v", identity)
	}
}

func TestEnsureClearsLeftoverRegistrationToken(t *testing.T) {
	client := fake.NewClientset(newSecret(map[string][]byte{
		keyAgentToken:        []byte(agentTokenValue),
		keyRegistrationToken: []byte(regToken),
	}))
	reg := newRegistrar(t, client, "http://unused", &bytes.Buffer{})

	if _, err := reg.Ensure(context.Background(), ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	secret, _ := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if _, present := secret.Data[keyRegistrationToken]; present {
		t.Error("leftover token must be cleared")
	}
}

func TestEnsureWithoutAnyToken(t *testing.T) {
	client := fake.NewClientset(newSecret(map[string][]byte{}))
	reg := newRegistrar(t, client, "http://unused", &bytes.Buffer{})

	if _, err := reg.Ensure(context.Background(), ""); !errors.Is(err, ErrNoRegistrationToken) {
		t.Fatalf("error = %v, want ErrNoRegistrationToken", err)
	}
}
