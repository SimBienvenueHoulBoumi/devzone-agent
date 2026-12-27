package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Opérateur d'organisations : dépôt et image ; la version (versions.yaml) est le tag qui publie l'image.
const (
	operatorRepo      = "https://github.com/SimBienvenueHoulBoumi/devzone-org-operator.git"
	operatorImage     = "ghcr.io/simbienvenuehoulboumi/devzone-org-operator/operator"
	operatorNamespace = "devzone-system"
	// operatorSecret : jeton Zitadel de l'opérateur, clé « pat », lu par son déploiement.
	operatorSecret = "devzone-org-operator-zitadel"
	// operatorUser : compte machine Zitadel de l'opérateur, rôle d'instance en lecture seule.
	operatorUser = "devzone-org-operator"
	// zitadelInternalURL : service du chart Zitadel ; l'en-tête Host porte le domaine externe.
	zitadelInternalURL = "http://" + ZitadelService + ".zitadel.svc.cluster.local:8080"
	// zitadelAdminSecret : jeton du compte machine iam-admin, écrit par le chart Zitadel à sa première installation.
	zitadelAdminSecret = "iam-admin-pat"
	// operatorWait : premier démarrage de Zitadel (base, migration, compte iam-admin) ; reste sous runTimeout.
	operatorWait = 12 * time.Minute
)

// zitadelAPI : appel JSON à Zitadel ; status est le code HTTP de la réponse.
type zitadelAPI func(ctx context.Context, host, token, method, path string, in, out any) (status int, err error)

// newZitadelHTTP appelle Zitadel par son service interne (l'agent tourne dans le cluster).
func newZitadelHTTP() zitadelAPI {
	return newZitadelHTTPVia(func(context.Context) (string, error) { return zitadelInternalURL, nil }, func() {})
}

// newZitadelHTTPVia appelle Zitadel à l'adresse que donne base ; un échec de connexion appelle broken, qui
// permet de rouvrir l'accès (redirection de port depuis un poste) à l'appel suivant.
func newZitadelHTTPVia(base func(ctx context.Context) (string, error), broken func()) zitadelAPI {
	client := &http.Client{Timeout: 15 * time.Second}
	return func(ctx context.Context, host, token, method, path string, in, out any) (int, error) {
		url, err := base(ctx)
		if err != nil {
			return 0, err
		}
		var body io.Reader
		if in != nil {
			payload, err := json.Marshal(in)
			if err != nil {
				return 0, err
			}
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, url+path, body)
		if err != nil {
			return 0, err
		}
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			broken()
			return 0, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return resp.StatusCode, fmt.Errorf("zitadel: decode %s: %w", path, err)
			}
		}
		return resp.StatusCode, nil
	}
}

// operatorKustomize : image publiée au tag du module et adresses de Zitadel dans le cluster.
func operatorKustomize(req Request) map[string]any {
	patch := []map[string]any{{
		"op": "replace", "path": "/spec/template/spec/containers/0/args",
		"value": []string{"--zitadel-url=" + zitadelInternalURL, "--zitadel-host=" + req.Host("zitadel")},
	}}
	raw, _ := json.Marshal(patch)
	return map[string]any{
		"images": []any{"devzone-org-operator=" + operatorImage + ":" + pinned("devzone-org-operator")},
		"patches": []any{map[string]any{
			"target": map[string]any{"kind": "Deployment", "name": "devzone-org-operator"},
			"patch":  string(raw),
		}},
	}
}

// operatorChartValues : valeurs du chart de release de l'opérateur (installation depuis le registre) : même image
// et mêmes adresses de Zitadel que operatorKustomize.
func operatorChartValues(req Request) map[string]any {
	return map[string]any{
		"image":       req.Image(operatorImage + ":" + pinned("devzone-org-operator")),
		"zitadelUrl":  zitadelInternalURL,
		"zitadelHost": req.Host("zitadel"),
	}
}

var errZitadelNotReady = errors.New("zitadel not ready")

// operatorPrepare crée, une seule fois, le compte machine de l'opérateur (lecture seule sur l'instance) et range
// son jeton dans le Secret que lit l'opérateur. Zitadel vient d'être demandé à Argo CD : on attend son jeton
// d'administration puis son API, dans la limite de operatorWait.
func operatorPrepare(ctx context.Context, in *Installer, req Request) error {
	if err := in.cluster.EnsureNamespace(ctx, operatorNamespace); err != nil {
		return err
	}
	if _, found, err := in.cluster.GetSecret(ctx, operatorNamespace, operatorSecret); err != nil || found {
		return err
	}
	host := req.Host("zitadel")
	return in.withZitadelAdmin(ctx, func(adminToken string) error {
		token, err := in.operatorToken(ctx, host, adminToken)
		if err != nil {
			return err
		}
		_, err = in.ensureSecret(ctx, secretSpec{operatorNamespace, operatorSecret, "Opaque", fixed(map[string]string{"pat": token})})
		return err
	})
}

// withZitadelAdmin attend le jeton iam-admin-pat écrit par le chart Zitadel puis appelle f avec lui, jusqu'à
// son succès, dans la limite de operatorWait (premier démarrage de Zitadel).
func (in *Installer) withZitadelAdmin(ctx context.Context, f func(adminToken string) error) error {
	deadline := time.Now().Add(operatorWait)
	var lastErr error
	for {
		admin, found, err := in.cluster.GetSecret(ctx, "zitadel", zitadelAdminSecret)
		switch {
		case err != nil:
			lastErr = err
		case !found || admin["pat"] == "":
			lastErr = fmt.Errorf("%w: secret zitadel/%s absent", errZitadelNotReady, zitadelAdminSecret)
		default:
			if lastErr = f(admin["pat"]); lastErr == nil {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("zitadel: %w", lastErr)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		in.sleep(10 * time.Second)
	}
}

// zitadelCall : appel à Zitadel ; un code hors 200, 201 et ok est une erreur (Zitadel pas encore prêt).
func (in *Installer) zitadelCall(ctx context.Context, host, adminToken string) func(method, path string, body, out any, ok ...int) error {
	return func(method, path string, body, out any, ok ...int) error {
		status, err := in.zitadel(ctx, host, adminToken, method, path, body, out)
		if err != nil {
			return fmt.Errorf("%w: %s %s: %v", errZitadelNotReady, method, path, err)
		}
		for _, code := range append(ok, http.StatusOK, http.StatusCreated) {
			if status == code {
				return nil
			}
		}
		return fmt.Errorf("%w: %s %s: status %d", errZitadelNotReady, method, path, status)
	}
}

// operatorToken trouve ou crée le compte machine, lui donne IAM_OWNER_VIEWER et émet un jeton (PAT).
func (in *Installer) operatorToken(ctx context.Context, host, adminToken string) (string, error) {
	call := in.zitadelCall(ctx, host, adminToken)
	var found struct {
		Result []struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	search := map[string]any{"queries": []any{map[string]any{
		"userNameQuery": map[string]any{"userName": operatorUser, "method": "TEXT_QUERY_METHOD_EQUALS"},
	}}}
	if err := call(http.MethodPost, "/management/v1/users/_search", search, &found); err != nil {
		return "", err
	}
	var userID string
	if len(found.Result) > 0 {
		userID = found.Result[0].ID
	} else {
		var created struct {
			UserID string `json:"userId"`
		}
		machine := map[string]any{
			"userName": operatorUser, "name": operatorUser, "accessTokenType": "ACCESS_TOKEN_TYPE_BEARER",
			"description": "Organizations to cluster sync (read-only)",
		}
		if err := call(http.MethodPost, "/management/v1/users/machine", machine, &created); err != nil {
			return "", err
		}
		userID = created.UserID
	}
	if userID == "" {
		return "", fmt.Errorf("%w: no user id", errZitadelNotReady)
	}
	member := map[string]any{"userId": userID, "roles": []string{"IAM_OWNER_VIEWER"}}
	if err := call(http.MethodPost, "/admin/v1/members", member, nil, http.StatusConflict); err != nil {
		return "", err
	}
	var pat struct {
		Token string `json:"token"`
	}
	if err := call(http.MethodPost, "/management/v1/users/"+userID+"/pats", map[string]any{}, &pat); err != nil {
		return "", err
	}
	if pat.Token == "" {
		return "", fmt.Errorf("%w: empty token", errZitadelNotReady)
	}
	return pat.Token, nil
}
