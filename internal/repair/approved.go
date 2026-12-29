package repair

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
)

// Actions acceptées par un membre. La console ne transmet que la cible : la version et la limite sont calculées ici.
const (
	// KindRollback ramène un composant de la console à sa version précédente.
	KindRollback = "rollback"
	// KindSetMemory relève la limite de mémoire d'une charge, dans la limite de son plafond.
	KindSetMemory = "set-memory"
)

var (
	// ErrNoPreviousVersion : le cluster ne garde aucune autre version de cette charge.
	ErrNoPreviousVersion = errors.New("no previous version")
	// ErrNoMemoryLimit : la charge n'a pas de limite à relever.
	ErrNoMemoryLimit = errors.New("no memory limit")
	// ErrLimitReached : la limite est déjà au plafond de la charge ou de la machine.
	ErrLimitReached = errors.New("memory limit already at its ceiling")
)

var (
	replicaSetResource = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	nodeResource       = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
)

const (
	revisionAnnotation = "deployment.kubernetes.io/revision"
	mebibyte           = int64(1) << 20
	memoryStep         = 64 * mebibyte
	gibibyte           = 1024 * mebibyte
)

// approvedTarget est une charge que ces actions peuvent modifier.
type approvedTarget struct {
	container string
	// ceiling : limite de mémoire jamais dépassée, en octets.
	ceiling int64
	// rollback : la charge ne garde aucune donnée, une version précédente peut donc reprendre sa place.
	rollback bool
	// module et values : la limite se change dans les valeurs de l'Application, Argo CD annulant le reste.
	module string
	values []string
}

// approvedTargets : liste fermée, par cible.
var approvedTargets = map[string]approvedTarget{
	console.Namespace + "/Deployment/sentinel":     {container: "sentinel", ceiling: gibibyte, rollback: true},
	console.Namespace + "/Deployment/sentinel-web": {container: "sentinel-web", ceiling: gibibyte, rollback: true},
	"gitlab/StatefulSet/devzone-gitlab": {container: "gitlab", ceiling: 12 * gibibyte, module: "gitlab",
		values: []string{"spec", "source", "helm", "valuesObject", "controllers", "gitlab", "containers", "gitlab", "resources", "limits", "memory"}},
}

func (r *Repairer) rollback(ctx context.Context, req Request) (check, error) {
	if target, ok := approvedTargets[req.Target()]; !ok || !target.rollback {
		return nil, ErrInvalidTarget
	}
	client, obj, err := r.workload(ctx, req)
	if err != nil {
		return nil, err
	}
	sets, err := r.dyn.Resource(replicaSetResource).Namespace(req.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("read versions of %s: %w", req.Target(), err)
	}
	template := previousTemplate(obj, sets.Items)
	if template == nil {
		return nil, ErrNoPreviousVersion
	}
	if err := unstructured.SetNestedMap(obj.Object, template, "spec", "template"); err != nil {
		return nil, fmt.Errorf("roll back %s: %w", req.Target(), err)
	}
	return r.update(ctx, client, obj, req)
}

// previousTemplate renvoie le modèle de pod le plus récent dont les images diffèrent ; nil s'il n'y en a pas.
func previousTemplate(deployment *unstructured.Unstructured, sets []unstructured.Unstructured) map[string]any {
	current, _, _ := unstructured.NestedMap(deployment.Object, "spec", "template")
	var best map[string]any
	bestRevision := int64(-1)
	for i := range sets {
		if !metav1.IsControlledBy(&sets[i], deployment) {
			continue
		}
		revision, err := strconv.ParseInt(sets[i].GetAnnotations()[revisionAnnotation], 10, 64)
		template, ok, _ := unstructured.NestedMap(sets[i].Object, "spec", "template")
		if err != nil || !ok || revision <= bestRevision || images(template) == images(current) {
			continue
		}
		unstructured.RemoveNestedField(template, "metadata", "labels", "pod-template-hash")
		best, bestRevision = template, revision
	}
	return best
}

func images(template map[string]any) (out string) {
	for _, field := range []string{"initContainers", "containers"} {
		list, _, _ := unstructured.NestedSlice(template, "spec", field)
		for _, item := range list {
			c, _ := item.(map[string]any)
			out += fmt.Sprintf("%v=%v\n", c["name"], c["image"])
		}
	}
	return out
}

func (r *Repairer) setMemory(ctx context.Context, req Request) (check, error) {
	target, ok := approvedTargets[req.Target()]
	if !ok {
		return nil, ErrInvalidTarget
	}
	client, obj, err := r.workload(ctx, req)
	if err != nil {
		return nil, err
	}
	ceiling, err := r.memoryCeiling(ctx, target.ceiling)
	if err != nil {
		return nil, err
	}
	limit, err := raised(containerMemory(obj, target.container), ceiling)
	if err != nil {
		return nil, err
	}
	if target.module == "" {
		setContainerMemory(obj, target.container, limit)
		return r.update(ctx, client, obj, req)
	}
	if err := r.setModuleMemory(ctx, target, limit); err != nil {
		return nil, err
	}
	want := resource.MustParse(limit)
	return func(ctx context.Context) (bool, string) {
		obj, err := client.Get(ctx, req.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if got, err := resource.ParseQuantity(containerMemory(obj, target.container)); err != nil || got.Cmp(want) != 0 {
			return false, "Argo CD has not applied the new memory limit"
		}
		return r.rolledOut(ctx, obj, obj.GetGeneration())
	}, nil
}

// setModuleMemory écrit la limite dans les valeurs de l'Application du module ; Argo CD l'applique ensuite.
func (r *Repairer) setModuleMemory(ctx context.Context, target approvedTarget, limit string) error {
	apps := r.dyn.Resource(appResource).Namespace(bootstrap.ArgoNamespace)
	app, err := apps.Get(ctx, bootstrap.ApplicationName(bootstrap.Module{Name: target.module}), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ErrInvalidTarget
	}
	if err != nil {
		return fmt.Errorf("read module %s: %w", target.module, err)
	}
	if !isModule(app) || app.GetDeletionTimestamp() != nil {
		return ErrInvalidTarget
	}
	if app.GetAnnotations()["devzone.sentinel/repair"] == "false" {
		return ErrProtected
	}
	if _, ok, _ := unstructured.NestedString(app.Object, target.values...); !ok {
		return ErrNoMemoryLimit
	}
	if err := unstructured.SetNestedField(app.Object, limit, target.values...); err != nil {
		return fmt.Errorf("change module %s: %w", target.module, err)
	}
	return written(apps.Update(ctx, app, metav1.UpdateOptions{FieldManager: bootstrap.FieldManager}))
}

// memoryCeiling : le plafond de la charge, sans dépasser les trois quarts de la plus grande machine.
func (r *Repairer) memoryCeiling(ctx context.Context, ceiling int64) (int64, error) {
	nodes, err := r.dyn.Resource(nodeResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("read nodes: %w", err)
	}
	largest := int64(0)
	for i := range nodes.Items {
		text, _, _ := unstructured.NestedString(nodes.Items[i].Object, "status", "allocatable", "memory")
		if q, err := resource.ParseQuantity(text); err == nil {
			largest = max(largest, q.Value())
		}
	}
	return min(ceiling, largest/4*3), nil
}

// raised renvoie la limite relevée de moitié, arrondie à 64 Mio et bornée par le plafond.
func raised(current string, ceiling int64) (string, error) {
	q, err := resource.ParseQuantity(current)
	if err != nil || q.Value() <= 0 {
		return "", ErrNoMemoryLimit
	}
	next := (q.Value()*3/2 + memoryStep - 1) / memoryStep * memoryStep
	next = min(next, ceiling/memoryStep*memoryStep)
	if next <= q.Value() {
		return "", ErrLimitReached
	}
	return strconv.FormatInt(next/mebibyte, 10) + "Mi", nil
}

func containerMemory(obj *unstructured.Unstructured, name string) string {
	list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	for _, item := range list {
		if c, _ := item.(map[string]any); c["name"] == name {
			limit, _, _ := unstructured.NestedString(c, "resources", "limits", "memory")
			return limit
		}
	}
	return ""
}

func setContainerMemory(obj *unstructured.Unstructured, name, limit string) {
	list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	for _, item := range list {
		if c, _ := item.(map[string]any); c["name"] == name {
			_ = unstructured.SetNestedField(c, limit, "resources", "limits", "memory")
		}
	}
	_ = unstructured.SetNestedSlice(obj.Object, list, "spec", "template", "spec", "containers")
}
