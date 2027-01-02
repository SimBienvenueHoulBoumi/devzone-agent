package bootstrap

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// recorder is a fake Cluster: it records what is applied, in order.
type recorder struct {
	mu                 sync.Mutex
	namespaces         []string
	applied            []string
	failOn             string
	notReady           int
	deleted            []string
	deletedMiddlewares []string
	secrets            map[string]map[string]string
	created            []string
	serviceIPs         map[string]string
	helm               map[string]bool
	configMaps         map[string]map[string]string
	configMapErr       error
	ingress            map[string]string
	// asleep: installed Applications, true for the sleeping ones.
	asleep map[string]bool
	// held: sleeping Applications that a visit must not wake up.
	held map[string]bool
	// syncOptions and stopped: what the standby asked for.
	syncOptions, scaled []string
	// noCertificates: cert-manager never issues what is requested.
	noCertificates bool
	// sources: applied Applications; terminating: those being removed; last: applied objects, to tell a change.
	sources     map[string]map[string]any
	terminating map[string]bool
	last        map[string]string
	// changed: objects that ApplyReport changed. hibernated: databases stopped (true) or started.
	changed    []string
	hibernated map[string]bool
	// erased: namespaces asked to go; gone: those that have.
	erased []string
	gone   map[string]bool
	// others: Applications of somebody else, by namespace.
	others map[string]string
	// volumes, images: what the services hold and run; jobs: outcome of the copies; notRunning: services not ready yet.
	volumes    []Volume
	images     []string
	jobs       map[string]JobState
	notRunning bool
}

func (r *recorder) Volumes(context.Context, string) ([]Volume, error) { return r.volumes, nil }

func (r *recorder) JobState(_ context.Context, _, name string) (JobState, bool, error) {
	st, found := r.jobs[name]
	return st, found, nil
}

func (r *recorder) WorkloadImages(context.Context, string, string) ([]string, error) {
	return r.images, nil
}

func (r *recorder) Database(context.Context, string, string) (string, bool, error) {
	if len(r.images) == 0 {
		return "", !r.notRunning, nil
	}
	return r.images[0], !r.notRunning, nil
}

func (r *recorder) WorkloadReady(context.Context, string, string) (bool, error) {
	return !r.notRunning, nil
}

func (r *recorder) ApplicationReady(context.Context, string) (bool, error) { return !r.notRunning, nil }

func (r *recorder) ApplyReport(ctx context.Context, obj *unstructured.Unstructured) (bool, error) {
	key := obj.GetKind() + " " + obj.GetNamespace() + "/" + obj.GetName()
	before := r.last[key]
	err := r.Apply(ctx, obj)
	changed := err == nil && r.last[key] != before
	if changed {
		r.changed = append(r.changed, key)
	}
	return changed, err
}

func (r *recorder) DeleteSecret(_ context.Context, namespace, name string) error {
	delete(r.secrets, namespace+"/"+name)
	return nil
}

func (r *recorder) DeleteNamespace(_ context.Context, name string) (bool, error) {
	r.erased = append(r.erased, name)
	return r.gone[name], nil
}

func (r *recorder) HibernateDatabase(_ context.Context, namespace, name string, on bool) error {
	if r.hibernated == nil {
		r.hibernated = map[string]bool{}
	}
	r.hibernated[namespace+"/"+name] = on
	return nil
}

func (r *recorder) ApplicationSource(_ context.Context, name string) (map[string]any, bool, error) {
	s, ok := r.sources[name]
	return s, ok && !r.terminating[name], nil
}

func (r *recorder) ApplicationsIn(_ context.Context, namespace string) ([]string, error) {
	var out []string
	for _, m := range catalog {
		if _, ok := r.sources[ApplicationName(m)]; ok && m.Namespace == namespace {
			out = append(out, ApplicationName(m))
		}
	}
	if o := r.others[namespace]; o != "" {
		out = append(out, o)
	}
	return out, nil
}

func (r *recorder) IngressMiddlewares(_ context.Context, namespace, name string) (string, error) {
	return r.ingress[namespace+"/"+name], nil
}

func (r *recorder) GetConfigMap(_ context.Context, namespace, name string) (map[string]string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, ok := r.configMaps[namespace+"/"+name]
	return data, ok, r.configMapErr
}

func (r *recorder) HelmReleasePresent(_ context.Context, namespace, _ string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.helm[namespace], nil
}

func (r *recorder) GetSecret(_ context.Context, namespace, name string) (map[string]string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, ok := r.secrets[namespace+"/"+name]
	return data, ok, nil
}

func (r *recorder) CreateSecret(_ context.Context, obj *unstructured.Unstructured) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.secrets == nil {
		r.secrets = map[string]map[string]string{}
	}
	key := obj.GetNamespace() + "/" + obj.GetName()
	if _, exists := r.secrets[key]; exists {
		return errors.New("already exists")
	}
	data := map[string]string{}
	values, _, _ := unstructured.NestedStringMap(obj.Object, "stringData")
	for k, v := range values {
		data[k] = v
	}
	r.secrets[key] = data
	r.created = append(r.created, key)
	return nil
}

func (r *recorder) ServiceIP(_ context.Context, namespace, name string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.serviceIPs[namespace+"/"+name], nil
}

func (r *recorder) DeleteMiddleware(_ context.Context, namespace, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deletedMiddlewares = append(r.deletedMiddlewares, namespace+"/"+name)
	return nil
}

func (r *recorder) DeleteIngressRoute(_ context.Context, namespace, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.last, "IngressRoute "+namespace+"/"+name)
	return nil
}

func (r *recorder) ApplicationAsleep(_ context.Context, name string) (bool, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	asleep, found := r.asleep[name]
	if _, applied := r.sources[name]; applied && !r.terminating[name] {
		found = true
	}
	return asleep, found, nil
}

func (r *recorder) WakesOnVisit(_ context.Context, name string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.held[name], nil
}

func (r *recorder) EnsureSyncOption(_ context.Context, name, option string) error {
	r.syncOptions = append(r.syncOptions, name+" "+option)
	return nil
}

func (r *recorder) ScaleStatefulSet(_ context.Context, namespace, name string, replicas int64) error {
	r.scaled = append(r.scaled, fmt.Sprintf("%s/%s=%d", namespace, name, replicas))
	return nil
}

func (r *recorder) DeleteApplication(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleted = append(r.deleted, name)
	return nil
}

func (r *recorder) EnsureNamespace(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.namespaces = append(r.namespaces, name)
	return nil
}

func (r *recorder) Apply(_ context.Context, obj *unstructured.Unstructured) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if obj.GetName() == r.failOn {
		return errors.New("boom")
	}
	r.applied = append(r.applied, obj.GetKind()+"/"+obj.GetName())
	if r.last == nil {
		r.last, r.sources = map[string]string{}, map[string]map[string]any{}
	}
	raw, _ := json.Marshal(obj.Object)
	r.last[obj.GetKind()+" "+obj.GetNamespace()+"/"+obj.GetName()] = string(raw)
	if obj.GetKind() == "Application" {
		// Server-side apply: the standby manager sends no source and leaves the one in place.
		if source, found, _ := unstructured.NestedMap(obj.Object, "spec", "source"); found {
			r.sources[obj.GetName()] = source
		}
	}
	if name, _, _ := unstructured.NestedString(obj.Object, "spec", "secretName"); obj.GetKind() == "Certificate" && !r.noCertificates {
		if r.secrets == nil {
			r.secrets = map[string]map[string]string{}
		}
		r.secrets[obj.GetNamespace()+"/"+name] = map[string]string{"tls.crt": "crt", "ca.crt": "LINE1\nLINE2\n"}
	}
	if obj.GetKind() == "Secret" {
		if r.secrets == nil {
			r.secrets = map[string]map[string]string{}
		}
		data, _, _ := unstructured.NestedStringMap(obj.Object, "stringData")
		r.secrets[obj.GetNamespace()+"/"+obj.GetName()] = data
	}
	if obj.GetKind() == "ConfigMap" {
		if r.configMaps == nil {
			r.configMaps = map[string]map[string]string{}
		}
		data, _, _ := unstructured.NestedStringMap(obj.Object, "data")
		r.configMaps[obj.GetNamespace()+"/"+obj.GetName()] = data
	}
	return nil
}

func (r *recorder) CRDEstablished(context.Context, string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.notReady > 0 {
		r.notReady--
		return false, nil
	}
	return true, nil
}

func TestParseModulesKeepsTheCatalogOnly(t *testing.T) {
	mods, err := ParseModules("modules=traefik,harbor,traefik")
	if err != nil {
		t.Fatalf("ParseModules: %v", err)
	}
	if len(mods) != 2 || mods[0].Name != "traefik" || mods[1].Name != "harbor" {
		t.Errorf("modules = %+v", mods)
	}
	if mods, err := ParseModules("modules="); err != nil || len(mods) != 0 {
		t.Errorf("empty list: %v %v", mods, err)
	}
	if _, err := ParseModules("modules=traefik,evil"); !errors.Is(err, ErrUnknownModule) {
		t.Errorf("unknown module: err = %v", err)
	}
	if _, err := ParseModules("repo=https://evil"); err == nil {
		t.Error("params without modules= accepted")
	}
}

func TestRunAppliesCRDsFirstThenArgoCDThenApplications(t *testing.T) {
	rec := &recorder{notReady: 2}
	in := NewInstaller(rec)
	simulateClock(in)
	req, _ := ParseRequest("modules=cert-manager")

	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Argo CD d'abord, puis le namespace du module (avant ses valeurs par défaut et son Application).
	if len(rec.namespaces) != 2 || rec.namespaces[0] != ArgoNamespace || rec.namespaces[1] != "cert-manager" {
		t.Errorf("namespaces = %v", rec.namespaces)
	}
	firstNonCRD, lastCRD := -1, -1
	for i, a := range rec.applied {
		if len(a) > 25 && a[:25] == "CustomResourceDefinition/" {
			lastCRD = i
		} else if firstNonCRD == -1 {
			firstNonCRD = i
		}
	}
	if lastCRD == -1 || firstNonCRD < lastCRD {
		t.Errorf("CRDs not applied first: %v", rec.applied)
	}
	if last := rec.applied[len(rec.applied)-1]; last != "Application/devzone-cert-manager" {
		t.Errorf("last applied = %q, want the module Application", last)
	}
}

func TestStartReportsFailureAndRefusesConcurrentRuns(t *testing.T) {
	rec := &recorder{failOn: "devzone-harbor"}
	in := NewInstaller(rec)
	simulateClock(in)
	req, _ := ParseRequest("modules=harbor")
	if err := in.Start(context.Background(), req); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := in.Start(context.Background(), req); !errors.Is(err, ErrBusy) {
		// The first run may already be over; only a running install refuses.
		if phase, _, _ := in.State(); phase == PhaseInstalling || phase == PhaseApplying {
			t.Errorf("second Start while running: err = %v", err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		phase, failure, modules := in.State()
		if phase == PhaseFailed {
			if failure == "" || len(modules) != 1 || modules[0] != "harbor" {
				t.Errorf("failure = %q, modules = %v", failure, modules)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("phase = %q, want failed", phase)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestApplicationPinsTheChartAndSyncsAutomatically(t *testing.T) {
	m, _ := lookup("cert-manager")
	app := Application(m, Request{})
	if app.GetNamespace() != ArgoNamespace || app.GetLabels()[ModuleLabel] != "cert-manager" {
		t.Errorf("metadata = %+v", app.Object["metadata"])
	}
	rev, _, _ := unstructured.NestedString(app.Object, "spec", "source", "targetRevision")
	repo, _, _ := unstructured.NestedString(app.Object, "spec", "source", "repoURL")
	if rev != "v1.21.4" || repo != "https://charts.jetstack.io" {
		t.Errorf("source = %s@%s", repo, rev)
	}
	crds, _, _ := unstructured.NestedBool(app.Object, "spec", "source", "helm", "valuesObject", "crds", "enabled")
	if !crds {
		t.Error("cert-manager values lost")
	}
	ns, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace")
	if ns != "cert-manager" {
		t.Errorf("destination namespace = %q", ns)
	}
}

func TestEmbeddedArgoCDManifestDecodes(t *testing.T) {
	objs, err := decode(argocdManifest)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	crds := 0
	for _, o := range objs {
		if o.GetKind() == "CustomResourceDefinition" {
			crds++
		} else if o.GetKind() != "ClusterRole" && o.GetKind() != "ClusterRoleBinding" && o.GetNamespace() != ArgoNamespace {
			t.Errorf("%s/%s outside %s", o.GetKind(), o.GetName(), ArgoNamespace)
		}
	}
	if crds != 3 || len(objs) < 40 {
		t.Errorf("objects = %d, CRDs = %d", len(objs), crds)
	}
}

func TestReporterStatus(t *testing.T) {
	kube := fake.NewClientset()
	allowed := true
	kube.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
	})
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "devzone-traefik", "namespace": ArgoNamespace, "labels": map[string]any{ModuleLabel: "traefik"}},
		"status": map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": "Healthy"},
			"summary": map[string]any{"externalURLs": []any{"http://traefik.example.org/", "https://traefik.example.org/"}}},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{appResource: "ApplicationList"}, app)
	r := NewReporter(kube, dyn, "devzone-agent", nil)

	st := r.Status(context.Background())
	if !st.Allowed || st.Phase != PhaseDone || len(st.Modules) != 1 {
		t.Fatalf("status = %+v", st)
	}
	// L'adresse publique : la première en https parmi celles qu'Argo CD tire des Ingress du module.
	if m := st.Modules[0]; m.Name != "traefik" || m.Sync != "Synced" || m.Health != "Healthy" || m.URL != "https://traefik.example.org/" {
		t.Errorf("module = %+v", m)
	}
	// The opt-in is cached for a minute, then read again.
	allowed = false
	if !r.Allowed(context.Background()) {
		t.Error("opt-in re-read before allowedCacheFor")
	}
	r.now = func() time.Time { return time.Now().Add(allowedCacheFor) }
	if r.Allowed(context.Background()) {
		t.Error("opt-in not re-read after allowedCacheFor")
	}
}

func TestModuleURLIgnoresPlainHTTPAndOverlongAddresses(t *testing.T) {
	app := func(urls ...any) map[string]any {
		return map[string]any{"status": map[string]any{"summary": map[string]any{"externalURLs": urls}}}
	}
	if got := moduleURL(app("http://a.example.org/")); got != "" {
		t.Errorf("plain http reported: %q", got)
	}
	if got := moduleURL(app("https://" + strings.Repeat("a", maxModuleURL) + ".org/")); got != "" {
		t.Errorf("overlong address reported")
	}
	if got := moduleURL(map[string]any{}); got != "" {
		t.Errorf("no summary: %q", got)
	}
}

func TestParseModuleKeepsTheCatalogOnly(t *testing.T) {
	if m, err := ParseModule("module=harbor"); err != nil || m.Name != "harbor" {
		t.Errorf("ParseModule(harbor) = %v, %v", m.Name, err)
	}
	for _, params := range []string{"module=evil", "module=", "modules=harbor", ""} {
		if _, err := ParseModule(params); err == nil {
			t.Errorf("ParseModule(%q) accepted", params)
		}
	}
}

func TestRemoveDeletesTheModuleApplication(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	m, _ := ParseModule("module=kyverno")
	if err := in.Remove(context.Background(), m, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if len(rec.deleted) != 1 || rec.deleted[0] != "devzone-kyverno" {
		t.Errorf("deleted = %v", rec.deleted)
	}
}

func TestRemoveIsRefusedDuringAnInstall(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	in.phase = PhaseApplying
	m, _ := ParseModule("module=kyverno")
	if err := in.Remove(context.Background(), m, false); !errors.Is(err, ErrBusy) {
		t.Errorf("Remove while installing: err = %v, want ErrBusy", err)
	}
	if len(rec.deleted) != 0 {
		t.Errorf("deleted = %v", rec.deleted)
	}
}

func TestRunLeavesModulesInstalledOutsideDevzone(t *testing.T) {
	rec := &recorder{helm: map[string]bool{"cert-manager": true}}
	in := NewInstaller(rec)
	simulateClock(in)
	req, _ := ParseRequest("modules=cert-manager,harbor;issuer=selfsigned")

	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	applied := map[string]bool{}
	for _, a := range rec.applied {
		applied[a] = true
	}
	if applied["Application/devzone-cert-manager"] {
		t.Error("an Application was created for a module installed outside devzone")
	}
	if !applied["Application/devzone-harbor"] {
		t.Errorf("the other module was not installed: %v", rec.applied)
	}
	// L'émetteur autosigné reste appliqué : les modules suivants en dépendent.
	if !applied["ClusterIssuer/"+SelfSignedIssuer] {
		t.Errorf("self-signed issuer not applied with an external cert-manager: %v", rec.applied)
	}
	for _, ns := range rec.namespaces {
		if ns == "cert-manager" {
			t.Error("the namespace of an external module was prepared")
		}
	}
	if ext := in.External(); len(ext) != 1 || ext[0] != "cert-manager" {
		t.Errorf("External() = %v", ext)
	}
}

func TestReporterReportsExternalModules(t *testing.T) {
	kube := fake.NewClientset()
	kube.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{appResource: "ApplicationList"})
	in := NewInstaller(&recorder{})
	in.addExternal("traefik")
	st := NewReporter(kube, dyn, "devzone-agent", in).Status(context.Background())
	if len(st.Modules) != 1 || !reflect.DeepEqual(st.Modules[0], ModuleStatus{Name: "traefik", Sync: SyncExternal, Health: "Healthy"}) {
		t.Errorf("modules = %+v", st.Modules)
	}
}

func TestKubeHelmReleasePresentMatchesDeployedHelmSecretsOnly(t *testing.T) {
	release := func(chart string) string {
		var packed bytes.Buffer
		zw := gzip.NewWriter(&packed)
		_, _ = fmt.Fprintf(zw, `{"name":"x","chart":{"metadata":{"name":%q}}}`, chart)
		_ = zw.Close()
		return base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString(packed.Bytes())))
	}
	secret := func(ns, name string, labels map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"name": name, "namespace": ns, "labels": labels},
			"data":     map[string]any{"release": release(ns)},
		}}
	}
	other := secret("sso", "sh.helm.release.v1.other.v1", map[string]any{"owner": "helm", "status": "deployed"})
	_ = unstructured.SetNestedField(other.Object, release("other"), "data", "release")
	unreadable := secret("zitadel", "sh.helm.release.v1.zitadel.v1", map[string]any{"owner": "helm", "status": "deployed"})
	_ = unstructured.SetNestedField(unreadable.Object, "???", "data", "release")
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{secretResource: "SecretList"},
		secret("traefik", "sh.helm.release.v1.traefik.v1", map[string]any{"owner": "helm", "status": "deployed"}),
		secret("harbor", "sh.helm.release.v1.harbor.v1", map[string]any{"owner": "helm", "status": "superseded"}),
		secret("nexus", "nexus-admin", map[string]any{}), other, unreadable,
	)
	k := &Kube{dyn: dyn}
	for ns, want := range map[string]bool{"traefik": true, "harbor": false, "nexus": false, "gitlab": false,
		// Another chart in the namespace is not this module; an unreadable release is left alone.
		"sso": false, "zitadel": true} {
		got, err := k.HelmReleasePresent(context.Background(), ns, ns)
		if err != nil || got != want {
			t.Errorf("HelmReleasePresent(%s) = %v, %v; want %v", ns, got, err, want)
		}
	}
}

func TestAnyHelmReleaseCountsWithoutAChart(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{secretResource: "SecretList"},
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"name": "r", "namespace": "nexus", "labels": map[string]any{"owner": "helm", "status": "deployed"}}}})
	if got, err := (&Kube{dyn: dyn}).HelmReleasePresent(context.Background(), "nexus", ""); err != nil || !got {
		t.Errorf("%v, %v", got, err)
	}
}

// webhookCluster refuse les premières applications comme un webhook d'admission qui démarre encore.
type webhookCluster struct {
	*recorder
	refusals int
	err      error
}

func (w *webhookCluster) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	if w.refusals > 0 {
		w.refusals--
		return w.err
	}
	return w.recorder.Apply(ctx, obj)
}

func TestApplyCRWaitsForTheAdmissionWebhook(t *testing.T) {
	w := &webhookCluster{recorder: &recorder{}, refusals: 2,
		err: errors.New(`Internal error occurred: failed calling webhook "mcluster.cnpg.io": connect: connection refused`)}
	in := NewInstaller(w)
	slept := 0
	in.sleep = func(time.Duration) { slept++ }
	obj := &unstructured.Unstructured{Object: map[string]any{"kind": "Cluster", "metadata": map[string]any{"name": "zitadel-db"}}}
	if err := in.applyCR(context.Background(), obj); err != nil {
		t.Fatalf("applyCR: %v", err)
	}
	if slept != 2 || len(w.applied) != 1 {
		t.Errorf("slept %d applied %v", slept, w.applied)
	}
}

func TestApplyCRReturnsOtherErrorsAtOnce(t *testing.T) {
	w := &webhookCluster{recorder: &recorder{}, refusals: 5, err: errors.New("admission webhook denied the request: invalid spec")}
	in := NewInstaller(w)
	in.sleep = func(time.Duration) { t.Error("retried a refusal that is not a pending webhook") }
	obj := &unstructured.Unstructured{Object: map[string]any{"kind": "Cluster", "metadata": map[string]any{"name": "zitadel-db"}}}
	if err := in.applyCR(context.Background(), obj); err == nil {
		t.Error("error swallowed")
	}
}

func TestReporterShowsPendingModulesAndTheCauseOfAFailure(t *testing.T) {
	kube := fake.NewClientset()
	kube.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	app := func(module, health string, extra map[string]any) *unstructured.Unstructured {
		status := map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": health}}
		for k, v := range extra {
			status[k] = v
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			"metadata": map[string]any{"name": "devzone-" + module, "namespace": ArgoNamespace, "labels": map[string]any{ModuleLabel: module}},
			"status":   status,
		}}
	}
	nexus := app("nexus", "Degraded", map[string]any{"resources": []any{
		map[string]any{"kind": "StatefulSet", "name": "devzone-nexus-nexus3", "health": map[string]any{"status": "Healthy"}},
		map[string]any{"kind": "Job", "name": "devzone-nexus-nexus3-config-1", "health": map[string]any{"status": "Degraded", "message": "Job has reached the specified backoff limit"}},
	}})
	gitlab := app("gitlab", "Healthy", nil)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{appResource: "ApplicationList"}, nexus, gitlab)
	in := NewInstaller(&recorder{})
	in.phase, in.modules = PhaseApplying, []string{"traefik", "nexus", "sso", "devzone-org-operator"}
	in.addExternal("traefik")

	st := NewReporter(kube, dyn, "devzone-agent", in).Status(context.Background())
	got := map[string]ModuleStatus{}
	var order []string
	for _, m := range st.Modules {
		got[m.Name] = m
		order = append(order, m.Name)
	}
	if len(st.Modules) != 5 {
		t.Fatalf("modules = %v", order)
	}
	if m := got["nexus"]; m.Message != "Job/devzone-nexus-nexus3-config-1: Job has reached the specified backoff limit" {
		t.Errorf("nexus cause = %q", m.Message)
	}
	if got["gitlab"].Message != "" {
		t.Errorf("healthy module carries a cause: %q", got["gitlab"].Message)
	}
	for _, name := range []string{"sso", "devzone-org-operator"} {
		if m, ok := got[name]; !ok || m.Sync != "" || m.Health != "" {
			t.Errorf("pending %s = %+v (present %v)", name, m, ok)
		}
	}

	in.phase = PhaseDone
	st = NewReporter(kube, dyn, "devzone-agent", in).Status(context.Background())
	if len(st.Modules) != 3 {
		t.Errorf("pending modules still reported after the install: %+v", st.Modules)
	}
}

func TestHealthCauseIsBounded(t *testing.T) {
	long := strings.Repeat("é", 300)
	got := healthCause(map[string]any{"status": map[string]any{"health": map[string]any{"message": long}}}, "Degraded")
	if n := len([]rune(got)); n != maxModuleMessage {
		t.Errorf("cause of %d characters", n)
	}
}

// Another domain would move every installed service and break its sign-in.
func TestTheDomainOfInstalledServicesIsLocked(t *testing.T) {
	for name, tt := range map[string]struct {
		config, domain string
		sources        map[string]map[string]any
		want           error
	}{
		"another domain":            {servicesConfigMap, "other.org", map[string]map[string]any{"devzone-nexus": {}}, ErrDomainLocked},
		"older installation":        {accessConfigMap, "other.org", map[string]map[string]any{"devzone-nexus": {}}, ErrDomainLocked},
		"same domain":               {servicesConfigMap, "example.org", map[string]map[string]any{"devzone-nexus": {}}, nil},
		"nothing published yet":     {servicesConfigMap, "other.org", nil, nil},
		"installation from scratch": {"unrelated", "other.org", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{failOn: "namespace", sources: tt.sources,
				configMaps: map[string]map[string]string{ArgoNamespace + "/" + tt.config: {"domain": "example.org"}}}
			in := NewInstaller(rec)
			simulateClock(in)
			req, err := ParseRequest("modules=traefik;domain=" + tt.domain)
			if err != nil {
				t.Fatal(err)
			}
			if err := in.Start(context.Background(), req); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
}
