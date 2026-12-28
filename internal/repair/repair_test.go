package repair

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

type object = map[string]any

func statefulSet(namespace, name string, change func(object)) *unstructured.Unstructured {
	o := object{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": object{"name": name, "namespace": namespace, "generation": int64(3)},
		"spec":     object{"replicas": int64(1), "template": object{"metadata": object{"labels": object{"app": name}}}},
		"status":   object{"observedGeneration": int64(3), "replicas": int64(1), "readyReplicas": int64(1), "updatedReplicas": int64(1)},
	}
	if change != nil {
		change(o)
	}
	return &unstructured.Unstructured{Object: o}
}

func application(name, module string, change func(object)) *unstructured.Unstructured {
	res := func(kind, ns, n string) any {
		return object{"group": "apps", "version": "v1", "kind": kind, "namespace": ns, "name": n}
	}
	o := object{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": object{"name": name, "namespace": bootstrap.ArgoNamespace, "labels": object{bootstrap.ModuleLabel: module}},
		"spec":     object{"syncPolicy": object{"syncOptions": []any{"ServerSideApply=true"}}},
		"status": object{
			"sync": object{"status": "OutOfSync"}, "health": object{"status": "Healthy"},
			"operationState": object{"phase": "Succeeded", "startedAt": "2026-12-28T10:00:00Z"},
			"resources": []any{res("StatefulSet", "gitlab", "devzone-gitlab"), res("StatefulSet", "gitlab", "db"),
				res("StatefulSet", "gitlab", "stopped"), res("StatefulSet", "gitlab", "gone"), res("StatefulSet", "kube-system", "dns")},
		},
	}
	if change != nil {
		change(o)
	}
	return &unstructured.Unstructured{Object: o}
}

func newRepairer(t *testing.T, objs ...runtime.Object) (*Repairer, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		appResource: "ApplicationList", workloads["StatefulSet"]: "StatefulSetList", workloads["Deployment"]: "DeploymentList",
		podResource: "PodList", replicaSetResource: "ReplicaSetList", nodeResource: "NodeList",
	}, objs...)
	r := New(dyn, func() bool { return false })
	r.sleep = func(context.Context, time.Duration) { time.Sleep(time.Millisecond) }
	return r, dyn
}

func parse(t *testing.T, params string) Request {
	t.Helper()
	req, err := Parse(params)
	if err != nil {
		t.Fatalf("%s: %v", params, err)
	}
	return req
}

func waitResult(t *testing.T, r *Repairer, id string) Result {
	t.Helper()
	for range 3000 {
		for _, res := range r.Results() {
			if res.ID == id && res.State != StateRunning {
				return res
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no result: %+v", r.Results())
	return Result{}
}

func writes(dyn *dynamicfake.FakeDynamicClient) (n int) {
	for _, a := range dyn.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" {
			n++
		}
	}
	return n
}

const restartGitLab = "kind=restart;namespace=gitlab;workload=StatefulSet/devzone-gitlab"

func TestParseRefusesAnythingOutsideTheList(t *testing.T) {
	for params, want := range map[string]error{
		"":                                     ErrInvalidTarget,
		"kind=":                                ErrInvalidTarget,
		"kind=delete;module=gitlab":            ErrUnsupported,
		"kind=resync":                          ErrInvalidTarget,
		"kind=resync;module=../x":              ErrInvalidTarget,
		"kind=resync;module=gitlab;prune=true": ErrInvalidTarget,
		"kind=resync;module=a;module=b":        ErrInvalidTarget,
		"kind=restart;namespace=gitlab":        ErrInvalidTarget,
		"kind=restart;namespace=gitlab;workload=DaemonSet/x":      ErrInvalidTarget,
		"kind=restart;namespace=gitlab;workload=Deployment/":      ErrInvalidTarget,
		"kind=restart;namespace=gitlab;workload=Deployment/a/b":   ErrInvalidTarget,
		"kind=restart;namespace=gitlab;workload=Deployment/a;x=y": ErrInvalidTarget,
		"kind=restart;namespace=Git Lab;workload=Deployment/a":    ErrInvalidTarget,
	} {
		if _, err := Parse(params); !errors.Is(err, want) {
			t.Errorf("%q: got %v, want %v", params, err, want)
		}
	}
}

func TestRestartRefusals(t *testing.T) {
	annotate := func(key, value string) func(object) {
		return func(o object) { o["metadata"].(object)["annotations"] = object{key: value} }
	}
	gitlab := application("devzone-gitlab", "gitlab", nil)
	tests := []struct {
		name   string
		app    *unstructured.Unstructured
		target *unstructured.Unstructured
		want   error
	}{
		{"not installed by devzone", gitlab, statefulSet("shop", "cart", nil), ErrInvalidTarget},
		{"listed by an application that only borrows the label", application("mine", "gitlab", nil), statefulSet("gitlab", "devzone-gitlab", nil), ErrInvalidTarget},
		{"cluster component", gitlab, statefulSet("kube-system", "dns", nil), ErrProtected},
		{"argo cd", gitlab, statefulSet("argocd", "argocd-application-controller", nil), ErrProtected},
		{"database by label", gitlab, statefulSet("gitlab", "db", func(o object) {
			o["spec"].(object)["template"].(object)["metadata"].(object)["labels"] = object{"cnpg.io/cluster": "db"}
		}), ErrProtected},
		{"database by annotation", gitlab, statefulSet("gitlab", "db", annotate("devzone.sentinel/database", "true")), ErrProtected},
		{"excluded by its owner", gitlab, statefulSet("gitlab", "devzone-gitlab", annotate("devzone.sentinel/repair", "false")), ErrProtected},
		{"stopped on purpose", gitlab, statefulSet("gitlab", "stopped", func(o object) { o["spec"].(object)["replicas"] = int64(0) }), ErrInvalidTarget},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, dyn := newRepairer(t, tt.app, tt.target)
			req := parse(t, "kind=restart;namespace="+tt.target.GetNamespace()+";workload=StatefulSet/"+tt.target.GetName())
			if err := r.Start(context.Background(), "i1", req); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if writes(dyn) != 0 || len(r.Results()) != 0 {
				t.Errorf("a refused repair left something: %d writes, %+v", writes(dyn), r.Results())
			}
		})
	}
	r, _ := newRepairer(t, gitlab)
	if err := r.Start(context.Background(), "i1", parse(t, "kind=restart;namespace=gitlab;workload=StatefulSet/gone")); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("missing workload: %v", err)
	}
}

func TestRestartIsCheckedOnTheCluster(t *testing.T) {
	r, dyn := newRepairer(t, application("devzone-gitlab", "gitlab", nil), statefulSet("gitlab", "devzone-gitlab", nil))
	if err := r.Start(context.Background(), "i1", parse(t, restartGitLab)); err != nil {
		t.Fatal(err)
	}
	if res := waitResult(t, r, "i1"); res.State != StateRepaired || res.Target != "gitlab/StatefulSet/devzone-gitlab" || res.FinishedAt == nil {
		t.Errorf("result = %+v", res)
	}
	obj, err := dyn.Resource(workloads["StatefulSet"]).Namespace("gitlab").Get(context.Background(), "devzone-gitlab", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if at, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "metadata", "annotations", restartedAt); at == "" {
		t.Error("the restart annotation is missing")
	}
}

func TestRestartTheConsole(t *testing.T) {
	r, _ := newRepairer(t, statefulSet("devzone-sentinel", "sentinel", nil))
	if err := r.Start(context.Background(), "i1", parse(t, "kind=restart;namespace=devzone-sentinel;workload=StatefulSet/sentinel")); err != nil {
		t.Fatal(err)
	}
	waitResult(t, r, "i1")
}

func TestARestartThatDoesNotHelpIsReported(t *testing.T) {
	r, _ := newRepairer(t, application("devzone-gitlab", "gitlab", nil),
		statefulSet("gitlab", "devzone-gitlab", func(o object) { o["status"].(object)["readyReplicas"] = int64(0) }))
	start := time.Now()
	// L'horloge avance d'une minute par lecture : l'attente complète tient en quelques millisecondes.
	reads := 0
	r.now = func() time.Time { reads++; return start.Add(time.Duration(reads) * time.Minute) }
	req := parse(t, restartGitLab)
	if err := r.reserve("i1", req); err != nil {
		t.Fatal(err)
	}
	c, err := r.act(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	r.watch(context.Background(), "i1", c)
	res := r.results[0]
	if res.State != StateNotRepaired || !strings.Contains(res.Reason, "0 of 1 replicas ready") {
		t.Errorf("result = %+v", res)
	}
}

func TestOneRepairAtATimePerTarget(t *testing.T) {
	r, _ := newRepairer(t)
	gitlab, other := parse(t, restartGitLab), parse(t, "kind=resync;module=nexus")
	if err := r.reserve("i1", gitlab); err != nil {
		t.Fatal(err)
	}
	if err := r.reserve("i2", gitlab); !errors.Is(err, ErrBusy) {
		t.Errorf("same target: %v", err)
	}
	if err := r.reserve("i3", other); err != nil {
		t.Errorf("other target: %v", err)
	}
	r.finish("i1", StateRepaired, "")
	if err := r.reserve("i4", gitlab); err != nil {
		t.Errorf("after the end: %v", err)
	}
}

func TestNoRepairDuringAnInstallation(t *testing.T) {
	r, dyn := newRepairer(t, application("devzone-gitlab", "gitlab", nil), statefulSet("gitlab", "devzone-gitlab", nil))
	r.installing = func() bool { return true }
	if err := r.Start(context.Background(), "i1", parse(t, restartGitLab)); !errors.Is(err, ErrBusy) || len(dyn.Actions()) != 0 {
		t.Errorf("err %v, actions %v", err, dyn.Actions())
	}
}

func TestResyncAsksArgoCDWithoutPruning(t *testing.T) {
	r, dyn := newRepairer(t, application("devzone-gitlab", "gitlab", nil))
	apps := dyn.Resource(appResource).Namespace(bootstrap.ArgoNamespace)
	if err := r.Start(context.Background(), "i1", parse(t, "kind=resync;module=gitlab")); err != nil {
		t.Fatal(err)
	}
	app, err := apps.Get(context.Background(), "devzone-gitlab", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	prune, found, _ := unstructured.NestedBool(app.Object, "operation", "sync", "prune")
	options, _, _ := unstructured.NestedStringSlice(app.Object, "operation", "sync", "syncOptions")
	if !found || prune || len(options) != 1 || options[0] != "ServerSideApply=true" {
		t.Errorf("operation = %v", app.Object["operation"])
	}
	if res := r.Results(); len(res) != 1 || res[0].State != StateRunning {
		t.Errorf("finished before Argo CD: %+v", res)
	}
	// Argo CD prend l'opération et la termine.
	delete(app.Object, "operation")
	app.Object["status"].(object)["operationState"] = object{"phase": "Succeeded", "startedAt": "2026-12-28T11:00:00Z"}
	app.Object["status"].(object)["sync"] = object{"status": "Synced"}
	if _, err := apps.Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if res := waitResult(t, r, "i1"); res.State != StateRepaired || res.Target != "module/gitlab" {
		t.Errorf("result = %+v", res)
	}
}

func TestResyncRefusals(t *testing.T) {
	running := func(o object) { o["status"].(object)["operationState"] = object{"phase": "Running"} }
	asked := func(o object) { o["operation"] = object{"sync": object{}} }
	excluded := func(o object) { o["metadata"].(object)["annotations"] = object{"devzone.sentinel/repair": "false"} }
	for name, tt := range map[string]struct {
		app  *unstructured.Unstructured
		want error
	}{
		"unknown module":          {application("devzone-nexus", "nexus", nil), ErrInvalidTarget},
		"name without the label":  {application("devzone-gitlab", "other", nil), ErrInvalidTarget},
		"synchronization running": {application("devzone-gitlab", "gitlab", running), ErrBusy},
		"synchronization asked":   {application("devzone-gitlab", "gitlab", asked), ErrBusy},
		"excluded by its owner":   {application("devzone-gitlab", "gitlab", excluded), ErrProtected},
	} {
		t.Run(name, func(t *testing.T) {
			r, dyn := newRepairer(t, tt.app)
			if err := r.Start(context.Background(), "i1", parse(t, "kind=resync;module=gitlab")); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if writes(dyn) != 0 {
				t.Error("a refused resync wrote something")
			}
		})
	}
}

func TestResynced(t *testing.T) {
	state := func(phase, startedAt, sync, health string) *unstructured.Unstructured {
		return application("devzone-gitlab", "gitlab", func(o object) {
			o["status"] = object{"operationState": object{"phase": phase, "startedAt": startedAt, "message": "bad chart"},
				"sync": object{"status": sync}, "health": object{"status": health}}
		})
	}
	for name, tt := range map[string]struct {
		app    *unstructured.Unstructured
		done   bool
		reason string
	}{
		"previous operation": {state("Succeeded", "before", "Synced", "Healthy"), false, "not started"},
		"running":            {state("Running", "after", "OutOfSync", "Healthy"), false, "in progress"},
		"failed":             {state("Failed", "after", "OutOfSync", "Healthy"), true, "bad chart"},
		"not healthy yet":    {state("Succeeded", "after", "Synced", "Degraded"), false, "Degraded"},
		"repaired":           {state("Succeeded", "after", "Synced", "Healthy"), true, ""},
	} {
		done, reason := resynced(tt.app, "before")
		if done != tt.done || !strings.Contains(reason, tt.reason) || (tt.reason == "") != (reason == "") {
			t.Errorf("%s: %v %q", name, done, reason)
		}
	}
}

func TestResultsAreBoundedAndExpire(t *testing.T) {
	r, _ := newRepairer(t)
	at := time.Now()
	r.now = func() time.Time { return at }
	if err := r.reserve("running", parse(t, restartGitLab)); err != nil {
		t.Fatal(err)
	}
	for i := range maxResults + 5 {
		id := string(rune('a' + i))
		if err := r.reserve(id, Request{Kind: KindResync, Module: id}); err != nil {
			t.Fatal(err)
		}
		r.finish(id, StateNotRepaired, strings.Repeat("é", 500))
	}
	res := r.Results()
	if len(res) != maxResults || res[0].ID != "running" || len([]rune(res[1].Reason)) != maxReason {
		t.Errorf("%d results, first %+v", len(res), res[0])
	}
	at = at.Add(keepFor + time.Minute)
	if res := r.Results(); len(res) != 1 || res[0].ID != "running" {
		t.Errorf("after an hour: %+v", res)
	}
}
