package bootstrap

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// monitoringValuesForTest : valeurs que l'installation donnerait au chart après sa préparation.
func (in *Installer) monitoringValuesForTest(t *testing.T, req Request) map[string]any {
	t.Helper()
	resolved, err := in.resolveAdoption(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := lookup("monitoring")
	if f, ok := in.overrides["monitoring"]; ok {
		m.values = f
	}
	values, _, _ := unstructured.NestedMap(Application(m, resolved).Object, "spec", "source", "helm", "valuesObject")
	return values
}

func TestGrafanaOpensWithThePlatformSignInBehindItsRole(t *testing.T) {
	rec, z, in, _ := adoptedGitlab(t)
	req, _ := ParseRequest("modules=traefik,monitoring;domain=example.org")
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if s := rec.secrets["monitoring/grafana-oidc"]; s["client-id"] == "" || s["client-secret"] == "" {
		t.Errorf("oidc secret = %v", s)
	}
	values := in.monitoringValuesForTest(t, req)
	mw, _, _ := unstructured.NestedString(values, "grafana", "ingress", "annotations", "traefik.ingress.kubernetes.io/router.middlewares")
	if mw != "traefik-sso-grafana-user@kubernetescrd" {
		t.Errorf("middleware = %q", mw)
	}
	auto, _, _ := unstructured.NestedBool(values, "grafana", "grafana.ini", "auth.generic_oauth", "auto_login")
	if !auto {
		t.Error("grafana asks how to sign in")
	}
	if raw, _ := json.Marshal(values); strings.Contains(string(raw), rec.secrets["monitoring/grafana-oidc"]["client-secret"]) {
		t.Error("client secret written in the Application")
	}
	if !contains(z.grants[0].RoleKeys, "grafana-user") || contains(z.grants[1].RoleKeys, "grafana-user") {
		t.Errorf("grants = %+v, want the role for the superadmin only", z.grants)
	}
	if len(in.Warnings()) != 0 {
		t.Errorf("warnings = %v", in.Warnings())
	}
}

// Pourquoi : une panne de Zitadel ne doit ni bloquer la première installation, ni retirer plus tard le contrôle du rôle.
func TestMonitoringDuringAZitadelOutage(t *testing.T) {
	rec, z, in, _ := adoptedGitlab(t)
	req, _ := ParseRequest("modules=traefik,monitoring;domain=example.org")
	z.down = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if in.Warnings()["monitoring"] == "" || !strings.Contains(strings.Join(rec.applied, ","), "Application/devzone-monitoring") {
		t.Errorf("first install: warnings = %v, applied = %v", in.Warnings(), rec.applied)
	}
	z.down = false
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	n := len(rec.applied)
	z.down = true
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rec.applied[n:], ","), "Application/devzone-monitoring") || in.Warnings()["monitoring"] == "" {
		t.Error("a linked Grafana was changed during the outage")
	}
}

// Pourquoi : sans limite, un seul composant peut prendre la mémoire de toute la machine.
func TestEveryMonitoringComponentIsBounded(t *testing.T) {
	v := monitoringValues(Request{Domain: "example.org"})
	for _, path := range [][]string{
		{"alertmanager", "alertmanagerSpec"}, {"prometheus", "prometheusSpec"}, {"prometheusOperator"},
		{"kube-state-metrics"}, {"prometheus-node-exporter"}, {"grafana"}, {"grafana", "sidecar"},
	} {
		if l, _, _ := unstructured.NestedString(v, append(path, "resources", "limits", "memory")...); l == "" {
			t.Errorf("%v has no memory limit", path)
		}
	}
}

// TestDumpMonitoringValues écrit les valeurs pour un rendu avec le vrai chart (DEVZONE_DUMP_MONITORING=<fichier>).
func TestDumpMonitoringValues(t *testing.T) {
	path := os.Getenv("DEVZONE_DUMP_MONITORING")
	if path == "" {
		t.Skip("DEVZONE_DUMP_MONITORING not set")
	}
	req := Request{Domain: "light.internal", ClusterIssuer: "ca", SSONamespace: "traefik"}
	raw, _ := json.Marshal(map[string]any{"sso": monitoringValuesWith(req, "10.0.0.1"), "local": monitoringValues(req)})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
