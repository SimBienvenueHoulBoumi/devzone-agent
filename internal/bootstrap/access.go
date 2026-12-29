package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// accessConfigMap : ce dont l'agent a besoin pour tenir les accès à jour entre deux installations (namespace argocd).
	accessConfigMap = "devzone-access"
	// accessInterval : délai au bout duquel un rôle donné ou retiré dans la console atteint les services.
	accessInterval = time.Minute
	// accessRetry : délai après un échec, pour les accessQuickRetries premiers.
	accessRetry        = 10 * time.Second
	accessQuickRetries = 30
	// gitlabProject : projet Zitadel de GitLab, distinct de celui de la plateforme.
	gitlabProject = "gitlab"
)

// saveAccess retient la demande dont KeepAccess a besoin ; écrit une fois l'accès d'un service préparé.
func (in *Installer) saveAccess(ctx context.Context, req Request) error {
	return in.cluster.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": accessConfigMap, "namespace": ArgoNamespace, "labels": map[string]any{ManagedLabel: "true"}},
		"data":     map[string]any{"domain": req.Domain, adoptionSSO: req.ssoNS(), adoptionZitadel: req.ZitadelService},
	}})
}

// KeepAccess applique aux services, toutes les accessInterval, les rôles donnés dans la console ; rend la main avec ctx.
// Une panne ne change rien : les accès en place restent, le passage suivant réessaie, plus tôt au début : un service qui
// vient de démarrer s'ouvre alors sans attendre une minute. allowed : opt-in du propriétaire.
func (in *Installer) KeepAccess(ctx context.Context, allowed func(context.Context) bool, logger *slog.Logger) {
	last, failures := "", 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(accessDelay(failures)):
		}
		if !allowed(ctx) {
			continue
		}
		msg := ""
		if err := in.SyncAccess(ctx); err != nil {
			msg = err.Error()
		}
		// Une même panne n'est journalisée qu'une fois.
		if msg != "" && msg != last {
			logger.Warn("service access not synchronised, retrying", "err", msg)
		} else if msg == "" && last != "" {
			logger.Info("service access synchronised again")
		}
		last = msg
		if failures++; msg == "" {
			failures = 0
		}
	}
}

// accessDelay : attente avant le passage suivant, après ce nombre d'échecs de suite.
func accessDelay(failures int) time.Duration {
	if failures > 0 && failures <= accessQuickRetries {
		return min(accessRetry, accessInterval)
	}
	return accessInterval
}

// SyncAccess garde arrêtés les services en veille, protège Nexus, puis applique une fois les rôles de la plateforme aux services installés.
func (in *Installer) SyncAccess(ctx context.Context) error {
	var hardening error
	if err := in.hardenNexus(ctx); err != nil {
		hardening = fmt.Errorf("nexus: %w", err)
	}
	return errors.Join(in.keepAsleep(ctx), hardening, in.syncRoles(ctx))
}

// syncRoles règle les accès des services placés derrière le SSO ; rien sans lui.
func (in *Installer) syncRoles(ctx context.Context) error {
	data, found, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, accessConfigMap)
	if err != nil || !found {
		return err
	}
	admin, found, err := in.cluster.GetSecret(ctx, "zitadel", zitadelAdminSecret)
	if err != nil || !found {
		return err
	}
	req := Request{Domain: data["domain"], SSONamespace: data[adoptionSSO], ZitadelService: data[adoptionZitadel]}
	in.setZitadelService(req.ZitadelService)
	call := in.zitadelCall(ctx, req.Host("zitadel"), admin["pat"])
	var errs []error
	if _, linked, err := in.cluster.GetSecret(ctx, gitlabNamespace, gitlabOIDCSecret); err != nil {
		errs = append(errs, err)
	} else if linked {
		if err := syncGitlabAccess(call); err != nil {
			errs = append(errs, fmt.Errorf("gitlab: %w", err))
		}
	}
	if _, linked, err := in.cluster.GetConfigMap(ctx, nexusNamespace, nexusLinked); err != nil {
		errs = append(errs, err)
	} else if awake, err := in.awake(ctx, "nexus"); err != nil {
		errs = append(errs, err)
	} else if linked && awake {
		if err := in.syncNexusFrom(ctx, call); err != nil {
			errs = append(errs, fmt.Errorf("nexus: %w", err))
		}
	}
	return errors.Join(errs...)
}

// syncNexusFrom lit les porteurs dans Zitadel puis règle Nexus ; une réponse douteuse de Zitadel ne change rien.
func (in *Installer) syncNexusFrom(ctx context.Context, call zitadelCaller) error {
	platformID, _, err := findProject(call, SSOProject)
	if err != nil {
		return err
	}
	if platformID == "" {
		return fmt.Errorf("%w: project missing", errZitadelNotReady)
	}
	grants, err := projectGrants(call, platformID)
	if err != nil {
		return err
	}
	return in.syncNexusAccess(ctx, grants)
}

// syncGitlabAccess fait refuser par Zitadel toute connexion à GitLab sans le rôle gitlab-user : projet dédié qui
// exige un rôle, où sont recopiés les porteurs du rôle du projet de la plateforme (réglés dans la console).
// Pourquoi dans Zitadel et pas seulement devant GitLab : GitLab accepte son retour de connexion sous plusieurs
// écritures de l'adresse (majuscules, %2F), qu'une règle de route ne couvre pas toutes.
func syncGitlabAccess(call zitadelCaller) error {
	platformID, _, err := findProject(call, SSOProject)
	if err != nil {
		return err
	}
	gitlabID, checked, err := findProject(call, gitlabProject)
	if err != nil {
		return err
	}
	if platformID == "" || gitlabID == "" {
		return fmt.Errorf("%w: project missing", errZitadelNotReady)
	}
	holders, err := projectGrants(call, platformID)
	if err != nil {
		return err
	}
	current, err := projectGrants(call, gitlabID)
	if err != nil {
		return err
	}
	if err := addMissingRoles(call, gitlabID, []serviceRole{gitlabRole}); err != nil {
		return err
	}
	if !checked {
		if err := call(http.MethodPut, "/management/v1/projects/"+gitlabID, map[string]any{
			"name": gitlabProject, "projectRoleAssertion": true, "projectRoleCheck": true,
		}, nil); err != nil {
			return err
		}
	}
	want := map[string]bool{}
	for _, g := range holders {
		if g.UserID != "" && g.active() && contains(g.RoleKeys, gitlabRole.Key) {
			want[g.UserID] = true
		}
	}
	for _, g := range current {
		if want[g.UserID] && contains(g.RoleKeys, gitlabRole.Key) {
			delete(want, g.UserID)
			continue
		}
		if err := call(http.MethodDelete, "/management/v1/users/"+g.UserID+"/grants/"+g.ID, nil, nil, http.StatusNotFound); err != nil {
			return err
		}
	}
	for userID := range want {
		if err := call(http.MethodPost, "/management/v1/users/"+userID+"/grants",
			map[string]any{"projectId": gitlabID, "roleKeys": []string{gitlabRole.Key}}, nil); err != nil {
			return err
		}
	}
	return nil
}

// findProject cherche un projet par son nom ; id vide s'il n'existe pas. roleCheck : Zitadel y exige un rôle.
func findProject(call zitadelCaller, name string) (id string, roleCheck bool, err error) {
	var found struct {
		Result []struct {
			ID        string `json:"id"`
			RoleCheck bool   `json:"projectRoleCheck"`
		} `json:"result"`
	}
	if err := call(http.MethodPost, "/management/v1/projects/_search", byName("nameQuery", name), &found); err != nil || len(found.Result) == 0 {
		return "", false, err
	}
	return found.Result[0].ID, found.Result[0].RoleCheck, nil
}
