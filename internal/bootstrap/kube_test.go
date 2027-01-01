package bootstrap

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery/cached/memory"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/restmapper"
	clienttesting "k8s.io/client-go/testing"
)

// The API announces a new type a few seconds after its CRD is established: applying an object before that fails.
func TestCRDEstablishedWaitsForTheTypeToBeServed(t *testing.T) {
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": cnpgClusterCRD},
		"spec":     map[string]any{"group": "postgresql.cnpg.io", "names": map[string]any{"kind": "Cluster"}},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Established", "status": "True"}}},
	}}
	fake := &clienttesting.Fake{Resources: []*metav1.APIResourceList{{GroupVersion: "v1"}}}
	k := &Kube{
		dyn:    dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crd),
		mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(&discoveryfake.FakeDiscovery{Fake: fake})),
	}
	if ok, err := k.CRDEstablished(context.Background(), cnpgClusterCRD); err != nil || ok {
		t.Fatalf("type not announced yet: %v, %v", ok, err)
	}
	fake.Resources = append(fake.Resources, &metav1.APIResourceList{
		GroupVersion: "postgresql.cnpg.io/v1",
		APIResources: []metav1.APIResource{{Name: "clusters", Kind: "Cluster", Namespaced: true}},
	})
	if ok, err := k.CRDEstablished(context.Background(), cnpgClusterCRD); err != nil || !ok {
		t.Fatalf("type announced: %v, %v", ok, err)
	}
}
