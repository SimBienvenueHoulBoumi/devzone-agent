package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestParseRemoval(t *testing.T) {
	if m, erase, err := ParseRemoval("module=gitlab"); err != nil || m.Name != "gitlab" || erase {
		t.Errorf("without a choice: %v %v %v", m.Name, erase, err)
	}
	if m, erase, err := ParseRemoval("module=nexus;data=erase"); err != nil || m.Name != "nexus" || !erase {
		t.Errorf("with the data: %v %v %v", m.Name, erase, err)
	}
	for _, bad := range []string{"", "module=gitlab;data=", "module=gitlab;data=keep", "module=evil;data=erase",
		"module=zitadel;data=erase", "module=traefik;data=erase", "module=harbor;data=erase", "module=gitlab;data=erase;x=1"} {
		if _, _, err := ParseRemoval(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// installed runs an installation of GitLab, Nexus and monitoring behind the adopted sign-in.
func installed(t *testing.T) (*recorder, *roleZitadel, *Installer, Request) {
	t.Helper()
	rec, z, in, _ := adoptedGitlab(t)
	req, err := ParseRequest("modules=traefik,cloudnative-pg,gitlab,nexus,monitoring;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	in.finish(nil)
	if w := in.Warnings(); len(w) != 0 {
		t.Fatalf("warnings = %v", w)
	}
	return rec, z, in, req
}

func TestRemovalKeepsTheDataUnlessAsked(t *testing.T) {
	rec, _, in, req := installed(t)
	m, _ := lookup("gitlab")
	if err := in.Remove(context.Background(), m, false); err != nil {
		t.Fatal(err)
	}
	if !rec.hibernated["gitlab/gitlab-db"] {
		t.Error("the database of a removed GitLab keeps running")
	}
	delete(rec.sources, "devzone-gitlab")
	if err := in.finishErasures(context.Background()); err != nil || len(rec.erased) != 0 {
		t.Errorf("erased = %v, err = %v", rec.erased, err)
	}
	password := rec.secrets["gitlab/gitlab-db-app"]["password"]
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if rec.hibernated["gitlab/gitlab-db"] || rec.secrets["gitlab/gitlab-db-app"]["password"] != password {
		t.Error("the new installation does not take back the kept database")
	}
}

func TestErasureSurvivesARestartAndEndsWithTheNamespace(t *testing.T) {
	rec, _, in, req := installed(t)
	ctx := context.Background()
	m, _ := lookup("nexus")
	if err := in.Remove(ctx, m, true); err != nil {
		t.Fatal(err)
	}
	if _, erasing := in.serviceState(); !slices.Equal(erasing, []string{"nexus"}) || len(in.wake) != 1 {
		t.Errorf("erasing = %v", erasing)
	}
	// A new agent process, with only what the cluster remembers. The Application is still going away.
	in = NewInstaller(rec)
	rec.terminating = map[string]bool{"devzone-nexus": true}
	if err := in.finishErasures(ctx); err != nil || len(rec.erased) != 0 {
		t.Fatalf("namespace deleted before the Application: %v, %v", rec.erased, err)
	}
	if err := in.Start(ctx, req); !errors.Is(err, ErrBusy) {
		t.Errorf("installation during the erasure: %v", err)
	}
	delete(rec.sources, "devzone-nexus")
	if err := in.finishErasures(ctx); err != nil || !slices.Equal(rec.erased, []string{"nexus"}) {
		t.Fatalf("erased = %v, err = %v", rec.erased, err)
	}
	if _, erasing := in.serviceState(); len(erasing) != 1 {
		t.Error("announced as done while the namespace is still there")
	}
	rec.gone = map[string]bool{"nexus": true}
	if err := in.finishErasures(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, _ := in.pendingErasures(ctx); len(pending) != 0 {
		t.Errorf("pending = %v", pending)
	}
}

// The storage of minikube forgets its volumes when the machine restarts: a reinstalled service found its old files.
func TestErasureEmptiesTheVolumesFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		end    JobState
		failed bool
	}{"emptied": {JobState{Done: true}, false}, "unreadable volume": {JobState{Failed: true, Message: "read-only"}, true}} {
		rec, _, in, _ := installed(t)
		ctx := context.Background()
		m, _ := lookup("gitlab")
		rec.volumes, rec.jobs = []Volume{{Name: "data-devzone-gitlab-0", InUse: true}, {Name: copyClaim}}, map[string]JobState{}
		if err := in.Remove(ctx, m, true); err != nil {
			t.Fatal(err)
		}
		delete(rec.sources, "devzone-gitlab")
		job := "Job gitlab/" + eraseJob
		if err := in.finishErasures(ctx); err != nil || rec.last[job] != "" || !rec.hibernated["gitlab/gitlab-db"] {
			t.Fatalf("%s: the service still writes: %v", name, err)
		}
		rec.volumes[0].InUse = false
		if err := in.finishErasures(ctx); err != nil || len(rec.erased) != 0 {
			t.Fatalf("%s: namespace deleted before its volumes are empty: %v", name, err)
		}
		if spec := rec.last[job]; !strings.Contains(spec, "data-devzone-gitlab-0") || !strings.Contains(spec, copyClaim) ||
			!strings.Contains(spec, "gitlab/gitlab-ce:") || strings.Contains(spec, `"readOnly":true`) {
			t.Errorf("%s: job = %s", name, spec)
		}
		rec.jobs[eraseJob] = tc.end
		if err := in.finishErasures(ctx); (err != nil) != tc.failed || !slices.Equal(rec.erased, []string{"gitlab"}) {
			t.Errorf("%s: erased = %v, err = %v", name, rec.erased, err)
		}
		// The namespace is going away, its job with it: no other one is asked for.
		delete(rec.jobs, eraseJob)
		delete(rec.last, job)
		if err := in.finishErasures(ctx); err != nil || rec.last[job] != "" {
			t.Errorf("%s: second job, or %v", name, err)
		}
	}
}

func TestErasureRefusesASharedNamespace(t *testing.T) {
	for name, share := range map[string]func(*recorder){
		"helm release":        func(r *recorder) { r.helm["nexus"] = true },
		"another application": func(r *recorder) { r.others = map[string]string{"nexus": "team-tool"} },
	} {
		rec, _, in, _ := installed(t)
		m, _ := lookup("nexus")
		share(rec)
		if err := in.Remove(context.Background(), m, true); !errors.Is(err, ErrNotErasable) || len(rec.deleted) != 0 {
			t.Errorf("%s: err = %v, deleted = %v", name, err, rec.deleted)
		}
	}
	// Shared after the request: the erasure is given up, nothing is deleted.
	rec, _, in, _ := installed(t)
	m, _ := lookup("nexus")
	if err := in.Remove(context.Background(), m, true); err != nil {
		t.Fatal(err)
	}
	delete(rec.sources, "devzone-nexus")
	rec.others = map[string]string{"nexus": "team-tool"}
	if err := in.finishErasures(context.Background()); !errors.Is(err, ErrNotErasable) || len(rec.erased) != 0 {
		t.Errorf("err = %v, erased = %v", err, rec.erased)
	}
	if pending, _ := in.pendingErasures(context.Background()); len(pending) != 0 {
		t.Errorf("pending = %v", pending)
	}
	zitadel, _ := lookup("zitadel")
	if err := in.Remove(context.Background(), zitadel, true); !errors.Is(err, ErrNotErasable) {
		t.Errorf("zitadel: %v", err)
	}
}

// keep runs one pass of the upkeep and returns what it changed.
func keep(t *testing.T, rec *recorder, in *Installer, corrections map[string][]time.Time) ([]string, error) {
	t.Helper()
	rec.changed, rec.created = nil, nil
	applied := len(rec.applied)
	err := in.keepServices(context.Background(), corrections, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	out := append(slices.Clone(rec.changed), rec.created...)
	for _, a := range rec.applied[applied:] {
		if strings.HasPrefix(a, "Application/") {
			out = append(out, a)
		}
	}
	return out, err
}

func TestUpkeepChangesNothingWhenNothingDiffers(t *testing.T) {
	rec, _, in, _ := installed(t)
	if got, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || len(got) != 0 {
		t.Errorf("changed = %v, err = %v", got, err)
	}
}

func TestUpkeepPutsBackEachLostSetting(t *testing.T) {
	tests := []struct {
		name, want string
		broken     func(*recorder, *roleZitadel)
	}{
		{"Traefik has a new address", "Application/devzone-monitoring", func(r *recorder, _ *roleZitadel) { r.serviceIPs["traefik/traefik"] = "10.96.0.99" }},
		{"Grafana's credentials deleted", "monitoring/grafana-oidc", func(r *recorder, _ *roleZitadel) { delete(r.secrets, "monitoring/grafana-oidc") }},
		{"GitLab's credentials unknown to Zitadel", "gitlab/gitlab-oidc", func(r *recorder, _ *roleZitadel) { r.secrets["gitlab/gitlab-oidc"]["clientId"] = "old" }},
		{"GitLab's sign-in edited", "Secret gitlab/gitlab-omnibus", func(r *recorder, _ *roleZitadel) {
			s := r.secrets["gitlab/gitlab-omnibus"]
			s["config"] = strings.Replace(s["config"], "'cid'", "'wrong'", 1)
		}},
		{"a route of Nexus deleted", "Ingress nexus/nexus-api", func(r *recorder, _ *roleZitadel) { delete(r.last, "Ingress nexus/nexus-api") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, z, in, _ := installed(t)
			tt.broken(rec, z)
			got, err := keep(t, rec, in, map[string][]time.Time{})
			if err != nil || !slices.Contains(got, tt.want) {
				t.Errorf("changed = %v, want %s, err = %v", got, tt.want, err)
			}
			if again, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || len(again) != 0 {
				t.Errorf("second pass changed %v, err = %v", again, err)
			}
		})
	}
}

// The upkeep must never decide in place of the administrator.
func TestUpkeepLeavesDecisionsAlone(t *testing.T) {
	tests := []struct {
		name string
		set  func(*recorder, *roleZitadel)
	}{
		{"another version is installed", func(r *recorder, _ *roleZitadel) {
			for _, m := range []string{"gitlab", "nexus", "monitoring"} {
				r.sources["devzone-"+m]["targetRevision"] = "0.0.1"
			}
			r.serviceIPs["traefik/traefik"] = "10.96.0.99"
		}},
		{"other values are installed", func(r *recorder, _ *roleZitadel) {
			_ = unstructured.SetNestedField(r.sources["devzone-monitoring"], "30d", "helm", "valuesObject", "prometheus", "prometheusSpec", "retention")
		}},
		{"the superadmin gave up a service", func(_ *recorder, z *roleZitadel) {
			z.grants[0].RoleKeys = []string{"portal", superadminRole}
		}},
		{"the services sleep", func(r *recorder, _ *roleZitadel) {
			r.asleep = map[string]bool{"devzone-gitlab": true, "devzone-nexus": true, "devzone-monitoring": true}
			delete(r.secrets, "monitoring/grafana-oidc")
		}},
		{"a removal is under way", func(r *recorder, _ *roleZitadel) {
			r.terminating = map[string]bool{"devzone-gitlab": true, "devzone-nexus": true, "devzone-monitoring": true}
			delete(r.secrets, "monitoring/grafana-oidc")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, z, in, _ := installed(t)
			tt.set(rec, z)
			roles := slices.Clone(z.grants[0].RoleKeys)
			if got, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || len(got) != 0 {
				t.Errorf("changed = %v, err = %v", got, err)
			}
			if !slices.Equal(z.grants[0].RoleKeys, roles) {
				t.Errorf("roles = %v, want %v", z.grants[0].RoleKeys, roles)
			}
		})
	}
	rec, _, in, _ := installed(t)
	in.phase = PhaseInstalling
	delete(rec.secrets, "monitoring/grafana-oidc")
	if got, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || len(got) != 0 {
		t.Errorf("during an installation: changed = %v, err = %v", got, err)
	}
}

func TestUpkeepNeverReplacesTheKeyOfTheData(t *testing.T) {
	rec, _, in, _ := installed(t)
	delete(rec.secrets, "gitlab/gitlab-db-app")
	if got, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || len(got) != 0 {
		t.Errorf("changed = %v, err = %v", got, err)
	}
	if notices, _ := in.serviceState(); !strings.Contains(notices["gitlab"], "gitlab/gitlab-db-app") || notices["nexus"] != "" {
		t.Errorf("notices = %v", notices)
	}
}

func TestUpkeepDuringAZitadelOutageTouchesNothing(t *testing.T) {
	rec, z, in, _ := installed(t)
	z.down = true
	before := len(rec.secrets)
	got, err := keep(t, rec, in, map[string][]time.Time{})
	if err == nil || len(got) != 0 || len(rec.secrets) != before {
		t.Errorf("changed = %v, err = %v", got, err)
	}
}

func TestUpkeepStopsAfterThreeCorrectionsWithinAnHour(t *testing.T) {
	rec, _, in, _ := installed(t)
	corrections := map[string][]time.Time{}
	for i := range 4 {
		delete(rec.secrets, "monitoring/grafana-oidc")
		got, err := keep(t, rec, in, corrections)
		if err != nil {
			t.Fatal(err)
		}
		if fixed := slices.Contains(got, "monitoring/grafana-oidc"); fixed != (i < 3) {
			t.Errorf("pass %d: changed = %v", i+1, got)
		}
	}
	if notices, _ := in.serviceState(); notices["monitoring"] == "" {
		t.Error("nothing says that the upkeep gave up")
	}
	in.sleep(correctionWindow + time.Minute)
	if got, _ := keep(t, rec, in, corrections); !slices.Contains(got, "monitoring/grafana-oidc") {
		t.Errorf("an hour later: changed = %v", got)
	}
}

// Platforms installed before devzone-services existed.
func TestUpkeepFindsTheRequestOfAnOlderInstallation(t *testing.T) {
	rec, _, in, _ := installed(t)
	delete(rec.configMaps, ArgoNamespace+"/"+servicesConfigMap)
	delete(rec.secrets, "monitoring/grafana-oidc")
	if got, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || !slices.Contains(got, "monitoring/grafana-oidc") {
		t.Errorf("changed = %v, err = %v", got, err)
	}
	delete(rec.configMaps, ArgoNamespace+"/"+accessConfigMap)
	if got, err := keep(t, rec, in, map[string][]time.Time{}); err != nil || len(got) != 0 {
		t.Errorf("without a known domain: changed = %v, err = %v", got, err)
	}
}

// What the removal and the upkeep read and write in the cluster.
func TestKubeServiceCalls(t *testing.T) {
	ctx := context.Background()
	object := func(api, kind, namespace, name string) *unstructured.Unstructured {
		meta := map[string]any{"name": name}
		if namespace != "" {
			meta["namespace"] = namespace
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": api, "kind": kind, "metadata": meta}}
	}
	m, _ := lookup("nexus")
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		appResource: "ApplicationList", databaseResource: "ClusterList", namespaceResource: "NamespaceList", secretResource: "SecretList",
	}, Application(m, Request{Domain: "example.org"}), object("postgresql.cnpg.io/v1", "Cluster", "gitlab", gitlabDatabase),
		object("v1", "Namespace", "", "nexus"), object("v1", "Secret", "nexus", "x"))
	k := &Kube{dyn: dyn}

	source, found, err := k.ApplicationSource(ctx, "devzone-nexus")
	if err != nil || !found || source["targetRevision"] != m.Version {
		t.Errorf("source = %v, %v, %v", source, found, err)
	}
	if _, found, err := k.ApplicationSource(ctx, "devzone-gitlab"); err != nil || found {
		t.Errorf("absent: %v, %v", found, err)
	}
	if apps, err := k.ApplicationsIn(ctx, "nexus"); err != nil || !slices.Equal(apps, []string{"devzone-nexus"}) {
		t.Errorf("applications = %v, %v", apps, err)
	}
	for _, on := range []bool{false, true, true, false} {
		if err := k.HibernateDatabase(ctx, "gitlab", gitlabDatabase, on); err != nil {
			t.Fatal(err)
		}
		db, _ := dyn.Resource(databaseResource).Namespace("gitlab").Get(ctx, gitlabDatabase, metav1.GetOptions{})
		if got := db.GetAnnotations()[hibernationAnnotation] == "on"; got != on {
			t.Errorf("hibernated = %v, want %v", got, on)
		}
	}
	if err := k.HibernateDatabase(ctx, "gitlab", "absent", true); err != nil {
		t.Errorf("absent database: %v", err)
	}
	for range 2 {
		if err := k.DeleteSecret(ctx, "nexus", "x"); err != nil {
			t.Errorf("secret: %v", err)
		}
	}
	if gone, err := k.DeleteNamespace(ctx, "nexus"); err != nil || gone {
		t.Errorf("first call: gone = %v, %v", gone, err)
	}
	if gone, err := k.DeleteNamespace(ctx, "nexus"); err != nil || !gone {
		t.Errorf("second call: gone = %v, %v", gone, err)
	}
}

// After a restart, the agent must still say what was installed without it: the console offered Traefik again.
func TestAgentFindsWhatWasInstalledWithoutIt(t *testing.T) {
	rec, _, _, _ := adoptedGitlab(t)
	in := NewInstaller(rec)
	if err := in.findExternal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := in.External(); !slices.Equal(got, []string{"traefik", "cert-manager", "cloudnative-pg", "zitadel", "sso"}) {
		t.Errorf("external = %v", got)
	}
	rec.helm = nil
	in.phase = PhaseInstalling
	if err := in.findExternal(context.Background()); err != nil || len(in.External()) != 5 {
		t.Errorf("list changed during an installation: %v, %v", in.External(), err)
	}
	in = NewInstaller(&recorder{})
	if err := in.findExternal(context.Background()); err != nil || len(in.External()) != 0 {
		t.Errorf("empty cluster: external = %v, err = %v", in.External(), err)
	}
}
