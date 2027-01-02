package bootstrap

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Règles de ressources du socle, identiques à celles qu'infra-ansible applique sur la plateforme :
// sous pression mémoire, les charges de l'utilisateur partent avant les services, et les services avant le socle.
const (
	// PriorityPlatform : classe du socle (Argo CD, Traefik, cert-manager, CNPG, Kyverno, Zitadel).
	PriorityPlatform = "devzone-platform"
	// PriorityServices : classe des services (Harbor, Nexus, GitLab, supervision, opérateur).
	PriorityServices = "devzone-services"
	// DefaultsLimitRange : valeurs par défaut des conteneurs qui ne déclarent rien.
	DefaultsLimitRange = "devzone-defaults"

	priorityPlatformValue = int64(100000)
	priorityServicesValue = int64(10000)
	mutatingPolicyCRD     = "mutatingpolicies.policies.kyverno.io"
)

// priorityClass construit une PriorityClass qui peut préempter les charges moins prioritaires.
func priorityClass(name string, value int64, description string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "scheduling.k8s.io/v1", "kind": "PriorityClass",
		"metadata":         map[string]any{"name": name},
		"value":            value,
		"preemptionPolicy": "PreemptLowerPriority",
		"globalDefault":    false,
		"description":      description,
	}}
}

// limitRange donne aux conteneurs muets une request (l'ordonnanceur voit leur mémoire) et une limite
// mémoire (une fuite est bornée). Pas de limite CPU : le CPU reste partagé.
func limitRange(namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "LimitRange",
		"metadata": map[string]any{"name": DefaultsLimitRange, "namespace": namespace},
		"spec": map[string]any{"limits": []any{map[string]any{
			"type":           "Container",
			"defaultRequest": map[string]any{"memory": "64Mi", "cpu": "50m"},
			"default":        map[string]any{"memory": "1Gi"},
		}}},
	}}
}

// priorityPolicy est la politique Kyverno qui donne une classe aux pods créés dans namespaces.
// Pourquoi priority et preemptionPolicy en plus du nom : l'API refuse un pod muté avec le nom seul.
func priorityPolicy(class string, value int64, namespaces []string) *unstructured.Unstructured {
	ns := make([]any, 0, len(namespaces))
	for _, n := range namespaces {
		ns = append(ns, n)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "policies.kyverno.io/v1", "kind": "MutatingPolicy",
		"metadata": map[string]any{"name": "priority-" + class},
		"spec": map[string]any{
			"failurePolicy": "Ignore",
			"evaluation":    map[string]any{"background": map[string]any{"enabled": false}},
			"autogen":       map[string]any{"podControllers": map[string]any{"controllers": []any{}}},
			"matchConstraints": map[string]any{
				"resourceRules": []any{map[string]any{
					"apiGroups": []any{""}, "apiVersions": []any{"v1"},
					"operations": []any{"CREATE"}, "resources": []any{"pods"},
				}},
				"namespaceSelector": map[string]any{"matchExpressions": []any{map[string]any{
					"key": "kubernetes.io/metadata.name", "operator": "In", "values": ns,
				}}},
			},
			"matchConditions": []any{map[string]any{
				"name":       "no-class",
				"expression": "!has(object.spec.priorityClassName) || object.spec.priorityClassName == ''",
			}},
			"mutations": []any{map[string]any{
				"patchType": "ApplyConfiguration",
				"applyConfiguration": map[string]any{"expression": fmt.Sprintf(
					"Object{spec: Object.spec{priorityClassName: '%s', priority: %d, preemptionPolicy: 'PreemptLowerPriority'}}",
					class, value)},
			}},
		},
	}}
}

// applyPriorityClasses crée les deux classes et les valeurs par défaut du namespace d'Argo CD.
func (in *Installer) applyPriorityClasses(ctx context.Context) error {
	for _, o := range []*unstructured.Unstructured{
		priorityClass(PriorityPlatform, priorityPlatformValue, "devzone base: evicted last"),
		priorityClass(PriorityServices, priorityServicesValue, "devzone services: evicted after the user's workloads"),
		limitRange(ArgoNamespace),
	} {
		if err := in.cluster.Apply(ctx, o); err != nil {
			return fmt.Errorf("resources %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	return nil
}

// prepareNamespace crée le namespace d'un module et y pose les valeurs par défaut, avant son Application.
func (in *Installer) prepareNamespace(ctx context.Context, m Module) error {
	if err := in.cluster.EnsureNamespace(ctx, m.Namespace); err != nil {
		return fmt.Errorf("namespace %s: %w", m.Namespace, err)
	}
	if err := in.cluster.Apply(ctx, limitRange(m.Namespace)); err != nil {
		return fmt.Errorf("limit range %s: %w", m.Namespace, err)
	}
	return nil
}

// applyPriorityPolicies attend Kyverno puis lui confie l'attribution des classes, si l'instruction l'installe.
func (in *Installer) applyPriorityPolicies(ctx context.Context, req Request) error {
	platform, services := []string{ArgoNamespace}, []string{}
	kyverno := false
	for _, m := range req.Modules {
		kyverno = kyverno || m.Name == "kyverno"
		if m.Platform {
			platform = append(platform, m.Namespace)
		} else {
			services = append(services, m.Namespace)
		}
	}
	if !kyverno {
		return nil
	}
	if err := in.waitCRDs(ctx, []string{mutatingPolicyCRD}, dependencyWait); err != nil {
		return err
	}
	policies := []*unstructured.Unstructured{priorityPolicy(PriorityPlatform, priorityPlatformValue, platform)}
	if len(services) > 0 {
		policies = append(policies, priorityPolicy(PriorityServices, priorityServicesValue, services))
	}
	for _, o := range policies {
		if err := in.applyCR(ctx, o); err != nil {
			return fmt.Errorf("priority policy %s: %w", o.GetName(), err)
		}
	}
	return nil
}

// singleInstance règle une base sans réplica. Pourquoi : CloudNativePG garde 512 Mo de journaux pour un réplica en
// retard ; sans réplica, ils ne font qu'occuper le disque et son cache, compté dans la mémoire du service. Ceux qu'une
// reprise après panne ou une sauvegarde demande sont gardés par d'autres règles.
func singleInstance() map[string]any {
	return map[string]any{"parameters": map[string]any{"wal_keep_size": "64MB"}}
}

// memoryRequest : mémoire demandée d'un composant, mesurée au repos, sans limite. Pourquoi : un pod qui ne demande rien est
// évincé en premier, et l'ordonnanceur croit sa place libre.
func memoryRequest(amount string) map[string]any {
	return map[string]any{"requests": map[string]any{"memory": amount}}
}
