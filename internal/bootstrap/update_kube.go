package bootstrap

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Volume : volume demandé dans un namespace. InUse : un pod qui n'est pas terminé le monte.
type Volume struct {
	Name  string
	Bytes int64
	InUse bool
}

// JobState : issue d'un Job ; ni fini ni en échec, il tourne ou attend.
type JobState struct {
	Done, Failed bool
	Message      string
}

// Volumes liste les PersistentVolumeClaims du namespace.
func (k *Kube) Volumes(ctx context.Context, namespace string) ([]Volume, error) {
	claims, err := k.dyn.Resource(claimResource).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	pods, err := k.dyn.Resource(podResource).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, pod := range pods.Items {
		if phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
			continue
		}
		volumes, _, _ := unstructured.NestedSlice(pod.Object, "spec", "volumes")
		for _, v := range volumes {
			if m, ok := v.(map[string]any); ok {
				name, _, _ := unstructured.NestedString(m, "persistentVolumeClaim", "claimName")
				used[name] = true
			}
		}
	}
	var out []Volume
	for _, c := range claims.Items {
		size, _, _ := unstructured.NestedString(c.Object, "spec", "resources", "requests", "storage")
		q, err := resource.ParseQuantity(size)
		if err != nil {
			return nil, err
		}
		out = append(out, Volume{Name: c.GetName(), Bytes: q.Value(), InUse: used[c.GetName()]})
	}
	return out, nil
}

// JobState lit les conditions du Job et, en échec, le dernier message de son pod.
func (k *Kube) JobState(ctx context.Context, namespace, name string) (JobState, bool, error) {
	job, err := k.dyn.Resource(jobResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return JobState{}, false, nil
	}
	if err != nil {
		return JobState{}, false, err
	}
	var st JobState
	conditions, _, _ := unstructured.NestedSlice(job.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["status"] != "True" {
			continue
		}
		switch m["type"] {
		case "Complete":
			st.Done = true
		case "Failed":
			st.Failed = true
			st.Message, _ = m["message"].(string)
		}
	}
	if !st.Failed {
		return st, true, nil
	}
	pods, err := k.dyn.Resource(podResource).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + name})
	if err != nil {
		return st, true, nil //nolint:nilerr // l'échec est connu, seul son détail manque.
	}
	for _, pod := range pods.Items {
		statuses, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
		for _, s := range statuses {
			if m, ok := s.(map[string]any); ok {
				if text, _, _ := unstructured.NestedString(m, "state", "terminated", "message"); text != "" {
					st.Message = text
				}
			}
		}
	}
	return st, true, nil
}

// WorkloadImages lit les images du modèle de pod d'un StatefulSet.
func (k *Kube) WorkloadImages(ctx context.Context, namespace, name string) ([]string, error) {
	sts, err := k.dyn.Resource(statefulSetResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	containers, _, _ := unstructured.NestedSlice(sts.Object, "spec", "template", "spec", "containers")
	var out []string
	for _, c := range containers {
		if m, ok := c.(map[string]any); ok {
			if image, ok := m["image"].(string); ok {
				out = append(out, image)
			}
		}
	}
	return out, nil
}

// Database : prête quand l'opérateur fait tourner toutes ses instances avec l'image demandée, hors d'une mise en veille.
func (k *Kube) Database(ctx context.Context, namespace, name string) (string, bool, error) {
	db, err := k.dyn.Resource(databaseResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			err = nil
		}
		return "", false, err
	}
	image, _, _ := unstructured.NestedString(db.Object, "spec", "imageName")
	running, _, _ := unstructured.NestedString(db.Object, "status", "image")
	wanted, _, _ := unstructured.NestedInt64(db.Object, "spec", "instances")
	ready, _, _ := unstructured.NestedInt64(db.Object, "status", "readyInstances")
	return image, running == image && wanted > 0 && ready == wanted && db.GetAnnotations()[hibernationAnnotation] != "on", nil
}

// WorkloadReady : au moins une réplique prête, et toutes dans la dernière révision.
func (k *Kube) WorkloadReady(ctx context.Context, namespace, name string) (bool, error) {
	sts, err := k.dyn.Resource(statefulSetResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			err = nil
		}
		return false, err
	}
	number := func(field string) int64 {
		n, _, _ := unstructured.NestedInt64(sts.Object, "status", field)
		return n
	}
	wanted, _, _ := unstructured.NestedInt64(sts.Object, "spec", "replicas")
	return wanted > 0 && number("observedGeneration") == sts.GetGeneration() &&
		number("readyReplicas") == wanted && number("updatedReplicas") == wanted, nil
}

// ApplicationReady compare la source déployée par Argo CD à celle demandée : juste après un changement, l'état affiché
// est encore celui de l'ancienne version.
func (k *Kube) ApplicationReady(ctx context.Context, name string) (bool, error) {
	app, err := k.dyn.Resource(appResource).Namespace(ArgoNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	sync, _, _ := unstructured.NestedString(app.Object, "status", "sync", "status")
	health, _, _ := unstructured.NestedString(app.Object, "status", "health", "status")
	wanted, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	deployed, _, _ := unstructured.NestedMap(app.Object, "status", "sync", "comparedTo", "source")
	return sync == "Synced" && health == "Healthy" && sameJSON(wanted, deployed), nil
}
