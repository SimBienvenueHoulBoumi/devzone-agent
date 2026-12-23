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
	Rules []manifestRule `json:"rules"`
}

func decodeManifest(t *testing.T) []manifestDoc {
	t.Helper()
	raw, err := os.ReadFile("devzone-agent.yaml")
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
		{NonResourceURLs: []string{"/version"}, Verbs: []string{"get"}},
	}
	if !reflect.DeepEqual(clusterRole.Rules, wantClusterRole) {
		t.Errorf("ClusterRole rules = %+v, want %+v", clusterRole.Rules, wantClusterRole)
	}

	wantRole := []manifestRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"devzone-agent"}, Verbs: []string{"get", "update"}},
	}
	if !reflect.DeepEqual(role.Rules, wantRole) {
		t.Errorf("Role rules = %+v, want %+v", role.Rules, wantRole)
	}
}
