// Package register échange le jeton d'enregistrement contre l'identité de
// l'agent (agentToken, clusterId) et range cette identité dans le Secret.
//
// Aucun jeton n'est journalisé : seuls le résultat et le clusterId le sont.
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
)

const (
	registerPath = "/api/agents/register"

	keyRegistrationToken = "registrationToken"
	keyAgentToken        = "agentToken"
	keyClusterID         = "clusterId"

	// maxResponseBytes borne la lecture de la réponse de la plateforme.
	maxResponseBytes = 1 << 20
)

var (
	// ErrRejected : la plateforme refuse le jeton (401, sans détail). Erreur
	// définitive : un nouvel essai avec le même jeton échouerait aussi.
	ErrRejected = errors.New("jeton d'enregistrement refusé par la plateforme")
	// ErrNoRegistrationToken : l'agent n'est pas enregistré et n'a aucun jeton.
	ErrNoRegistrationToken = errors.New("agent non enregistré et jeton d'enregistrement absent")
)

// SnapshotSource fournit l'état du cluster (implémenté par cluster.Collector).
type SnapshotSource interface {
	Snapshot(ctx context.Context) (cluster.Snapshot, error)
}

// Registrar porte les dépendances de l'enregistrement.
type Registrar struct {
	Secrets      v1.SecretInterface
	SecretName   string
	PlatformURL  string
	HTTP         *http.Client
	Collector    SnapshotSource
	AgentVersion string
	Logger       *slog.Logger
}

// registerRequest est le corps de POST /api/agents/register.
type registerRequest struct {
	Token        string         `json:"token"`
	KubeVersion  string         `json:"kubeVersion"`
	Nodes        []cluster.Node `json:"nodes"`
	AgentVersion string         `json:"agentVersion"`
}

// registerResponse est la réponse 201 de la plateforme.
type registerResponse struct {
	ClusterID  string `json:"clusterId"`
	AgentToken string `json:"agentToken"`
}

// Ensure garantit que l'agent possède une identité et retourne son agentToken.
//
// Si le Secret contient déjà agentToken, rien n'est échangé : le jeton
// d'enregistrement résiduel (reprise après interruption) est seulement effacé.
// Sinon, registrationToken est échangé, puis agentToken et clusterId sont
// rangés et registrationToken est effacé dans un seul Update.
func (r *Registrar) Ensure(ctx context.Context, registrationToken string) (string, error) {
	secret, err := r.Secrets.Get(ctx, r.SecretName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("lecture du Secret %s : %w", r.SecretName, err)
	}
	if existing := string(secret.Data[keyAgentToken]); existing != "" {
		if _, residuel := secret.Data[keyRegistrationToken]; residuel {
			if err := r.updateSecret(ctx, func(d map[string][]byte) {
				delete(d, keyRegistrationToken)
			}); err != nil {
				return "", fmt.Errorf("effacement du jeton d'enregistrement résiduel : %w", err)
			}
		}
		r.Logger.Info("agent déjà enregistré")
		return existing, nil
	}

	if registrationToken == "" {
		return "", ErrNoRegistrationToken
	}
	snap, err := r.Collector.Snapshot(ctx)
	if err != nil {
		return "", fmt.Errorf("collecte de l'état du cluster : %w", err)
	}
	res, err := r.exchange(ctx, registrationToken, snap)
	if err != nil {
		return "", err
	}
	if err := r.updateSecret(ctx, func(d map[string][]byte) {
		d[keyAgentToken] = []byte(res.AgentToken)
		d[keyClusterID] = []byte(res.ClusterID)
		delete(d, keyRegistrationToken)
	}); err != nil {
		return "", fmt.Errorf("rangement de l'identité dans le Secret : %w", err)
	}
	r.Logger.Info("agent enregistré", "clusterId", res.ClusterID)
	return res.AgentToken, nil
}

// exchange appelle POST /api/agents/register et valide la réponse.
func (r *Registrar) exchange(ctx context.Context, token string, snap cluster.Snapshot) (registerResponse, error) {
	body, err := json.Marshal(registerRequest{
		Token:        token,
		KubeVersion:  snap.KubeVersion,
		Nodes:        snap.Nodes,
		AgentVersion: r.AgentVersion,
	})
	if err != nil {
		return registerResponse{}, fmt.Errorf("encodage de la requête : %w", err)
	}
	endpoint, err := url.JoinPath(r.PlatformURL, registerPath)
	if err != nil {
		return registerResponse{}, fmt.Errorf("URL de la plateforme : %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return registerResponse{}, fmt.Errorf("construction de la requête : %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.HTTP.Do(req)
	if err != nil {
		return registerResponse{}, fmt.Errorf("appel de l'enregistrement : %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
	case http.StatusUnauthorized:
		return registerResponse{}, ErrRejected
	default:
		return registerResponse{}, fmt.Errorf("réponse inattendue de la plateforme : %s", resp.Status)
	}
	var out registerResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		return registerResponse{}, fmt.Errorf("décodage de la réponse : %w", err)
	}
	if out.AgentToken == "" || out.ClusterID == "" {
		return registerResponse{}, errors.New("réponse incomplète de la plateforme")
	}
	return out, nil
}

// updateSecret applique mutate au Secret puis l'enregistre par Update. Un
// conflit de version (resourceVersion) relance la lecture-modification-écriture.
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
