package bootstrap

import (
	"context"
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// adoptionConfigMap : ce que le propriétaire a fait adopter à devzonectl, relu par l'agent (namespace argocd).
	adoptionConfigMap = "devzone-adoption"
	// clés de adoptionConfigMap.
	adoptionIssuer, adoptionSSO, adoptionZitadel = "clusterIssuer", "ssoNamespace", "zitadelService"
	adoptionIngress                              = "internalIngress"
)

// resolveAdoption complète la demande avec l'installation adoptée (émetteur, SSO, Zitadel).
// Demande du propriétaire (devzonectl, SSONamespace rempli) : ses choix sont enregistrés dans le cluster.
// Demande signée : ils y sont relus. Pourquoi : un module ajouté plus tard depuis la console doit suivre la même
// autorité et le même SSO, qu'une instruction signée n'a pas le droit de choisir.
func (in *Installer) resolveAdoption(ctx context.Context, req Request) (Request, error) {
	if req.SSONamespace != "" {
		err := in.cluster.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": adoptionConfigMap, "namespace": ArgoNamespace, "labels": map[string]any{ManagedLabel: "true"}},
			"data": map[string]any{
				adoptionIssuer: req.ClusterIssuer, adoptionSSO: req.SSONamespace, adoptionZitadel: req.ZitadelService,
				adoptionIngress: strconv.FormatBool(req.InternalIngress),
			},
		}})
		if err != nil {
			return req, fmt.Errorf("adoption: %w", err)
		}
		return req, nil
	}
	data, found, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, adoptionConfigMap)
	if err != nil {
		// Pourquoi s'arrêter : continuer signerait les certificats avec une autre autorité que celle de Zitadel.
		return req, fmt.Errorf("adoption: %w", err)
	}
	if !found {
		return req, nil
	}
	req.SSONamespace, req.ZitadelService = data[adoptionSSO], data[adoptionZitadel]
	req.InternalIngress = data[adoptionIngress] == "true"
	if issuer := data[adoptionIssuer]; issuer != "" {
		req.Issuer, req.ClusterIssuer = "", issuer
	}
	return req, nil
}

// ssoAdopted : le SSO du propriétaire est utilisé ; le module sso n'est pas installé à côté.
func (r Request) ssoAdopted() bool {
	return r.SSONamespace != "" && r.SSONamespace != ssoNamespace
}

// zitadelURL : adresse interne de Zitadel, installé par devzone ou adopté.
func (r Request) zitadelURL() string { return zitadelServiceURL(r.ZitadelService) }

func zitadelServiceURL(service string) string {
	if service == "" {
		service = ZitadelService
	}
	return "http://" + service + ".zitadel.svc.cluster.local:8080"
}
