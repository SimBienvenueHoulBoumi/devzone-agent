// Package register exchanges the registration token for the agent's identity
// (agentToken, clusterId, signingPublicKey) and stores this identity in the Secret.
//
// No token is ever logged: only the outcome and clusterId are.
package register

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
)

const (
	registerPath = "/api/agents/register"

	keyRegistrationToken = "registrationToken"
	keyAgentToken        = "agentToken"
	keyClusterID         = "clusterId"
	keySigningPublicKey  = "signingPublicKey"

	// maxResponseBytes bounds reading the platform response.
	maxResponseBytes = 1 << 20
)

var (
	// ErrRejected: the platform refuses the token (401, no detail). Permanent
	// error: a new attempt with the same token would fail too.
	ErrRejected = errors.New("registration token rejected by the platform")
	// ErrNoRegistrationToken: the agent is not registered and has no token.
	ErrNoRegistrationToken = errors.New("agent not registered and no registration token")
	// ErrInvalidSigningKey: the platform did not provide a valid signing public key.
	ErrInvalidSigningKey = errors.New("missing or invalid signing public key")
)

// SnapshotSource provides the cluster state (implemented by cluster.Collector).
type SnapshotSource interface {
	Snapshot(ctx context.Context) (cluster.Snapshot, error)
}

// Registrar carries the registration dependencies.
type Registrar struct {
	Secrets      v1.SecretInterface
	SecretName   string
	PlatformURL  string
	HTTP         *http.Client
	Collector    SnapshotSource
	AgentVersion string
	Logger       *slog.Logger
}

// registerRequest is the body of POST /api/agents/register.
type registerRequest struct {
	Token        string         `json:"token"`
	KubeVersion  string         `json:"kubeVersion"`
	Nodes        []cluster.Node `json:"nodes"`
	AgentVersion string         `json:"agentVersion"`
}

// registerResponse is the platform's 201 response.
type registerResponse struct {
	ClusterID        string `json:"clusterId"`
	AgentToken       string `json:"agentToken"`
	SigningPublicKey string `json:"signingPublicKey"`
}

// Identity is the agent identity stored in its Secret.
type Identity struct {
	AgentToken       string
	ClusterID        string
	SigningPublicKey string
}

// Ensure guarantees the agent has an identity and returns its agentToken.
// Kept for phase 1 callers; main uses EnsureIdentity to also get the public key.
func (r *Registrar) Ensure(ctx context.Context, registrationToken string) (string, error) {
	identity, err := r.EnsureIdentity(ctx, registrationToken)
	if err != nil {
		return "", err
	}
	return identity.AgentToken, nil
}

// EnsureIdentity guarantees the agent has an identity and returns agentToken, clusterId and the public key.
//
// If the Secret already contains agentToken, nothing is exchanged: only a leftover
// registration token (recovery after interruption) is cleared.
// Otherwise registrationToken is exchanged, then agentToken, clusterId and
// signingPublicKey are stored and registrationToken is cleared in a single Update.
func (r *Registrar) EnsureIdentity(ctx context.Context, registrationToken string) (Identity, error) {
	secret, err := r.Secrets.Get(ctx, r.SecretName, metav1.GetOptions{})
	if err != nil {
		return Identity{}, fmt.Errorf("read Secret %s: %w", r.SecretName, err)
	}
	if existing := string(secret.Data[keyAgentToken]); existing != "" {
		if _, leftover := secret.Data[keyRegistrationToken]; leftover {
			if err := r.updateSecret(ctx, func(d map[string][]byte) {
				delete(d, keyRegistrationToken)
			}); err != nil {
				return Identity{}, fmt.Errorf("clear leftover registration token: %w", err)
			}
		}
		signingPublicKey := string(secret.Data[keySigningPublicKey])
		if signingPublicKey != "" {
			if _, err := instruction.ParsePublicKey(signingPublicKey); err != nil {
				return Identity{}, ErrInvalidSigningKey
			}
		}
		r.Logger.Info("agent already registered")
		return Identity{
			AgentToken:       existing,
			ClusterID:        string(secret.Data[keyClusterID]),
			SigningPublicKey: signingPublicKey,
		}, nil
	}

	if registrationToken == "" {
		return Identity{}, ErrNoRegistrationToken
	}
	snap, err := r.Collector.Snapshot(ctx)
	if err != nil {
		return Identity{}, fmt.Errorf("collect cluster state: %w", err)
	}
	res, err := r.exchange(ctx, registrationToken, snap)
	if err != nil {
		return Identity{}, err
	}
	if err := r.updateSecret(ctx, func(d map[string][]byte) {
		d[keyAgentToken] = []byte(res.AgentToken)
		d[keyClusterID] = []byte(res.ClusterID)
		d[keySigningPublicKey] = []byte(res.SigningPublicKey)
		delete(d, keyRegistrationToken)
	}); err != nil {
		return Identity{}, fmt.Errorf("store identity in Secret: %w", err)
	}
	r.Logger.Info("agent registered", "clusterId", res.ClusterID)
	return Identity{
		AgentToken:       res.AgentToken,
		ClusterID:        res.ClusterID,
		SigningPublicKey: res.SigningPublicKey,
	}, nil
}

// exchange calls POST /api/agents/register and validates the response.
func (r *Registrar) exchange(ctx context.Context, token string, snap cluster.Snapshot) (registerResponse, error) {
	body, err := json.Marshal(registerRequest{
		Token:        token,
		KubeVersion:  snap.KubeVersion,
		Nodes:        snap.Nodes,
		AgentVersion: r.AgentVersion,
	})
	if err != nil {
		return registerResponse{}, fmt.Errorf("encode request: %w", err)
	}
	endpoint, err := url.JoinPath(r.PlatformURL, registerPath)
	if err != nil {
		return registerResponse{}, fmt.Errorf("platform URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return registerResponse{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.HTTP.Do(req)
	if err != nil {
		return registerResponse{}, fmt.Errorf("call registration: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
	case http.StatusUnauthorized:
		return registerResponse{}, ErrRejected
	default:
		return registerResponse{}, fmt.Errorf("unexpected platform response: %s", resp.Status)
	}
	var out registerResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		return registerResponse{}, fmt.Errorf("decode response: %w", err)
	}
	if out.AgentToken == "" || out.ClusterID == "" {
		return registerResponse{}, errors.New("incomplete platform response")
	}
	if _, err := instruction.ParsePublicKey(out.SigningPublicKey); err != nil {
		return registerResponse{}, ErrInvalidSigningKey
	}
	return out, nil
}

// updateSecret applies mutate to the Secret then saves it through Update. A
// version conflict (resourceVersion) retries the read-modify-write cycle.
func (r *Registrar) updateSecret(ctx context.Context, mutate func(map[string][]byte)) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		secret, err := r.Secrets.Get(ctx, r.SecretName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		mutate(secret.Data)
		_, err = r.Secrets.Update(ctx, secret, metav1.UpdateOptions{})
		return err
	})
}
