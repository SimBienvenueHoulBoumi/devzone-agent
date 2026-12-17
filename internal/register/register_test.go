package register

import (
	"bytes"
	"context"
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

// fakeSnapshot fournit un état de cluster fixe.
type fakeSnapshot struct{}

func (fakeSnapshot) Snapshot(context.Context) (cluster.Snapshot, error) {
	return cluster.Snapshot{KubeVersion: "v1.31.2", Nodes: []cluster.Node{{Name: "n1", Ready: true}}}, nil
}

// newSecret crée le Secret de l'agent avec les données données.
func newSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "devzone-agent", Namespace: testNS},
		Data:       data,
	}
}

// newRegistrar relie un Registrar au client fake, à la plateforme httptest et
// à un logger qui écrit dans logs.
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

// platformOK simule la plateforme : 201 si le jeton attendu est présenté.
func platformOK(t *testing.T, received *registerRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/agents/register" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(received); err != nil {
			http.Error(w, "corps invalide", http.StatusBadRequest)
			return
		}
		if received.Token != regToken {
			http.Error(w, "refusé", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"clusterId": "cl-42", "agentToken": agentTokenValue})
	}))
}

func TestEnsureRegistersAndStoresIdentity(t *testing.T) {
	var got registerRequest
	srv := platformOK(t, &got)
	defer srv.Close()

	client := fake.NewClientset(newSecret(map[string][]byte{keyRegistrationToken: []byte(regToken)}))
	var logs bytes.Buffer
	reg := newRegistrar(t, client, srv.URL, &logs)

	token, err := reg.Ensure(context.Background(), regToken)
	if err != nil {
		t.Fatalf("Ensure : %v", err)
	}
	if token != agentTokenValue {
		t.Errorf("agentToken retourné = %q", token)
	}
	if got.KubeVersion != "v1.31.2" || got.AgentVersion != "test-version" || len(got.Nodes) != 1 {
		t.Errorf("corps envoyé = %+v", got)
	}

	secret, err := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[keyAgentToken]) != agentTokenValue {
		t.Errorf("agentToken non rangé dans le Secret")
	}
	if string(secret.Data[keyClusterID]) != "cl-42" {
		t.Errorf("clusterId non rangé : %q", secret.Data[keyClusterID])
	}
	if _, present := secret.Data[keyRegistrationToken]; present {
		t.Errorf("le jeton d'enregistrement doit être effacé du Secret")
	}
	assertNoToken(t, logs.String())
}

func TestEnsureRejectedWithout401Detail(t *testing.T) {
	var got registerRequest
	srv := platformOK(t, &got)
	defer srv.Close()

	client := fake.NewClientset(newSecret(map[string][]byte{keyRegistrationToken: []byte("mauvais")}))
	var logs bytes.Buffer
	reg := newRegistrar(t, client, srv.URL, &logs)

	_, err := reg.Ensure(context.Background(), "mauvais")
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("erreur = %v, attendu ErrRejected", err)
	}
	secret, _ := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if _, ok := secret.Data[keyAgentToken]; ok {
		t.Error("aucun agentToken ne doit être rangé après un refus")
	}
	if string(secret.Data[keyRegistrationToken]) != "mauvais" {
		t.Error("après un refus, le Secret ne doit pas être modifié")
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
		t.Fatalf("erreur = %v, attendu une erreur transitoire non définitive", err)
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
		keyAgentToken: []byte(agentTokenValue),
		keyClusterID:  []byte("cl-42"),
	}))
	reg := newRegistrar(t, client, srv.URL, &bytes.Buffer{})

	token, err := reg.Ensure(context.Background(), "")
	if err != nil {
		t.Fatalf("Ensure : %v", err)
	}
	if token != agentTokenValue || calls != 0 {
		t.Errorf("token = %q, appels = %d ; attendu le jeton existant sans appel", token, calls)
	}
}

func TestEnsureClearsLeftoverRegistrationToken(t *testing.T) {
	client := fake.NewClientset(newSecret(map[string][]byte{
		keyAgentToken:        []byte(agentTokenValue),
		keyRegistrationToken: []byte(regToken),
	}))
	reg := newRegistrar(t, client, "http://unused", &bytes.Buffer{})

	if _, err := reg.Ensure(context.Background(), ""); err != nil {
		t.Fatalf("Ensure : %v", err)
	}
	secret, _ := client.CoreV1().Secrets(testNS).Get(context.Background(), "devzone-agent", metav1.GetOptions{})
	if _, present := secret.Data[keyRegistrationToken]; present {
		t.Error("le jeton résiduel doit être effacé")
	}
}

func TestEnsureWithoutAnyToken(t *testing.T) {
	client := fake.NewClientset(newSecret(map[string][]byte{}))
	reg := newRegistrar(t, client, "http://unused", &bytes.Buffer{})

	if _, err := reg.Ensure(context.Background(), ""); !errors.Is(err, ErrNoRegistrationToken) {
		t.Fatalf("erreur = %v, attendu ErrNoRegistrationToken", err)
	}
}

// assertNoToken vérifie qu'aucun jeton ne figure dans les journaux capturés.
func assertNoToken(t *testing.T, logs string) {
	t.Helper()
	for _, secret := range []string{regToken, agentTokenValue} {
		if strings.Contains(logs, secret) {
			t.Errorf("jeton présent dans les journaux : %s", logs)
		}
	}
}
