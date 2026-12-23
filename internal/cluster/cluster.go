// Package cluster collecte l'état du cluster hôte : version de Kubernetes et
// nœuds prêts. Lecture seule, via le client Kubernetes de l'agent.
package cluster

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Node décrit un nœud tel qu'envoyé à la plateforme.
type Node struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
}

// Snapshot est l'état du cluster à un instant donné.
type Snapshot struct {
	KubeVersion string
	Nodes       []Node
	// Profile : profil du cluster (#28), nil s'il n'a jamais pu être lu.
	Profile *Profile
}

// Collector interroge l'API Kubernetes pour produire un Snapshot.
type Collector struct {
	client kubernetes.Interface
	now    func() time.Time
	cache  profileCache
}

// NewCollector retourne un Collector qui utilise client.
func NewCollector(client kubernetes.Interface) *Collector {
	return &Collector{client: client, now: time.Now}
}

// Snapshot lit la version du serveur (discovery, GET /version) puis la liste
// des nœuds. La liste n'est jamais nil, pour un JSON stable.
func (c *Collector) Snapshot(ctx context.Context) (Snapshot, error) {
	info, err := c.client.Discovery().ServerVersion()
	if err != nil {
		return Snapshot{}, fmt.Errorf("version de Kubernetes : %w", err)
	}
	list, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return Snapshot{}, fmt.Errorf("liste des nœuds : %w", err)
	}
	nodes := make([]Node, 0, len(list.Items))
	for _, n := range list.Items {
		nodes = append(nodes, Node{Name: n.Name, Ready: isReady(n)})
	}
	return Snapshot{
		KubeVersion: info.GitVersion,
		Nodes:       nodes,
		Profile:     c.profile(ctx, list.Items, info.GitVersion),
	}, nil
}

// isReady indique si la condition Ready du nœud vaut True.
func isReady(n corev1.Node) bool {
	for _, cond := range n.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}
