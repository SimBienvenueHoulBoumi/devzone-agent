package deploy_test

import (
	"bytes"
	"io"
	"os"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"
)

type manifestRule struct {
	APIGroups       []string `json:"apiGroups"`
	Resources       []string `json:"resources"`
	ResourceNames   []string `json:"resourceNames"`
	NonResourceURLs []string `json:"nonResourceURLs"`
	Verbs           []string `json:"verbs"`
}

type manifestDoc struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules   []manifestRule `json:"rules"`
	RoleRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"roleRef"`
	Subjects []struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"subjects"`
}

func decodeManifest(t *testing.T) []manifestDoc {
	t.Helper()
	return decodeFile(t, "devzone-agent.yaml")
}

func decodeFile(t *testing.T, name string) []manifestDoc {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var docs []manifestDoc
	for {
		var doc manifestDoc
		err := dec.Decode(&doc)
		if err == io.EOF {
			return docs
		}
		if err != nil {
			t.Fatalf("decode manifest: %v", err)
		}
		docs = append(docs, doc)
	}
}

func TestManifestRBACIsLimitedToReads(t *testing.T) {
	var clusterRole, role *manifestDoc
	roles := 0
	for _, doc := range decodeManifest(t) {
		d := doc
		switch d.Kind {
		case "ClusterRole":
			clusterRole = &d
			roles++
		case "Role":
			role = &d
			roles++
		}
	}
	if roles != 2 || clusterRole == nil || role == nil {
		t.Fatalf("found %d role documents, want one ClusterRole and one Role", roles)
	}
	if clusterRole.Metadata.Name != "devzone-agent" || role.Metadata.Name != "devzone-agent" || role.Metadata.Namespace != "devzone-agent" {
		t.Fatalf("unexpected role metadata: clusterRole=%+v role=%+v", clusterRole.Metadata, role.Metadata)
	}

	wantClusterRole := []manifestRule{
		{APIGroups: []string{""}, Resources: []string{"nodes", "namespaces", "pods", "events"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses", "ingressclasses"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"storage.k8s.io"}, Resources: []string{"storageclasses"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"metrics.k8s.io"}, Resources: []string{"nodes", "pods"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"argoproj.io"}, Resources: []string{"applications"}, Verbs: []string{"get", "list"}},
		{NonResourceURLs: []string{"/version"}, Verbs: []string{"get"}},
	}
	if !reflect.DeepEqual(clusterRole.Rules, wantClusterRole) {
		t.Errorf("ClusterRole rules = %+v, want %+v", clusterRole.Rules, wantClusterRole)
	}

	wantRole := []manifestRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"devzone-agent"}, Verbs: []string{"get", "update"}},
		// Mise à jour demandée depuis la console (#222) : son propre déploiement seulement.
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, ResourceNames: []string{"devzone-agent"}, Verbs: []string{"get", "patch"}},
	}
	if !reflect.DeepEqual(role.Rules, wantRole) {
		t.Errorf("Role rules = %+v, want %+v", role.Rules, wantRole)
	}
}

// The opt-in manifest lets the agent act as devzone-installer only, and nothing else (#29).
func TestInstallerManifestOnlyAllowsImpersonatingTheInstaller(t *testing.T) {
	docs := decodeFile(t, "devzone-installer.yaml")
	kinds := map[string]manifestDoc{}
	for _, d := range docs {
		kinds[d.Kind] = d
	}
	if len(docs) != 4 {
		t.Fatalf("documents = %d, want ServiceAccount, ClusterRoleBinding, Role, RoleBinding", len(docs))
	}
	role := kinds["Role"]
	want := []manifestRule{{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{"devzone-installer"}, Verbs: []string{"impersonate"}}}
	if !reflect.DeepEqual(role.Rules, want) || role.Metadata.Namespace != "devzone-agent" {
		t.Errorf("Role = %+v", role)
	}
	rb := kinds["RoleBinding"]
	if rb.RoleRef.Name != role.Metadata.Name || len(rb.Subjects) != 1 || rb.Subjects[0].Name != "devzone-agent" {
		t.Errorf("RoleBinding = %+v", rb)
	}
	crb := kinds["ClusterRoleBinding"]
	if len(crb.Subjects) != 1 || crb.Subjects[0].Name != "devzone-installer" || crb.Subjects[0].Namespace != "devzone-agent" {
		t.Errorf("ClusterRoleBinding subjects = %+v, want devzone-installer only", crb.Subjects)
	}
	if kinds["ServiceAccount"].Metadata.Name != "devzone-installer" {
		t.Errorf("ServiceAccount = %+v", kinds["ServiceAccount"].Metadata)
	}
}

// The agent's own manifest never grants impersonation: without the opt-in, bootstrap is impossible.
func TestAgentManifestGrantsNoImpersonation(t *testing.T) {
	for _, d := range decodeManifest(t) {
		for _, r := range d.Rules {
			for _, v := range r.Verbs {
				if v == "impersonate" || v == "*" {
					t.Errorf("%s %s grants %q", d.Kind, d.Metadata.Name, v)
				}
			}
		}
	}
}
