package register

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
)

const (
	testNS          = "devzone-agent"
	regToken        = "reg-secret-123"
	agentTokenValue = "agent-secret-456"
)

// testSigningPublicKey is a dummy 32-byte raw base64url public key.
var testSigningPublicKey = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

// fakeSnapshot provides a fixed cluster state.
type fakeSnapshot struct{}

func (fakeSnapshot) Snapshot(context.Context) (cluster.Snapshot, error) {
	return cluster.Snapshot{KubeVersion: "v1.31.2", Nodes: []cluster.Node{{Name: "n1", Ready: true}}}, nil
}

// newSecret creates the agent Secret with the given data.
func newSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "devzone-agent", Namespace: testNS},
		Data:       data,
	}
}

// newRegistrar wires a Registrar to the fake client, the httptest platform and
// a logger writing into logs.
func newRegistrar(t *testing.T, client *fake.Clientset, platformURL string, logs *bytes.Buffer) *Registrar {
	t.Helper()
	return &Registrar{
		Secrets:      client.CoreV1().Secrets(testNS),
		SecretName:   "devzone-agent",
		PlatformURL:  platformURL,
		HTTP:         &http.Client{},
		Collector:    fakeSnapshot{},
		AgentVersion: "test-version",
		Logger:       slog.New(slog.NewJSONHandler(logs, nil)),
	}
}

// platformOK simulates the platform: 201 if the expected token is presented.
func platformOK(t *testing.T, received *registerRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/agents/register" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(received); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if received.Token != regToken {
			http.Error(w, "rejected", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"clusterId":        "cl-42",
			"agentToken":       agentTokenValue,
			"signingPublicKey": testSigningPublicKey,
		})
	}))
}

func TestEnsureRegistersAndStoresIdentity(t *testing.T) {
	var got registerRequest
	srv := platformOK(t, &got)
	defer srv.Close()

	client := fake.NewClientset(newSecret(map[string][]byte{keyRegistrationToken: []byte(regToken)}))
	var logs bytes.Buffer
	reg := newRegistrar(t, client, srv.URL, &logs)

	identity, err := reg.EnsureIdentity(context.Background(), regToken)
	if err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	if identity.AgentToken != agentTokenValue || identity.ClusterID != "cl-42" || identity.SigningPublicKey != testSigningPublicKey {
		t.Errorf("returned identity = %+v", identity)
	}
	if got.KubeVersion != "v1.31.2" || got.AgentVersion != "test-version" || len(got.Nodes) != 1 {
		t.Errorf("sent body = %+v", got)
	}

	secret, err := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[keyAgentToken]) != agentTokenValue {
		t.Errorf("agentToken not stored in Secret")
	}
	if string(secret.Data[keyClusterID]) != "cl-42" {
		t.Errorf("clusterId not stored: %q", secret.Data[keyClusterID])
	}
	if string(secret.Data[keySigningPublicKey]) != testSigningPublicKey {
		t.Errorf("signing public key not stored: %q", secret.Data[keySigningPublicKey])
	}
	if _, present := secret.Data[keyRegistrationToken]; present {
		t.Errorf("registration token must be cleared from Secret")
	}
	assertNoToken(t, logs.String())
}

func TestEnsureRejectedWithout401Detail(t *testing.T) {
	var got registerRequest
	srv := platformOK(t, &got)
	defer srv.Close()

	client := fake.NewClientset(newSecret(map[string][]byte{keyRegistrationToken: []byte("wrong")}))
	var logs bytes.Buffer
	reg := newRegistrar(t, client, srv.URL, &logs)

	_, err := reg.Ensure(context.Background(), "wrong")
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("error = %v, want ErrRejected", err)
	}
	secret, _ := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if _, ok := secret.Data[keyAgentToken]; ok {
		t.Error("no agentToken must be stored after a refusal")
	}
	if string(secret.Data[keyRegistrationToken]) != "wrong" {
		t.Error("after a refusal, the Secret must not be modified")
	}
	assertNoToken(t, logs.String())
}

func TestEnsureTransientErrorIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := fake.NewClientset(newSecret(map[string][]byte{keyRegistrationToken: []byte(regToken)}))
	reg := newRegistrar(t, client, srv.URL, &bytes.Buffer{})

	_, err := reg.Ensure(context.Background(), regToken)
	if err == nil || errors.Is(err, ErrRejected) {
		t.Fatalf("error = %v, want a non-permanent transient error", err)
	}
}

// assertNoToken checks that no token appears in the captured logs.
func assertNoToken(t *testing.T, logs string) {
	t.Helper()
	for _, secret := range []string{regToken, agentTokenValue} {
		if strings.Contains(logs, secret) {
			t.Errorf("token present in logs: %s", logs)
		}
	}
}
