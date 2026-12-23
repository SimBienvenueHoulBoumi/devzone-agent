package cluster

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Bornes du profil : une liste ou un nom hors bornes est tronqué, jamais refusé.
const (
	maxProfileItems  = 32
	maxProfileName   = 253
	profileFreshness = 10 * time.Minute
)

// Profile décrit le cluster pour préparer le socle depuis la console (#28) :
// distribution, ressources allouables, stockage, ingress et outils déjà en place.
// Lecture seule ; les outils sont détectés par la découverte des groupes d'API
// (accessible à tout compte authentifié), sans lire les CRD.
type Profile struct {
	Distribution   string         `json:"distribution"`
	Architectures  []string       `json:"architectures"`
	Allocatable    Resources      `json:"allocatable"`
	StorageClasses []StorageClass `json:"storageClasses"`
	IngressClasses []IngressClass `json:"ingressClasses"`
	Tools          Tools          `json:"tools"`
}

// Resources : total allouable sur l'ensemble des nœuds.
type Resources struct {
	CPUMillicores int64 `json:"cpuMillicores"`
	MemoryBytes   int64 `json:"memoryBytes"`
}

// StorageClass : nom, fournisseur et classe par défaut du cluster.
type StorageClass struct {
	Name        string `json:"name"`
	Provisioner string `json:"provisioner"`
	Default     bool   `json:"default"`
}

// IngressClass : nom et contrôleur.
type IngressClass struct {
	Name       string `json:"name"`
	Controller string `json:"controller"`
}

// Tools : outils du socle déjà présents, d'après leurs groupes d'API.
type Tools struct {
	ArgoCD      bool `json:"argocd"`
	CertManager bool `json:"certManager"`
	Traefik     bool `json:"traefik"`
}

// profileCache garde le dernier profil : il change rarement, inutile de le relire à chaque battement.
type profileCache struct {
	mu      sync.Mutex
	profile *Profile
	at      time.Time
}

// profile renvoie le profil en cache s'il a moins de profileFreshness, sinon le relit.
// Une lecture en échec renvoie le dernier profil connu (ou nil) : le battement part quand même.
func (c *Collector) profile(ctx context.Context, nodes []corev1.Node, gitVersion string) *Profile {
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	now := c.now()
	if c.cache.profile != nil && now.Sub(c.cache.at) < profileFreshness {
		return c.cache.profile
	}
	p, err := c.readProfile(ctx, nodes, gitVersion)
	if err != nil {
		return c.cache.profile
	}
	c.cache.profile, c.cache.at = p, now
	return p
}

func (c *Collector) readProfile(ctx context.Context, nodes []corev1.Node, gitVersion string) (*Profile, error) {
	scs, err := c.client.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("classes de stockage : %w", err)
	}
	ics, err := c.client.NetworkingV1().IngressClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("classes d'ingress : %w", err)
	}
	groups, err := c.client.Discovery().ServerGroups()
	if err != nil {
		return nil, fmt.Errorf("groupes d'API : %w", err)
	}

	p := &Profile{
		Distribution:   distribution(nodes, gitVersion),
		Architectures:  []string{},
		StorageClasses: []StorageClass{},
		IngressClasses: []IngressClass{},
	}
	arch := map[string]bool{}
	for _, n := range nodes {
		if a := n.Status.NodeInfo.Architecture; a != "" {
			arch[a] = true
		}
		if cpu, ok := n.Status.Allocatable[corev1.ResourceCPU]; ok {
			p.Allocatable.CPUMillicores += cpu.MilliValue()
		}
		if mem, ok := n.Status.Allocatable[corev1.ResourceMemory]; ok {
			p.Allocatable.MemoryBytes += mem.Value()
		}
	}
	for a := range arch {
		p.Architectures = append(p.Architectures, a)
	}
	sort.Strings(p.Architectures)
	for _, sc := range scs.Items {
		if len(p.StorageClasses) == maxProfileItems {
			break
		}
		p.StorageClasses = append(p.StorageClasses, StorageClass{
			Name:        clip(sc.Name),
			Provisioner: clip(sc.Provisioner),
			Default:     sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true",
		})
	}
	for _, ic := range ics.Items {
		if len(p.IngressClasses) == maxProfileItems {
			break
		}
		p.IngressClasses = append(p.IngressClasses, IngressClass{Name: clip(ic.Name), Controller: clip(ic.Spec.Controller)})
	}
	for _, g := range groups.Groups {
		switch g.Name {
		case "argoproj.io":
			p.Tools.ArgoCD = true
		case "cert-manager.io":
			p.Tools.CertManager = true
		case "traefik.io", "traefik.containo.us":
			p.Tools.Traefik = true
		}
	}
	return p, nil
}

// distribution reconnaît la distribution d'après les nœuds et la version du serveur, ou « unknown ».
func distribution(nodes []corev1.Node, gitVersion string) string {
	switch {
	case strings.Contains(gitVersion, "+k3s"):
		return "k3s"
	case strings.Contains(gitVersion, "+rke2"):
		return "rke2"
	}
	for _, n := range nodes {
		provider := n.Spec.ProviderID
		switch {
		case n.Labels["minikube.k8s.io/name"] != "":
			return "minikube"
		case n.Name == "docker-desktop" || n.Name == "desktop-control-plane":
			return "docker-desktop"
		case strings.HasPrefix(provider, "kind://"):
			return "kind"
		case strings.HasPrefix(provider, "aws://") || n.Labels["eks.amazonaws.com/nodegroup"] != "":
			return "eks"
		case strings.HasPrefix(provider, "gce://"):
			return "gke"
		case strings.HasPrefix(provider, "azure://"):
			return "aks"
		}
	}
	return "unknown"
}

// clip borne la longueur d'un nom, comme l'inventaire.
func clip(s string) string {
	if len(s) > maxProfileName {
		return s[:maxProfileName]
	}
	return s
}
