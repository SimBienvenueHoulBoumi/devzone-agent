package repair

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	rollbackWeb  = "kind=rollback;namespace=devzone-sentinel;workload=Deployment/sentinel-web"
	memoryWeb    = "kind=set-memory;namespace=devzone-sentinel;workload=Deployment/sentinel-web"
	memoryGitLab = "kind=set-memory;namespace=gitlab;workload=StatefulSet/devzone-gitlab"
)

func podTemplate(container, image, limit string) object {
	c := object{"name": container, "image": image}
	if limit != "" {
		c["resources"] = object{"limits": object{"memory": limit}, "requests": object{"memory": "1Mi"}}
	}
	return object{"metadata": object{"labels": object{"app": container, "pod-template-hash": "x"}}, "spec": object{"containers": []any{c}}}
}

func webDeployment(image, limit string) *unstructured.Unstructured {
	d := statefulSet("devzone-sentinel", "sentinel-web", func(o object) {
		o["kind"] = "Deployment"
		o["spec"].(object)["template"] = podTemplate("sentinel-web", image, limit)
	})
	d.SetUID("web")
	return d
}

func replicaSet(name, owner, revision, image string) *unstructured.Unstructured {
	yes := true
	rs := &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": object{"name": name, "namespace": "devzone-sentinel", "annotations": object{revisionAnnotation: revision}},
		"spec":     object{"template": podTemplate("sentinel-web", image, "512Mi")}}}
	rs.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "sentinel-web", UID: types.UID(owner), Controller: &yes}})
	return rs
}

func node(memory string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Node", "metadata": object{"name": "n"},
		"status": object{"allocatable": object{"memory": memory}}}}
}

func gitlabSet(limit string) *unstructured.Unstructured {
	return statefulSet("gitlab", "devzone-gitlab", func(o object) { o["spec"].(object)["template"] = podTemplate("gitlab", "gitlab:1", limit) })
}

func gitlabApp(limit string) *unstructured.Unstructured {
	return application("devzone-gitlab", "gitlab", func(o object) {
		if limit != "" {
			_ = unstructured.SetNestedField(o, limit, approvedTargets["gitlab/StatefulSet/devzone-gitlab"].values...)
		}
	})
}

func read(t *testing.T, r *Repairer, res schema.GroupVersionResource, ns, name string) *unstructured.Unstructured {
	t.Helper()
	obj, err := r.dyn.Resource(res).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestRollbackTakesTheLastOtherVersion(t *testing.T) {
	r, _ := newRepairer(t, webDeployment("web:3", "512Mi"),
		replicaSet("r9", "web", "9", "web:1"), replicaSet("r10", "web", "10", "web:2"),
		replicaSet("r11", "web", "11", "web:3"), replicaSet("r12", "someone-else", "12", "evil:1"))
	if err := r.Start(context.Background(), "i1", parse(t, rollbackWeb)); err != nil {
		t.Fatal(err)
	}
	if res := waitResult(t, r, "i1"); res.State != StateRepaired || res.Kind != KindRollback {
		t.Errorf("result = %+v", res)
	}
	template, _, _ := unstructured.NestedMap(read(t, r, workloads["Deployment"], "devzone-sentinel", "sentinel-web").Object, "spec", "template")
	if images(template) != "sentinel-web=web:2\n" {
		t.Errorf("images = %s", images(template))
	}
	if _, found, _ := unstructured.NestedString(template, "metadata", "labels", "pod-template-hash"); found {
		t.Error("the label of the old version is kept")
	}
}

func TestSetMemoryOfTheConsole(t *testing.T) {
	r, _ := newRepairer(t, webDeployment("web:3", "512Mi"), node("16Gi"))
	if err := r.Start(context.Background(), "i1", parse(t, memoryWeb)); err != nil {
		t.Fatal(err)
	}
	if res := waitResult(t, r, "i1"); res.State != StateRepaired {
		t.Errorf("result = %+v", res)
	}
	if got := containerMemory(read(t, r, workloads["Deployment"], "devzone-sentinel", "sentinel-web"), "sentinel-web"); got != "768Mi" {
		t.Errorf("limit = %s", got)
	}
}

func TestSetMemoryOfGitLabGoesThroughItsModule(t *testing.T) {
	r, dyn := newRepairer(t, gitlabApp("6Gi"), gitlabSet("6Gi"), node("32Gi"))
	if err := r.Start(context.Background(), "i1", parse(t, memoryGitLab)); err != nil {
		t.Fatal(err)
	}
	app := read(t, r, appResource, bootstrap.ArgoNamespace, "devzone-gitlab")
	if got, _, _ := unstructured.NestedString(app.Object, approvedTargets["gitlab/StatefulSet/devzone-gitlab"].values...); got != "9216Mi" {
		t.Errorf("limit of the module = %s", got)
	}
	set := read(t, r, workloads["StatefulSet"], "gitlab", "devzone-gitlab")
	if got := containerMemory(set, "gitlab"); got != "6Gi" {
		t.Errorf("the workload was changed directly: %s", got)
	}
	if res := r.Results(); len(res) != 1 || res[0].State != StateRunning {
		t.Errorf("finished before Argo CD: %+v", res)
	}
	setContainerMemory(set, "gitlab", "9Gi")
	if _, err := dyn.Resource(workloads["StatefulSet"]).Namespace("gitlab").Update(context.Background(), set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if res := waitResult(t, r, "i1"); res.State != StateRepaired {
		t.Errorf("result = %+v", res)
	}
}

func TestApprovedActionsRefusals(t *testing.T) {
	off := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		o.SetAnnotations(map[string]string{"devzone.sentinel/repair": "false"})
		return o
	}
	for name, tt := range map[string]struct {
		params string
		objs   []runtime.Object
		want   error
	}{
		"rollback of a module with data":    {"kind=rollback;namespace=gitlab;workload=StatefulSet/devzone-gitlab", []runtime.Object{gitlabApp("6Gi"), gitlabSet("6Gi")}, ErrInvalidTarget},
		"memory outside the list":           {"kind=set-memory;namespace=shop;workload=Deployment/cart", nil, ErrInvalidTarget},
		"rollback refused by its owner":     {rollbackWeb, []runtime.Object{off(webDeployment("web:3", ""))}, ErrProtected},
		"only one version":                  {rollbackWeb, []runtime.Object{webDeployment("web:3", ""), replicaSet("r1", "web", "1", "web:3")}, ErrNoPreviousVersion},
		"version of another workload":       {rollbackWeb, []runtime.Object{webDeployment("web:3", ""), replicaSet("r1", "other", "1", "web:2")}, ErrNoPreviousVersion},
		"no memory limit":                   {memoryWeb, []runtime.Object{webDeployment("web:3", ""), node("16Gi")}, ErrNoMemoryLimit},
		"ceiling reached":                   {memoryWeb, []runtime.Object{webDeployment("web:3", "1Gi"), node("16Gi")}, ErrLimitReached},
		"machine too small":                 {memoryGitLab, []runtime.Object{gitlabApp("6Gi"), gitlabSet("6Gi"), node("8Gi")}, ErrLimitReached},
		"machine unknown":                   {memoryWeb, []runtime.Object{webDeployment("web:3", "512Mi")}, ErrLimitReached},
		"module without a limit":            {memoryGitLab, []runtime.Object{gitlabApp(""), gitlabSet("6Gi"), node("32Gi")}, ErrNoMemoryLimit},
		"memory of a module without repair": {memoryGitLab, []runtime.Object{off(gitlabApp("6Gi")), gitlabSet("6Gi"), node("32Gi")}, ErrProtected},
	} {
		t.Run(name, func(t *testing.T) {
			r, dyn := newRepairer(t, tt.objs...)
			if err := r.Start(context.Background(), "i1", parse(t, tt.params)); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if writes(dyn) != 0 || len(r.Results()) != 0 {
				t.Errorf("a refused repair left something: %d writes, %+v", writes(dyn), r.Results())
			}
		})
	}
}

func TestAChangeMadeMeanwhileIsNotOverwritten(t *testing.T) {
	r, dyn := newRepairer(t, webDeployment("web:3", "512Mi"), node("16Gi"))
	dyn.PrependReactor("update", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "sentinel-web", errors.New("changed"))
	})
	if err := r.Start(context.Background(), "i1", parse(t, memoryWeb)); !errors.Is(err, ErrBusy) {
		t.Errorf("got %v", err)
	}
}

func TestRaised(t *testing.T) {
	for _, tt := range []struct {
		current string
		ceiling int64
		want    string
		err     error
	}{
		{"256Mi", gibibyte, "384Mi", nil},
		{"100M", gibibyte, "192Mi", nil},
		{"768Mi", gibibyte, "1024Mi", nil},
		{"6Gi", 12 * gibibyte, "9216Mi", nil},
		{"6Gi", 7*gibibyte + 1, "7168Mi", nil},
		{"1Gi", gibibyte, "", ErrLimitReached},
		{"2Gi", gibibyte, "", ErrLimitReached},
		{"", gibibyte, "", ErrNoMemoryLimit},
		{"lots", gibibyte, "", ErrNoMemoryLimit},
	} {
		if got, err := raised(tt.current, tt.ceiling); got != tt.want || !errors.Is(err, tt.err) {
			t.Errorf("%s: got %q %v, want %q %v", tt.current, got, err, tt.want, tt.err)
		}
	}
}

func TestAStuckPodIsReplaced(t *testing.T) {
	yes := true
	set := gitlabSet("6Gi")
	set.SetUID("gl")
	set.Object["status"] = object{"observedGeneration": int64(4), "updateRevision": "new", "replicas": int64(1)}
	pod := func(name, owner, revision, ready string, status object) *unstructured.Unstructured {
		p := &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Pod",
			"metadata": object{"name": name, "namespace": "gitlab", "labels": object{"controller-revision-hash": revision}},
			"status": object{"conditions": []any{object{"type": "Ready", "status": ready}},
				"containerStatuses": []any{status}}}}
		p.SetUID(types.UID(name))
		p.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "x", UID: types.UID(owner), Controller: &yes}})
		return p
	}
	waiting := object{"started": false, "state": object{"waiting": object{"reason": "CrashLoopBackOff"}}}
	starting := object{"started": false, "state": object{"running": object{"startedAt": "x"}}}
	blocked := object{"started": true, "state": object{"running": object{"startedAt": "x"}}}
	r, dyn := newRepairer(t, set, pod("crashing", "gl", "old", "False", waiting), pod("blocked", "gl", "old", "False", blocked),
		pod("starting", "gl", "old", "False", starting), pod("ready", "gl", "old", "True", blocked),
		pod("updated", "gl", "new", "False", waiting), pod("foreign", "other", "old", "False", waiting))
	// Le contrôleur n'a pas encore lu le nouveau modèle : rien n'est supprimé.
	if done, _ := r.rolledOut(context.Background(), set, 5); done || writes(dyn) != 0 {
		t.Fatalf("done %v, %d writes before the controller saw the change", done, writes(dyn))
	}
	if done, _ := r.rolledOut(context.Background(), set, 4); done {
		t.Fatal("done with a failing pod")
	}
	list, err := dyn.Resource(podResource).Namespace("gitlab").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, p := range list.Items {
		left[p.GetName()] = true
	}
	if len(left) != 4 || left["crashing"] || left["blocked"] {
		t.Errorf("pods left: %v", left)
	}
}
