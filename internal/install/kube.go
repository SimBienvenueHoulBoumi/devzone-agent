package install

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

// fieldManager : gestionnaire des champs posés par l'installation (application côté serveur).
const fieldManager = "devzonectl"

// Kube est le Cluster réel, construit depuis le kubeconfig du poste.
type Kube struct {
	cs     kubernetes.Interface
	dyn    dynamic.Interface
	mapper *restmapper.DeferredDiscoveryRESTMapper
}

// NewKube lit le kubeconfig (kubeconfig vide : règles habituelles, KUBECONFIG puis ~/.kube/config) et renvoie
// le client du contexte demandé (vide : contexte courant), avec le nom du contexte résolu.
func NewKube(kubeconfig, kubeContext string) (*Kube, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext})
	raw, err := loader.RawConfig()
	if err != nil {
		return nil, "", err
	}
	name := kubeContext
	if name == "" {
		name = raw.CurrentContext
	}
	cfg, err := loader.ClientConfig()
	if err != nil {
		return nil, "", err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	return &Kube{cs: cs, dyn: dyn, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco))}, name, nil
}

func (k *Kube) resource(obj *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
	gvk := obj.GroupVersionKind()
	mapping, err := k.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, err
	}
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		return k.dyn.Resource(mapping.Resource).Namespace(obj.GetNamespace()), nil
	}
	return k.dyn.Resource(mapping.Resource), nil
}

// Apply applique l'objet côté serveur.
func (k *Kube) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	ri, err := k.resource(obj)
	if err != nil {
		return err
	}
	_, err = ri.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	return err
}

// Delete supprime l'objet ; NotFound est ignoré.
func (k *Kube) Delete(ctx context.Context, obj *unstructured.Unstructured) error {
	ri, err := k.resource(obj)
	if err != nil {
		return err
	}
	err = ri.Delete(ctx, obj.GetName(), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// UpsertSecretKey écrit une clé du Secret, en le créant s'il manque ; la valeur n'apparaît dans aucune erreur.
func (k *Kube) UpsertSecretKey(ctx context.Context, namespace, name, key string, value []byte) error {
	api := k.cs.CoreV1().Secrets(namespace)
	s, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{key: value},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if s.Data == nil {
		s.Data = map[string][]byte{}
	}
	s.Data[key] = value
	_, err = api.Update(ctx, s, metav1.UpdateOptions{})
	return err
}

// UpsertConfigMapKey écrit une clé de la ConfigMap, en la créant si elle manque.
func (k *Kube) UpsertConfigMapKey(ctx context.Context, namespace, name, key, value string) error {
	api := k.cs.CoreV1().ConfigMaps(namespace)
	cm, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Data:       map[string]string{key: value},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = value
	_, err = api.Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

// DeploymentReady indique si le Deployment a au moins un réplica disponible.
func (k *Kube) DeploymentReady(ctx context.Context, namespace, name string) (bool, error) {
	d, err := k.cs.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	return d.Status.AvailableReplicas > 0, nil
}

// Get lit l'objet désigné ; NotFound renvoie found faux, sans erreur.
func (k *Kube) Get(ctx context.Context, obj *unstructured.Unstructured) (*unstructured.Unstructured, bool, error) {
	ri, err := k.resource(obj)
	if err != nil {
		return nil, false, err
	}
	cur, err := ri.Get(ctx, obj.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return cur, true, nil
}
