package bootstrap

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/util/retry"
)

const (
	// InstallerServiceAccount : compte créé seulement par « devzonectl agent install --allow-bootstrap ».
	InstallerServiceAccount = "devzone-installer"
	allowedCacheFor         = time.Minute
)

var (
	crdResource          = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	appResource          = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	deploymentResource   = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	statefulSetResource  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	secretResource       = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	ingressResource      = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
	configMapResource    = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	serviceResource      = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	namespaceResource    = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	databaseResource     = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	claimResource        = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	podResource          = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	jobResource          = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	middlewareResource   = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "middlewares"}
	ingressRouteResource = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}
	podMetricsResource   = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
	nodeResource         = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	nodeMetricsResource  = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}
)

// Kube est le Cluster réel : il agit sous le compte devzone-installer, par impersonation.
type Kube struct {
	dyn    dynamic.Interface
	mapper *restmapper.DeferredDiscoveryRESTMapper
}

// NewKube prépare les clients impersonant devzone-installer du namespace agentNamespace.
// Sans l'opt-in, l'API refuse l'impersonation : rien ne peut être écrit.
func NewKube(cfg *rest.Config, agentNamespace string) (*Kube, error) {
	imp := InstallerConfig(cfg, agentNamespace)
	dyn, err := dynamic.NewForConfig(imp)
	if err != nil {
		return nil, err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(imp)
	if err != nil {
		return nil, err
	}
	return &Kube{dyn: dyn, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco))}, nil
}

// InstallerConfig renvoie la configuration qui agit sous devzone-installer, par impersonation.
func InstallerConfig(cfg *rest.Config, agentNamespace string) *rest.Config {
	imp := rest.CopyConfig(cfg)
	imp.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", agentNamespace, InstallerServiceAccount),
	}
	return imp
}

// NewOwnerKube prépare les clients avec les droits du kubeconfig lui-même, sans impersonation : réservé à
// devzonectl console install, lancé par l'administrateur du cluster sur son poste (aucun agent n'existe encore).
func NewOwnerKube(cfg *rest.Config) (*Kube, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Kube{dyn: dyn, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco))}, nil
}

// Modules lit l'état des Applications créées par devzone (étiquette ModuleLabel) ; sans Argo CD, la liste est vide.
func (k *Kube) Modules(ctx context.Context) ([]ModuleStatus, error) {
	list, err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{LabelSelector: ModuleLabel})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]ModuleStatus, 0, len(list.Items))
	for _, app := range list.Items {
		sync, _, _ := unstructured.NestedString(app.Object, "status", "sync", "status")
		health, _, _ := unstructured.NestedString(app.Object, "status", "health", "status")
		out = append(out, ModuleStatus{Name: app.GetLabels()[ModuleLabel], Sync: sync, Health: health, URL: moduleURL(app.Object)})
	}
	return out, nil
}

// DeploymentReady indique si le Deployment a toutes ses répliques prêtes dans sa dernière génération.
func (k *Kube) DeploymentReady(ctx context.Context, namespace, name string) (bool, error) {
	d, err := k.dyn.Resource(deploymentResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	want, found, _ := unstructured.NestedInt64(d.Object, "spec", "replicas")
	if !found {
		want = 1
	}
	gen := d.GetGeneration()
	observed, _, _ := unstructured.NestedInt64(d.Object, "status", "observedGeneration")
	ready, _, _ := unstructured.NestedInt64(d.Object, "status", "readyReplicas")
	updated, _, _ := unstructured.NestedInt64(d.Object, "status", "updatedReplicas")
	return observed >= gen && ready >= want && updated >= want, nil
}

// EnsureNamespace applique le namespace.
func (k *Kube) EnsureNamespace(ctx context.Context, name string) error {
	return k.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name},
	}})
}

// Apply applique l'objet côté serveur ; la découverte est relue si le type vient d'apparaître (CRD).
func (k *Kube) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	return k.ApplyAs(ctx, FieldManager, obj)
}

// ApplyAs applique l'objet côté serveur sous le gestionnaire de champs donné.
func (k *Kube) ApplyAs(ctx context.Context, manager string, obj *unstructured.Unstructured) error {
	gvk := obj.GroupVersionKind()
	mapping, err := k.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		k.mapper.Reset()
		mapping, err = k.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	}
	if err != nil {
		return err
	}
	var ri dynamic.ResourceInterface = k.dyn.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		ri = k.dyn.Resource(mapping.Resource).Namespace(obj.GetNamespace())
	}
	_, err = ri.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: manager, Force: true})
	return err
}

// CRDEstablished indique si la CRD est établie et son type annoncé par l'API.
// Pourquoi les deux : l'API n'annonce un nouveau type que quelques secondes après l'avoir établi, et un objet de ce
// type est refusé d'ici là (« no matches for kind »).
func (k *Kube) CRDEstablished(ctx context.Context, name string) (bool, error) {
	crd, err := k.dyn.Resource(crdResource).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	conds, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Established" && m["status"] == "True" {
			group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
			kind, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "kind")
			return k.served(schema.GroupKind{Group: group, Kind: kind})
		}
	}
	return false, nil
}

// served indique si l'API annonce ce type ; la découverte est relue s'il est inconnu.
func (k *Kube) served(kind schema.GroupKind) (bool, error) {
	_, err := k.mapper.RESTMapping(kind)
	if meta.IsNoMatchError(err) {
		k.mapper.Reset()
		_, err = k.mapper.RESTMapping(kind)
	}
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return err == nil, err
}

// GetSecret lit un Secret et décode ses données ; absent, found est faux.
func (k *Kube) GetSecret(ctx context.Context, namespace, name string) (map[string]string, bool, error) {
	obj, err := k.dyn.Resource(secretResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	raw, _, _ := unstructured.NestedStringMap(obj.Object, "data")
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, false, fmt.Errorf("secret %s/%s: key %s not base64", namespace, name, key)
		}
		out[key] = string(decoded)
	}
	return out, true, nil
}

// IngressMiddlewares lit l'annotation des middlewares Traefik d'un Ingress.
func (k *Kube) IngressMiddlewares(ctx context.Context, namespace, name string) (string, error) {
	obj, err := k.dyn.Resource(ingressResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return obj.GetAnnotations()["traefik.ingress.kubernetes.io/router.middlewares"], nil
}

// GetConfigMap lit les données texte d'une ConfigMap ; absente, found est faux.
func (k *Kube) GetConfigMap(ctx context.Context, namespace, name string) (map[string]string, bool, error) {
	obj, err := k.dyn.Resource(configMapResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	data, _, err := unstructured.NestedStringMap(obj.Object, "data")
	return data, err == nil, err
}

// CreateSecret crée le Secret (Create, jamais Apply : un Secret existant n'est pas réécrit).
func (k *Kube) CreateSecret(ctx context.Context, obj *unstructured.Unstructured) error {
	_, err := k.dyn.Resource(secretResource).Namespace(obj.GetNamespace()).Create(ctx, obj, metav1.CreateOptions{FieldManager: FieldManager})
	return err
}

// ServiceIP lit spec.clusterIP du Service ; absent, l'adresse est vide (pas une erreur).
func (k *Kube) ServiceIP(ctx context.Context, namespace, name string) (string, error) {
	obj, err := k.dyn.Resource(serviceResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	ip, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterIP")
	if ip == "None" {
		return "", nil
	}
	return ip, nil
}

// HelmReleasePresent cherche dans le namespace une release Helm déployée du chart ; vide, de n'importe quel chart.
// Argo CD rend les charts sans créer ces Secrets : seule une installation Helm hors devzone les laisse.
func (k *Kube) HelmReleasePresent(ctx context.Context, namespace, chart string) (bool, error) {
	list, err := k.dyn.Resource(secretResource).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "owner=helm,status=deployed",
	})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(list.Items, func(s unstructured.Unstructured) bool {
		if chart == "" {
			return true
		}
		encoded, _, _ := unstructured.NestedString(s.Object, "data", "release")
		name, err := releaseChart(encoded)
		// Release illisible : le module est tenu pour présent, plutôt que d'en installer un second à côté.
		return err != nil || name == chart
	}), nil
}

// maxRelease borne une release décompressée ; un Secret ne dépasse pas 1 Mio.
const maxRelease = 32 << 20

// releaseChart lit le nom du chart dans le Secret d'une release Helm : base64 de Kubernetes, puis base64 et gzip de Helm.
func releaseChart(encoded string) (string, error) {
	inner, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	packed, err := base64.StdEncoding.DecodeString(string(inner))
	if err != nil {
		return "", err
	}
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return "", err
	}
	var release struct {
		Chart struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"chart"`
	}
	if err := json.NewDecoder(io.LimitReader(zr, maxRelease)).Decode(&release); err != nil {
		return "", err
	}
	if release.Chart.Metadata.Name == "" {
		return "", errors.New("release without a chart name")
	}
	return release.Chart.Metadata.Name, nil
}

// ApplicationAsleep lit la trace de veille d'une Application ; absente ou en suppression, found est faux.
func (k *Kube) ApplicationAsleep(ctx context.Context, name string) (asleep, found bool, err error) {
	app, err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return isAsleep(app), app.GetDeletionTimestamp() == nil, nil
}

// WakesOnVisit indique si une visite réveille cette Application en veille ; absente, non.
func (k *Kube) WakesOnVisit(ctx context.Context, name string) (bool, error) {
	app, err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return wakesOnVisit(app), nil
}

// EnsureSyncOption ajoute une option de synchronisation à l'Application si elle manque.
func (k *Kube) EnsureSyncOption(ctx context.Context, name, option string) error {
	client := k.dyn.Resource(appResource).Namespace(ArgoNamespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		app, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		options, _, err := unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions")
		if err != nil || slices.Contains(options, option) {
			return err
		}
		if err := unstructured.SetNestedStringSlice(app.Object, append(options, option), "spec", "syncPolicy", "syncOptions"); err != nil {
			return err
		}
		_, err = client.Update(ctx, app, metav1.UpdateOptions{FieldManager: FieldManager})
		return err
	})
}

// ScaleStatefulSet règle le nombre de répliques ; sans effet si la charge est absente ou déjà réglée.
func (k *Kube) ScaleStatefulSet(ctx context.Context, namespace, name string, replicas int64) error {
	client := k.dyn.Resource(statefulSetResource).Namespace(namespace)
	sts, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if n, found, _ := unstructured.NestedInt64(sts.Object, "spec", "replicas"); found && n == replicas {
		return nil
	}
	_, err = client.Patch(ctx, name, types.MergePatchType, fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, replicas), metav1.PatchOptions{FieldManager: StandbyFieldManager})
	return err
}

// DeleteSecret supprime un Secret ; NotFound est ignoré (idempotent).
func (k *Kube) DeleteSecret(ctx context.Context, namespace, name string) error {
	err := k.dyn.Resource(secretResource).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// DeleteNamespace demande la suppression du namespace ; gone est vrai quand il n'existe plus.
func (k *Kube) DeleteNamespace(ctx context.Context, name string) (bool, error) {
	client := k.dyn.Resource(namespaceResource)
	ns, err := client.Get(ctx, name, metav1.GetOptions{})
	if err == nil && ns.GetDeletionTimestamp() == nil {
		err = client.Delete(ctx, name, metav1.DeleteOptions{})
	}
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// hibernationAnnotation : CloudNativePG arrête la base et garde ses volumes tant qu'elle vaut « on ».
const hibernationAnnotation = "cnpg.io/hibernation"

// HibernateDatabase arrête ou relance une base CloudNativePG ; n'écrit que si son état change.
func (k *Kube) HibernateDatabase(ctx context.Context, namespace, name string, on bool) error {
	client := k.dyn.Resource(databaseResource).Namespace(namespace)
	db, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil || (db.GetAnnotations()[hibernationAnnotation] == "on") == on {
		return err
	}
	value := "off"
	if on {
		value = "on"
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, hibernationAnnotation, value)
	_, err = client.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: StandbyFieldManager})
	return err
}

// ApplicationSource lit spec.source ; absente ou en suppression, found est faux.
func (k *Kube) ApplicationSource(ctx context.Context, name string) (map[string]any, bool, error) {
	app, err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, false, nil
	}
	if err != nil || app.GetDeletionTimestamp() != nil {
		return nil, false, err
	}
	source, _, err := unstructured.NestedMap(app.Object, "spec", "source")
	return source, err == nil, err
}

// ApplicationsIn nomme les Applications dont la destination est le namespace.
func (k *Kube) ApplicationsIn(ctx context.Context, namespace string) ([]string, error) {
	list, err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, app := range list.Items {
		if ns, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace"); ns == namespace {
			out = append(out, app.GetName())
		}
	}
	return out, nil
}

// ApplyReport applique l'objet et indique si le cluster en a été changé.
func (k *Kube) ApplyReport(ctx context.Context, obj *unstructured.Unstructured) (bool, error) {
	before, err := k.revision(ctx, obj)
	if err != nil {
		return false, err
	}
	if err := k.Apply(ctx, obj); err != nil {
		return false, err
	}
	after, err := k.revision(ctx, obj)
	return before != after, err
}

// revision : génération de l'objet, qui ignore son état ; à défaut (Secret, ConfigMap), sa version. Vide s'il est absent.
func (k *Kube) revision(ctx context.Context, obj *unstructured.Unstructured) (string, error) {
	gvk := obj.GroupVersionKind()
	mapping, err := k.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var ri dynamic.ResourceInterface = k.dyn.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		ri = k.dyn.Resource(mapping.Resource).Namespace(obj.GetNamespace())
	}
	got, err := ri.Get(ctx, obj.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if g := got.GetGeneration(); g != 0 {
		return fmt.Sprintf("%s generation %d", got.GetUID(), g), nil
	}
	return fmt.Sprintf("%s version %s", got.GetUID(), got.GetResourceVersion()), nil
}

// DeleteApplication supprime l'Application en premier plan ; NotFound est ignoré (idempotent).
func (k *Kube) DeleteApplication(ctx context.Context, name string) error {
	policy := metav1.DeletePropagationForeground
	err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &policy})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// DeleteMiddleware supprime un Middleware Traefik ; NotFound est ignoré (idempotent).
func (k *Kube) DeleteMiddleware(ctx context.Context, namespace, name string) error {
	err := k.dyn.Resource(middlewareResource).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// DeleteIngressRoute supprime une IngressRoute Traefik ; NotFound est ignoré (idempotent).
func (k *Kube) DeleteIngressRoute(ctx context.Context, namespace, name string) error {
	err := k.dyn.Resource(ingressRouteResource).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// SyncExternal : état de synchronisation d'un module installé hors devzone (pas d'Application Argo CD).
const SyncExternal = "External"

// ModuleStatus : état d'un module, lu dans son Application Argo CD.
type ModuleStatus struct {
	Name   string `json:"name"`
	Sync   string `json:"sync"`
	Health string `json:"health"`
	// Message : cause d'un module qui n'est pas sain (message de santé d'Argo CD ou première ressource en
	// échec), ou avertissement d'un module sain mais incomplet (sans connexion unique) ; au plus
	// maxModuleMessage caractères, vide sans rien à signaler.
	Message string `json:"message,omitempty"`
	// URL : adresse publique du module (première adresse https qu'Argo CD tire de ses Ingress) ; vide sans Ingress.
	URL string `json:"url,omitempty"`
	// Asleep : module en veille, arrêté à la demande d'un administrateur. CanSleep : il peut l'être.
	Asleep   bool `json:"asleep,omitempty"`
	CanSleep bool `json:"canSleep,omitempty"`
	// WakesOnVisit : en veille parce qu'il ne servait pas ; absent, seul un administrateur le réveille.
	WakesOnVisit bool `json:"wakesOnVisit,omitempty"`
	// Memory : mémoire utilisée, en octets. IdleSince : aucune activité vue depuis (RFC 3339) ; absente, pas encore mesurée.
	Memory    int64  `json:"memory,omitempty"`
	IdleSince string `json:"idleSince,omitempty"`
	// IdleAfter : délai sans activité avant la veille, en secondes ; zéro, jamais ; absent, réglage inconnu de l'agent.
	IdleAfter *int64 `json:"idleAfter,omitempty"`
	// Automatic : personne n'a réglé ce service, il suit la gestion automatique de la mémoire.
	Automatic bool `json:"automatic,omitempty"`
	// Economy : mode économe choisi ; CanEconomize : le service en a un.
	Economy      bool `json:"economy,omitempty"`
	CanEconomize bool `json:"canEconomize,omitempty"`
	// Removing : module en cours de retrait, ou dont les données s'effacent. Erasable : ses données peuvent être effacées.
	Removing bool `json:"removing,omitempty"`
	Erasable bool `json:"erasable,omitempty"`
	// Attention : l'agent ne peut pas remettre seul ce module en état ; Message dit pourquoi, la console ouvre une alerte.
	Attention bool `json:"attention,omitempty"`
	// Version : celle du service en place ; Available : la plus récente à installer, s'il y en a une ;
	// Security : elle corrige une faille publiée. Vides pour les autres modules.
	Version   string `json:"version,omitempty"`
	Available string `json:"available,omitempty"`
	// Choices : toutes les versions essayées installables par-dessus celle en place, Available la première.
	Choices  []string `json:"choices,omitempty"`
	Security bool     `json:"security,omitempty"`
	// Update : dernière mise à jour, tant qu'elle avance ou si elle a échoué. Previous : version à laquelle revenir.
	Update   *UpdateStatus `json:"update,omitempty"`
	Previous string        `json:"previous,omitempty"`
}

// moduleURL : première adresse https de status.summary.externalURLs, au plus maxModuleURL caractères.
func moduleURL(app map[string]any) string {
	urls, _, _ := unstructured.NestedStringSlice(app, "status", "summary", "externalURLs")
	for _, u := range urls {
		if strings.HasPrefix(u, "https://") && len(u) <= maxModuleURL {
			return u
		}
	}
	return ""
}

// maxModuleURL borne l'adresse rapportée (la console refuse une adresse plus longue).
const maxModuleURL = 2048

// maxModuleMessage borne la cause rapportée (la console refuse un texte plus long).
const maxModuleMessage = 200

// Status : état du socle rapporté dans chaque message de vie.
type Status struct {
	// Allowed : le propriétaire du cluster a accepté le bootstrap (--allow-bootstrap).
	Allowed bool           `json:"allowed"`
	Phase   string         `json:"phase"`
	Error   string         `json:"error,omitempty"`
	Modules []ModuleStatus `json:"modules"`
	// Catalog : description de chaque module, seule source de la console.
	Catalog []Description `json:"catalog,omitempty"`
	// Domain : domaine des services en place ; une installation ne peut plus en changer.
	Domain string `json:"domain,omitempty"`
	// Memory : mémoire du cluster et gestion choisie ; absente, pas encore lue.
	Memory *MemoryStatus `json:"memory,omitempty"`
}

// Reporter lit l'état du socle avec le compte de l'agent (lecture seule) et la phase de l'Installer.
type Reporter struct {
	kube      kubernetes.Interface
	dyn       dynamic.Interface
	namespace string
	installer *Installer

	mu        sync.Mutex
	allowed   bool
	checkedAt time.Time
	now       func() time.Time
}

// NewReporter retourne un Reporter ; installer peut être nil (bootstrap jamais lancé dans ce processus).
func NewReporter(kube kubernetes.Interface, dyn dynamic.Interface, agentNamespace string, installer *Installer) *Reporter {
	return &Reporter{kube: kube, dyn: dyn, namespace: agentNamespace, installer: installer, now: time.Now}
}

// Allowed vérifie (au plus une fois par minute) que l'agent peut impersonner devzone-installer.
func (r *Reporter) Allowed(ctx context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.checkedAt.IsZero() && r.now().Sub(r.checkedAt) < allowedCacheFor {
		return r.allowed
	}
	review, err := r.kube.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
			Verb: "impersonate", Resource: "serviceaccounts", Namespace: r.namespace, Name: InstallerServiceAccount,
		}},
	}, metav1.CreateOptions{})
	r.allowed = err == nil && review.Status.Allowed
	r.checkedAt = r.now()
	return r.allowed
}

// Status renvoie l'état du socle : opt-in, phase, et état des Applications créées par l'agent.
// Sans Argo CD (pas encore installé), la liste des modules est vide.
func (r *Reporter) Status(ctx context.Context) *Status {
	st := &Status{Allowed: r.Allowed(ctx), Modules: []ModuleStatus{}, Catalog: descriptions}
	var external, requested []string
	var warnings, notices map[string]string
	var erasing []string
	updates := map[string]serviceUpdate{}
	if r.installer != nil {
		updates = r.installer.serviceUpdates()
		st.Phase, st.Error, requested = r.installer.State()
		external = r.installer.External()
		warnings = r.installer.Warnings()
		notices, erasing = r.installer.serviceState()
		st.Memory = r.installer.memoryStatus()
		r.installer.mu.Lock()
		st.Domain = r.installer.domain
		r.installer.mu.Unlock()
	}
	running := st.Phase == PhaseInstalling || st.Phase == PhaseApplying
	// Modules installés hors devzone : présents, sans Application ; ajoutés à toute liste, même sans Argo CD.
	// Pendant une installation, les modules demandés pas encore commencés suivent, sans état (en attente).
	defer func() {
		seen := map[string]bool{}
		for _, m := range st.Modules {
			seen[m.Name] = true
		}
		for _, name := range external {
			if !seen[name] {
				seen[name] = true
				st.Modules = append(st.Modules, ModuleStatus{Name: name, Sync: SyncExternal, Health: "Healthy"})
			}
		}
		// Données en cours d'effacement : le module reste visible jusqu'à la fin.
		for _, name := range erasing {
			if !seen[name] {
				seen[name] = true
				st.Modules = append(st.Modules, ModuleStatus{Name: name, Removing: true, Erasable: true})
			}
		}
		if !running {
			return
		}
		for _, name := range requested {
			if !seen[name] {
				seen[name] = true
				st.Modules = append(st.Modules, ModuleStatus{Name: name})
			}
		}
	}()
	list, err := r.dyn.Resource(appResource).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{LabelSelector: ModuleLabel})
	if err != nil {
		if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) && !apierrors.IsForbidden(err) {
			st.Error = firstNonEmpty(st.Error, "applications unreadable")
		}
		return st
	}
	for _, app := range list.Items {
		sync, _, _ := unstructured.NestedString(app.Object, "status", "sync", "status")
		health, _, _ := unstructured.NestedString(app.Object, "status", "health", "status")
		name := app.GetLabels()[ModuleLabel]
		source, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
		tried := r.installer.triedVersions()
		current, choices := tried.versionsOf(name, source)
		available := ""
		if len(choices) > 0 {
			available = choices[0]
		}
		module := ModuleStatus{Name: name, Sync: sync, Health: health,
			Message: shortMessage(firstNonEmpty(healthCause(app.Object, health), firstNonEmpty(notices[name], warnings[name]))), URL: moduleURL(app.Object),
			Version: current, Available: available, Choices: choices, Security: available != "" && tried.flawed(name, current),
			Update: updates[name].status(), Previous: updates[name].previous(),
			// Arrêté le temps d'une mise à jour, le service n'est pas en veille.
			Asleep: isAsleep(&app) && !updates[name].active(), CanSleep: standbyWorkloads[name][1] != "", WakesOnVisit: wakesOnVisit(&app),
			Removing: app.GetDeletionTimestamp() != nil || contains(erasing, name), Erasable: erasable(name), Attention: notices[name] != ""}
		if r.starting(ctx, app.Object, module) {
			module.Health = healthProgressing
		}
		r.addUsage(&module)
		st.Modules = append(st.Modules, module)
	}
	if st.Phase == PhaseIdle && len(st.Modules) > 0 {
		st.Phase = PhaseDone
	}
	return st
}

// healthProgressing : santé d'un service qui démarre, au sens d'Argo CD.
const healthProgressing = "Progressing"

// starting : le service démarre encore, quoi qu'en dise Argo CD. Pourquoi : il tient un service pour sain dès que ses
// objets existent, avant son premier pod, et pour manquant avant de les avoir créés.
func (r *Reporter) starting(ctx context.Context, app map[string]any, st ModuleStatus) bool {
	m, known := lookup(st.Name)
	if !known || !erasable(st.Name) || st.Asleep || st.Removing || (st.Update != nil && st.Update.Step != StepFailed) {
		return false
	}
	switch st.Health {
	case "Missing", "":
		// Rien n'est encore créé ; un déploiement qui échoue, lui, se dit.
		phase, _, _ := unstructured.NestedString(app, "status", "operationState", "phase")
		return phase != "Failed" && phase != "Error"
	case "Healthy":
		pods, err := r.kube.CoreV1().Pods(m.Namespace).List(ctx, metav1.ListOptions{})
		return err == nil && !allReady(pods.Items)
	default:
		return false
	}
}

// allReady : le service a au moins un pod, et tous sont prêts. Les pods d'un Job, ceux qui s'arrêtent et ceux sans
// contrôleur (travaux du runner GitLab) ne disent rien du service.
func allReady(pods []corev1.Pod) bool {
	seen := false
	for i := range pods {
		p := &pods[i]
		owner := metav1.GetControllerOf(p)
		if owner == nil || owner.Kind == "Job" || p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		seen = true
		if !slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		}) {
			return false
		}
	}
	return seen
}

// Changing : l'état bouge et sera bientôt différent ; il est alors rapporté plus souvent.
func (s *Status) Changing() bool {
	return s != nil && (s.Phase == PhaseInstalling || s.Phase == PhaseApplying || slices.ContainsFunc(s.Modules, func(m ModuleStatus) bool {
		return m.Removing || (erasable(m.Name) && m.Health == healthProgressing) || (m.Update != nil && m.Update.Step != StepFailed)
	}))
}

// addUsage ajoute la mémoire d'un service et ses réglages de veille. Les autres modules partagent leur namespace, ou
// n'en ont pas l'usage.
func (r *Reporter) addUsage(st *ModuleStatus) {
	m, known := lookup(st.Name)
	if !known || (!erasable(st.Name) && st.Name != "zitadel") {
		return
	}
	s, memory, idleSince := r.installer.standbyState(st.Name, m.Namespace)
	st.Memory = memory
	if !sleepsAlone(st.Name) {
		return
	}
	seconds := int64(s.Idle / time.Second)
	st.IdleAfter, st.Economy, st.CanEconomize, st.Automatic = &seconds, s.Economy, canEconomize(st.Name), s.Automatic
	if !idleSince.IsZero() {
		st.IdleSince = idleSince.UTC().Format(time.RFC3339)
	}
}

// SetMemoryPolicy enregistre la gestion de la mémoire ; sans Installer, elle ne peut pas l'être.
func (r *Reporter) SetMemoryPolicy(ctx context.Context, p MemoryPolicy) error {
	if r.installer == nil {
		return ErrBusy
	}
	return r.installer.SetMemoryPolicy(ctx, p)
}

// Configure enregistre les réglages d'un service ; sans Installer, rien ne peut l'être.
func (r *Reporter) Configure(ctx context.Context, m Module, s ServiceSettings) error {
	if r.installer == nil {
		return ErrBusy
	}
	return r.installer.Configure(ctx, m, s)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Remove retire un module du socle, et ses données si erase ; sans Installer, rien ne peut être retiré.
func (r *Reporter) Remove(ctx context.Context, m Module, erase bool) error {
	if r.installer == nil {
		return ErrBusy
	}
	return r.installer.Remove(ctx, m, erase)
}

// Standby met un module en veille ou le réveille ; sans Installer, rien ne peut l'être.
func (r *Reporter) Standby(ctx context.Context, m Module, asleep bool) error {
	if r.installer == nil {
		return ErrBusy
	}
	return r.installer.Standby(ctx, m, asleep)
}

// Update met un service à jour vers to, ou le ramène à sa version précédente ; sans Installer, rien ne peut l'être.
func (r *Reporter) Update(ctx context.Context, m Module, to string) error {
	if r.installer == nil {
		return ErrBusy
	}
	return r.installer.Update(ctx, m, to)
}

// Start lance l'installation du socle ; sans Installer, rien ne peut être installé.
func (r *Reporter) Start(ctx context.Context, req Request) error {
	if r.installer == nil {
		return ErrBusy
	}
	return r.installer.Start(ctx, req)
}

// healthCause : pourquoi un module n'est pas sain, d'après son Application : message de santé d'Argo CD, sinon
// première ressource ni saine ni en cours (« Kind/nom : message »). Vide pour un module sain.
func healthCause(app map[string]any, health string) string {
	if health == "" || health == "Healthy" {
		return ""
	}
	msg, _, _ := unstructured.NestedString(app, "status", "health", "message")
	if msg == "" {
		resources, _, _ := unstructured.NestedSlice(app, "status", "resources")
		for _, item := range resources {
			res, ok := item.(map[string]any)
			if !ok {
				continue
			}
			h, _, _ := unstructured.NestedString(res, "health", "status")
			if h == "" || h == "Healthy" || h == "Progressing" {
				continue
			}
			kind, _, _ := unstructured.NestedString(res, "kind")
			name, _, _ := unstructured.NestedString(res, "name")
			m, _, _ := unstructured.NestedString(res, "health", "message")
			msg = kind + "/" + name + ": " + firstNonEmpty(m, h)
			break
		}
	}
	return shortMessage(msg)
}

// shortMessage coupe un message à maxModuleMessage caractères.
func shortMessage(msg string) string {
	if r := []rune(msg); len(r) > maxModuleMessage {
		return string(r[:maxModuleMessage-1]) + "…"
	}
	return msg
}
