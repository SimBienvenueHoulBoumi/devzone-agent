// Package repair exécute les réparations demandées par la console : une liste fermée d'actions, sur les seuls modules
// installés par devzone et sur la console, sous le compte devzone-installer (donc avec l'accord du propriétaire).
package repair

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
)

// Actions de réparation ; aucune ne supprime de données.
const (
	// KindRestart redémarre progressivement un Deployment ou un StatefulSet.
	KindRestart = "restart"
	// KindResync demande à Argo CD de ramener un module à sa configuration, sans rien supprimer.
	KindResync = "resync"
)

// États d'une réparation, rapportés dans chaque message de vie.
const (
	StateRunning     = "running"
	StateRepaired    = "repaired"
	StateNotRepaired = "not_repaired"
)

const (
	restartedAt = "kubectl.kubernetes.io/restartedAt"
	// checkEvery et checkFor : lecture du résultat ; GitLab met plusieurs minutes à redémarrer.
	checkEvery = 5 * time.Second
	checkFor   = 12 * time.Minute
	// maxResults et keepFor bornent les résultats gardés pour la console, qui peut être coupée un moment.
	maxResults = 20
	keepFor    = time.Hour
	maxReason  = 200
)

var (
	// ErrInvalidTarget : paramètres illisibles, ou cible que devzone n'a pas installée.
	ErrInvalidTarget = errors.New("invalid target")
	// ErrProtected : cible jamais touchée (base de données, composant du cluster, réparation refusée par annotation).
	ErrProtected = errors.New("protected target")
	// ErrBusy : une réparation de cette cible, une synchronisation ou une installation est en cours.
	ErrBusy = errors.New("busy")
	// ErrUnsupported : action inconnue de cette version de l'agent.
	ErrUnsupported = errors.New("unsupported repair")
)

var (
	podResource = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	appResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	workloads   = map[string]schema.GroupVersionResource{
		"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
		"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
	}
	// protectedNamespaces : jamais réparés, même s'ils apparaissent dans un module.
	protectedNamespaces = map[string]bool{
		"kube-system": true, "kube-public": true, "kube-node-lease": true, bootstrap.ArgoNamespace: true,
	}
	namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// Request est une réparation signée.
type Request struct {
	Kind string
	// Namespace, WorkloadKind et Name désignent une charge (toutes les actions sauf resync).
	Namespace, WorkloadKind, Name string
	// Module désigne le module à resynchroniser (resync).
	Module string
}

// Target nomme la cible : « gitlab/StatefulSet/devzone-gitlab » ou « module/gitlab ».
func (r Request) Target() string {
	if r.Kind == KindResync {
		return "module/" + r.Module
	}
	return r.Namespace + "/" + r.WorkloadKind + "/" + r.Name
}

// Parse lit « kind=restart;namespace=…;workload=StatefulSet/… » (de même pour rollback et set-memory) ou « kind=resync;module=… ».
func Parse(params string) (Request, error) {
	fields := map[string]string{}
	for _, part := range strings.Split(params, ";") {
		key, value, ok := strings.Cut(part, "=")
		if _, twice := fields[key]; !ok || twice {
			return Request{}, ErrInvalidTarget
		}
		fields[key] = value
	}
	req := Request{Kind: fields["kind"]}
	switch req.Kind {
	case KindRestart, KindRollback, KindSetMemory:
		req.Namespace = fields["namespace"]
		req.WorkloadKind, req.Name, _ = strings.Cut(fields["workload"], "/")
		if _, ok := workloads[req.WorkloadKind]; !ok || len(fields) != 3 ||
			!namePattern.MatchString(req.Namespace) || !namePattern.MatchString(req.Name) {
			return Request{}, ErrInvalidTarget
		}
	case KindResync:
		req.Module = fields["module"]
		if len(fields) != 2 || !namePattern.MatchString(req.Module) {
			return Request{}, ErrInvalidTarget
		}
	case "":
		return Request{}, ErrInvalidTarget
	default:
		return Request{}, ErrUnsupported
	}
	return req, nil
}

// Result est l'issue d'une réparation, vérifiée sur le cluster.
type Result struct {
	// ID est celui de l'instruction signée.
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Target     string     `json:"target"`
	State      string     `json:"state"`
	Reason     string     `json:"reason,omitempty"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// Repairer lance les réparations, une à la fois par cible, et garde leurs résultats.
type Repairer struct {
	dyn dynamic.Interface
	// installing indique si une installation de modules est en cours.
	installing func() bool
	now        func() time.Time
	sleep      func(context.Context, time.Duration)

	mu      sync.Mutex
	results []Result
}

// New renvoie un Repairer ; dyn agit sous devzone-installer.
func New(dyn dynamic.Interface, installing func() bool) *Repairer {
	return &Repairer{dyn: dyn, installing: installing, now: time.Now, sleep: func(ctx context.Context, d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}}
}

// Kinds liste les réparations que cet agent sait faire.
func (r *Repairer) Kinds() []string {
	return []string{KindRestart, KindResync, KindRollback, KindSetMemory}
}

// Results renvoie les réparations en cours et celles de la dernière heure, la plus ancienne d'abord.
func (r *Repairer) Results() []Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prune()
	return append([]Result{}, r.results...)
}

// prune oublie les résultats anciens ou trop nombreux, jamais une réparation en cours.
func (r *Repairer) prune() {
	extra := len(r.results) - maxResults
	kept := r.results[:0]
	for _, res := range r.results {
		if res.FinishedAt != nil && (extra > 0 || r.now().Sub(*res.FinishedAt) > keepFor) {
			extra--
			continue
		}
		kept = append(kept, res)
	}
	r.results = kept
}

// Start vérifie la cible, lance l'action et rend la main ; le résultat vérifié suit dans Results.
func (r *Repairer) Start(ctx context.Context, id string, req Request) error {
	if err := r.reserve(id, req); err != nil {
		return err
	}
	check, err := r.act(ctx, req)
	if err != nil {
		r.release(id)
		return err
	}
	// Pourquoi WithoutCancel : une coupure du lien ne doit pas faire perdre le résultat.
	go r.watch(context.WithoutCancel(ctx), id, check)
	return nil
}

// reserve inscrit la réparation si rien d'autre ne touche déjà la cible.
func (r *Repairer) reserve(id string, req Request) error {
	if r.installing() {
		return ErrBusy
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, res := range r.results {
		if res.State == StateRunning && res.Target == req.Target() {
			return ErrBusy
		}
	}
	r.results = append(r.results, Result{ID: id, Kind: req.Kind, Target: req.Target(), State: StateRunning, StartedAt: r.now().UTC()})
	r.prune()
	return nil
}

// release retire une réparation refusée avant d'avoir agi.
func (r *Repairer) release(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, res := range r.results {
		if res.ID == id {
			r.results = append(r.results[:i], r.results[i+1:]...)
			return
		}
	}
}

func (r *Repairer) finish(id, state, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text := []rune(reason); len(text) > maxReason {
		reason = string(text[:maxReason-1]) + "…"
	}
	at := r.now().UTC()
	for i := range r.results {
		if r.results[i].ID == id {
			r.results[i].State, r.results[i].Reason, r.results[i].FinishedAt = state, reason, &at
		}
	}
}

// check lit l'avancement : terminé ou non, et pourquoi la cible n'est pas (encore) réparée.
type check func(ctx context.Context) (done bool, failure string)

func (r *Repairer) watch(ctx context.Context, id string, c check) {
	ctx, cancel := context.WithTimeout(ctx, checkFor)
	defer cancel()
	deadline := r.now().Add(checkFor)
	last := ""
	for r.now().Before(deadline) && ctx.Err() == nil {
		r.sleep(ctx, checkEvery)
		done, failure := c(ctx)
		if done && failure == "" {
			r.finish(id, StateRepaired, "")
			return
		}
		if done {
			r.finish(id, StateNotRepaired, failure)
			return
		}
		if failure != "" && ctx.Err() == nil {
			last = failure
		}
	}
	r.finish(id, StateNotRepaired, "still not ready after "+checkFor.String()+": "+last)
}

func (r *Repairer) act(ctx context.Context, req Request) (check, error) {
	switch req.Kind {
	case KindRestart:
		return r.restart(ctx, req)
	case KindResync:
		return r.resync(ctx, req)
	case KindRollback:
		return r.rollback(ctx, req)
	case KindSetMemory:
		return r.setMemory(ctx, req)
	}
	return nil, ErrUnsupported
}

// workload lit la charge visée, si devzone l'a installée et si rien n'interdit d'y toucher.
func (r *Repairer) workload(ctx context.Context, req Request) (dynamic.ResourceInterface, *unstructured.Unstructured, error) {
	if protectedNamespaces[req.Namespace] {
		return nil, nil, ErrProtected
	}
	if err := r.ownedByDevzone(ctx, req); err != nil {
		return nil, nil, err
	}
	client := r.dyn.Resource(workloads[req.WorkloadKind]).Namespace(req.Namespace)
	obj, err := client.Get(ctx, req.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil, ErrInvalidTarget
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", req.Target(), err)
	}
	if protected(obj) {
		return nil, nil, ErrProtected
	}
	// Arrêtée exprès (zéro réplique) : la réparer n'aurait pas de sens.
	if wanted(obj) == 0 {
		return nil, nil, ErrInvalidTarget
	}
	return client, obj, nil
}

func (r *Repairer) restart(ctx context.Context, req Request) (check, error) {
	client, _, err := r.workload(ctx, req)
	if err != nil {
		return nil, err
	}
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, restartedAt, r.now().UTC().Format(time.RFC3339Nano))
	patched, err := client.Patch(ctx, req.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{FieldManager: bootstrap.FieldManager})
	if err != nil {
		return nil, fmt.Errorf("restart %s: %w", req.Target(), err)
	}
	return r.rollout(client, req, patched.GetGeneration()), nil
}

// update écrit la charge modifiée ; une version changée entre-temps par un autre n'est jamais écrasée.
func (r *Repairer) update(ctx context.Context, client dynamic.ResourceInterface, obj *unstructured.Unstructured, req Request) (check, error) {
	updated, err := client.Update(ctx, obj, metav1.UpdateOptions{FieldManager: bootstrap.FieldManager})
	if err := written(updated, err); err != nil {
		return nil, err
	}
	return r.rollout(client, req, updated.GetGeneration()), nil
}

// written traduit l'échec d'une écriture : un conflit signifie qu'un autre modifie la cible.
func written(_ *unstructured.Unstructured, err error) error {
	if apierrors.IsConflict(err) {
		return ErrBusy
	}
	if err != nil {
		return fmt.Errorf("write the repair: %w", err)
	}
	return nil
}

// rollout suit le remplacement des pods depuis la génération donnée.
func (r *Repairer) rollout(client dynamic.ResourceInterface, req Request, generation int64) check {
	return func(ctx context.Context) (bool, string) {
		obj, err := client.Get(ctx, req.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, "the workload no longer exists"
		}
		if err != nil {
			return false, err.Error()
		}
		return r.rolledOut(ctx, obj, generation)
	}
}

// rolledOut lit l'avancement et débloque un StatefulSet dont le pod en panne n'est pas remplacé.
func (r *Repairer) rolledOut(ctx context.Context, obj *unstructured.Unstructured, generation int64) (bool, string) {
	done, failure := rolledOut(obj, generation)
	if !done && obj.GetKind() == "StatefulSet" {
		if err := r.replaceStuckPods(ctx, obj, generation); err != nil {
			return false, err.Error()
		}
	}
	return done, failure
}

// replaceStuckPods supprime les pods en panne restés sur l'ancien modèle. Pourquoi : un StatefulSet attend que son pod
// soit prêt avant de le remplacer, donc un pod en panne garderait l'ancien modèle pour toujours. Les volumes restent.
func (r *Repairer) replaceStuckPods(ctx context.Context, set *unstructured.Unstructured, generation int64) error {
	observed, _, _ := unstructured.NestedInt64(set.Object, "status", "observedGeneration")
	revision, _, _ := unstructured.NestedString(set.Object, "status", "updateRevision")
	if observed < generation || revision == "" {
		return nil
	}
	client := r.dyn.Resource(podResource).Namespace(set.GetNamespace())
	pods, err := client.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("read the pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, set) || pod.GetDeletionTimestamp() != nil ||
			pod.GetLabels()["controller-revision-hash"] == revision || !stuck(pod) {
			continue
		}
		uid := pod.GetUID()
		err := client.Delete(ctx, pod.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("replace the pod %s: %w", pod.GetName(), err)
		}
	}
	return nil
}

// stuck : pod pas prêt, et dont aucun conteneur n'est en train de démarrer (GitLab migre sa base au démarrage :
// l'interrompre serait risqué).
func stuck(pod *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
	for _, item := range conditions {
		if c, _ := item.(map[string]any); c["type"] == "Ready" && c["status"] == "True" {
			return false
		}
	}
	for _, field := range []string{"initContainerStatuses", "containerStatuses"} {
		list, _, _ := unstructured.NestedSlice(pod.Object, "status", field)
		for _, item := range list {
			c, _ := item.(map[string]any)
			_, running, _ := unstructured.NestedMap(c, "state", "running")
			if started, _ := c["started"].(bool); running && !started {
				return false
			}
		}
	}
	return true
}

// ownedByDevzone accepte la console et les charges listées par l'Application d'un module devzone.
func (r *Repairer) ownedByDevzone(ctx context.Context, req Request) error {
	if req.Namespace == console.Namespace {
		return nil
	}
	list, err := r.dyn.Resource(appResource).Namespace(bootstrap.ArgoNamespace).List(ctx, metav1.ListOptions{LabelSelector: bootstrap.ModuleLabel})
	if err != nil {
		return fmt.Errorf("read modules: %w", err)
	}
	for i := range list.Items {
		if !isModule(&list.Items[i]) {
			continue
		}
		resources, _, _ := unstructured.NestedSlice(list.Items[i].Object, "status", "resources")
		for _, item := range resources {
			res, _ := item.(map[string]any)
			if res["group"] == "apps" && res["kind"] == req.WorkloadKind && res["namespace"] == req.Namespace && res["name"] == req.Name {
				return nil
			}
		}
	}
	return ErrInvalidTarget
}

// isModule : Application créée par l'agent (étiquette et nom devzone-<module> concordants).
func isModule(app *unstructured.Unstructured) bool {
	module := app.GetLabels()[bootstrap.ModuleLabel]
	return module != "" && app.GetName() == bootstrap.ApplicationName(bootstrap.Module{Name: module})
}

// protected : bases de données et charges que leur propriétaire a exclues, comme dans la sentinelle.
func protected(obj *unstructured.Unstructured) bool {
	podLabels, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
	a := obj.GetAnnotations()
	return obj.GetLabels()["cnpg.io/cluster"] != "" || podLabels["cnpg.io/cluster"] != "" ||
		a["devzone.sentinel/database"] == "true" || a["devzone.sentinel/repair"] == "false"
}

func wanted(obj *unstructured.Unstructured) int64 {
	n, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if !found {
		return 1
	}
	return n
}

// rolledOut : toutes les répliques sont recréées depuis la génération donnée, et prêtes.
func rolledOut(obj *unstructured.Unstructured, generation int64) (bool, string) {
	status := func(field string) int64 {
		n, _, _ := unstructured.NestedInt64(obj.Object, "status", field)
		return n
	}
	want := wanted(obj)
	if status("observedGeneration") < generation || status("updatedReplicas") < want ||
		status("readyReplicas") < want || status("replicas") > want {
		return false, fmt.Sprintf("%d of %d replicas ready, %d restarted", status("readyReplicas"), want, status("updatedReplicas"))
	}
	return true, ""
}

func (r *Repairer) resync(ctx context.Context, req Request) (check, error) {
	client := r.dyn.Resource(appResource).Namespace(bootstrap.ArgoNamespace)
	name := bootstrap.ApplicationName(bootstrap.Module{Name: req.Module})
	app, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrInvalidTarget
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", req.Target(), err)
	}
	if !isModule(app) || app.GetDeletionTimestamp() != nil {
		return nil, ErrInvalidTarget
	}
	if app.GetAnnotations()["devzone.sentinel/repair"] == "false" {
		return nil, ErrProtected
	}
	_, pending := app.Object["operation"]
	phase, _, _ := unstructured.NestedString(app.Object, "status", "operationState", "phase")
	if pending || phase == "Running" || phase == "Terminating" {
		return nil, ErrBusy
	}
	previous, _, _ := unstructured.NestedString(app.Object, "status", "operationState", "startedAt")
	// Mêmes options que la synchronisation du module : Argo CD ne les reprend pas de lui-même.
	sync := map[string]any{"prune": false}
	if options, ok, _ := unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions"); ok {
		list := make([]any, len(options))
		for i, o := range options {
			list[i] = o
		}
		sync["syncOptions"] = list
	}
	// Update, pas Patch : la version lue doit être la version modifiée, sinon une synchronisation née entre-temps
	// serait écrasée.
	app.Object["operation"] = map[string]any{"initiatedBy": map[string]any{"username": bootstrap.FieldManager}, "sync": sync}
	if _, err := client.Update(ctx, app, metav1.UpdateOptions{FieldManager: bootstrap.FieldManager}); err != nil {
		if apierrors.IsConflict(err) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("resync %s: %w", req.Target(), err)
	}
	return func(ctx context.Context) (bool, string) {
		app, err := client.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, "the module no longer exists"
		}
		if err != nil {
			return false, err.Error()
		}
		return resynced(app, previous)
	}, nil
}

// resynced : l'opération demandée est finie, et le module correspond à sa configuration et fonctionne.
func resynced(app *unstructured.Unstructured, previous string) (bool, string) {
	str := func(path ...string) string {
		s, _, _ := unstructured.NestedString(app.Object, append([]string{"status"}, path...)...)
		return s
	}
	if _, pending := app.Object["operation"]; pending || str("operationState", "startedAt") == previous {
		return false, "Argo CD has not started the synchronization"
	}
	switch str("operationState", "phase") {
	case "Succeeded":
	case "Failed", "Error":
		return true, "synchronization failed: " + str("operationState", "message")
	default:
		return false, "synchronization in progress"
	}
	if sync, health := str("sync", "status"), str("health", "status"); sync != "Synced" || health != "Healthy" {
		return false, "module " + sync + ", " + health
	}
	return true, ""
}
