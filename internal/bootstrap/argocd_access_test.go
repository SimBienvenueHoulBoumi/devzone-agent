package bootstrap

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// accessCluster keeps the objects applied by the access manager, in order.
type accessCluster struct {
	*recorder
	managed []*unstructured.Unstructured
}

func (c *accessCluster) ApplyAs(ctx context.Context, manager string, obj *unstructured.Unstructured) error {
	if manager == AccessFieldManager {
		c.managed = append(c.managed, obj)
	}
	return c.Apply(ctx, obj)
}

func (c *accessCluster) find(kind, name string) *unstructured.Unstructured {
	for _, o := range c.managed {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	return nil
}

// argocdCluster : an adopted platform, seen through its access manager.
func argocdCluster(t *testing.T) (*accessCluster, *roleZitadel, *Installer, Request) {
	t.Helper()
	rec, z, in, req := adoptedGitlab(t)
	c := &accessCluster{recorder: rec}
	in.cluster = c
	return c, z, in, req
}

func TestArgoCDOpensWithTheSingleSignOn(t *testing.T) {
	c, z, in, req := argocdCluster(t)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if w := in.Warnings(); len(w) != 0 {
		t.Fatalf("warnings = %v", w)
	}
	cm := c.find("ConfigMap", "argocd-cm")
	if cm == nil {
		t.Fatal("argocd-cm not set")
	}
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	if data["url"] != "https://argocd.example.org" || data["admin.enabled"] != "false" {
		t.Errorf("argocd-cm = %v", data)
	}
	for _, want := range []string{"issuer: https://zitadel.example.org\n", "clientSecret: $argocd-oidc:clientSecret\n", "rootCA: |\n  LINE1\n  LINE2\n"} {
		if !strings.Contains(data["oidc.config"], want) {
			t.Errorf("oidc.config lacks %q:\n%s", want, data["oidc.config"])
		}
	}
	var parsed struct {
		RootCA       string `json:"rootCA"`
		ClientSecret string `json:"clientSecret"`
	}
	if err := yaml.Unmarshal([]byte(data["oidc.config"]), &parsed); err != nil || parsed.RootCA != "LINE1\nLINE2\n" || parsed.ClientSecret == "" {
		t.Errorf("oidc.config unreadable by Argo CD: %v %+v", err, parsed)
	}
	rbac, _, _ := unstructured.NestedString(c.find("ConfigMap", "argocd-rbac-cm").Object, "data", "policy.csv")
	if rbac != "g, argocd-admin, role:admin\ng, argocd-read, role:readonly\n" {
		t.Errorf("policy = %q", rbac)
	}
	// The address is published last, once the sign-in is in place and the local account closed.
	last := c.managed[len(c.managed)-1]
	if last.GetKind() != "Ingress" || last.GetAnnotations()["devzone.dev/roles"] != "argocd-read,argocd-admin" ||
		last.GetAnnotations()["gethomepage.dev/name"] != "Argo CD" {
		t.Errorf("last = %s %v", last.GetKind(), last.GetAnnotations())
	}
	if !contains(z.grants[0].RoleKeys, "argocd-admin") || contains(z.grants[1].RoleKeys, "argocd-admin") || contains(z.grants[1].RoleKeys, "argocd-read") {
		t.Errorf("grants = %+v, want the roles for the superadmin only", z.grants)
	}
}

// Reapplying the manifest must not reopen the local account nor restore the sample address.
func TestArgoCDManifestLeavesTheSignInAlone(t *testing.T) {
	objs, err := decode(argocdManifest)
	if err != nil {
		t.Fatal(err)
	}
	dropAccessKeys(objs)
	seen := 0
	for _, o := range objs {
		keys, ok := argocdOwnKeys[o.GetName()]
		if !ok || o.GetKind() != "ConfigMap" {
			continue
		}
		seen++
		data, _, _ := unstructured.NestedStringMap(o.Object, "data")
		for _, k := range keys {
			if _, ok := data[k]; ok {
				t.Errorf("%s still sets %s", o.GetName(), k)
			}
		}
		if o.GetName() == "argocd-rbac-cm" && (data["policy.default"] != "" || data["scopes"] != "[groups]") {
			t.Errorf("rbac = %v, want nothing by default and the groups scope", data)
		}
	}
	if seen != len(argocdOwnKeys) {
		t.Errorf("%d config maps found, want %d", seen, len(argocdOwnKeys))
	}
}

func TestArgoCDStaysClosedWithoutTheSingleSignOn(t *testing.T) {
	c, _, in, _ := argocdCluster(t)
	delete(c.configMaps, adoptionKey)
	req, err := ParseRequest("modules=traefik;domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(c.managed) != 0 || len(in.Warnings()) != 0 {
		t.Errorf("managed = %d, warnings = %v", len(c.managed), in.Warnings())
	}
}

func TestArgoCDIsRetriedAfterZitadelComesBack(t *testing.T) {
	c, z, in, req := argocdCluster(t)
	z.down = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Zitadel down blocked the install: %v", err)
	}
	if len(c.managed) != 0 || in.Warnings()[argocdAccess] == "" {
		t.Fatalf("managed = %d, warnings = %v", len(c.managed), in.Warnings())
	}
	z.down = false
	in.phase = PhaseDone
	in.retryWarned(context.Background(), req, in.runs)
	if len(in.Warnings()) != 0 || c.find("Ingress", "argocd-server") == nil {
		t.Errorf("warnings = %v", in.Warnings())
	}
}

// Without its certificate the address stays closed: the sign-in could not check Zitadel.
func TestArgoCDStaysClosedWithoutItsCertificate(t *testing.T) {
	c, _, in, req := argocdCluster(t)
	c.noCertificates = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(c.managed) != 0 || !strings.Contains(in.Warnings()[argocdAccess], "not issued") {
		t.Errorf("managed = %d, warnings = %v", len(c.managed), in.Warnings())
	}
}

func TestArgoCDInstalledByHelmIsLeftAlone(t *testing.T) {
	c, _, in, req := argocdCluster(t)
	c.helm[ArgoNamespace] = true
	in.openArgoCD(context.Background(), mustResolve(t, in, req))
	if len(c.managed) != 0 || len(in.Warnings()) != 0 {
		t.Errorf("managed = %d, warnings = %v", len(c.managed), in.Warnings())
	}
}

func mustResolve(t *testing.T, in *Installer, req Request) Request {
	t.Helper()
	resolved, err := in.resolveAdoption(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}
