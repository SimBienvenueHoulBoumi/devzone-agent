package bootstrap

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

//go:embed manifests/argocd.yaml
var argocdManifest []byte

const (
	// ArgoNamespace : namespace d'Argo CD et de ses Applications.
	ArgoNamespace = "argocd"
	// ModuleLabel marque les Applications créées par l'agent, pour les suivre.
	ModuleLabel = "devzone.io/module"
	// FieldManager : gestionnaire des champs posés par l'agent (application côté serveur).
	FieldManager = "devzone-agent"
	crdWait      = 2 * time.Minute
	// runTimeout borne une installation complète ; elle ne dépend pas de la session du lien.
	runTimeout = 10 * time.Minute
)

// Phases du socle, rapportées dans chaque message de vie.
const (
	PhaseIdle       = ""
	PhaseInstalling = "installing"
	PhaseApplying   = "applying"
	PhaseDone       = "done"
	PhaseFailed     = "failed"
)

// ErrBusy : une installation est déjà en cours.
var ErrBusy = errors.New("bootstrap already running")

// Cluster est ce dont l'installation a besoin, sous le compte devzone-installer.
type Cluster interface {
	// EnsureNamespace crée le namespace s'il manque.
	EnsureNamespace(ctx context.Context, name string) error
	// Apply applique l'objet côté serveur (gestionnaire FieldManager).
	Apply(ctx context.Context, obj *unstructured.Unstructured) error
	// CRDEstablished indique si la CRD nommée est établie.
	CRDEstablished(ctx context.Context, name string) (bool, error)
	// DeleteApplication supprime l'Application Argo CD nommée ; absente, ce n'est pas une erreur.
	DeleteApplication(ctx context.Context, name string) error
}

// Installer installe le socle, une fois à la fois, et garde la phase courante pour les messages de vie.
type Installer struct {
	cluster Cluster
	sleep   func(time.Duration)

	mu      sync.Mutex
	phase   string
	failure string
	modules []string
}

// NewInstaller retourne un Installer qui agit sur cluster.
func NewInstaller(cluster Cluster) *Installer {
	return &Installer{cluster: cluster, sleep: time.Sleep}
}

// Start lance l'installation en arrière-plan ; ErrBusy si une installation est en cours.
func (in *Installer) Start(ctx context.Context, modules []Module) error {
	in.mu.Lock()
	if in.phase == PhaseInstalling || in.phase == PhaseApplying {
		in.mu.Unlock()
		return ErrBusy
	}
	in.phase, in.failure = PhaseInstalling, ""
	in.modules = names(modules)
	in.mu.Unlock()
	// Pourquoi WithoutCancel : une coupure du lien ne doit pas laisser Argo CD à moitié installé.
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runTimeout)
	go func() {
		defer cancel()
		err := in.Run(runCtx, modules)
		in.mu.Lock()
		defer in.mu.Unlock()
		if err != nil {
			in.phase, in.failure = PhaseFailed, err.Error()
			return
		}
		in.phase = PhaseDone
	}()
	return nil
}

// Remove supprime l'Application du module ; le finalizer d'Argo CD retire ensuite ses ressources.
// Refusé (ErrBusy) pendant une installation, qui pourrait la recréer.
func (in *Installer) Remove(ctx context.Context, m Module) error {
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if busy {
		return ErrBusy
	}
	return in.cluster.DeleteApplication(ctx, ApplicationName(m))
}

// ApplicationName : nom de l'Application Argo CD d'un module.
func ApplicationName(m Module) string {
	return "devzone-" + m.Name
}

// Run installe Argo CD puis les Applications des modules ; appelée par Start, exposée pour les tests.
// Ordre : namespace, CRD, attente de leur établissement, reste d'Argo CD, Applications.
func (in *Installer) Run(ctx context.Context, modules []Module) error {
	objs, err := decode(argocdManifest)
	if err != nil {
		return fmt.Errorf("argo cd manifest: %w", err)
	}
	if err := in.cluster.EnsureNamespace(ctx, ArgoNamespace); err != nil {
		return fmt.Errorf("namespace %s: %w", ArgoNamespace, err)
	}
	var crds []string
	for _, o := range objs {
		if o.GetKind() == "CustomResourceDefinition" {
			if err := in.cluster.Apply(ctx, o); err != nil {
				return fmt.Errorf("apply %s: %w", o.GetName(), err)
			}
			crds = append(crds, o.GetName())
		}
	}
	if err := in.waitCRDs(ctx, crds); err != nil {
		return err
	}
	for _, o := range objs {
		if o.GetKind() == "CustomResourceDefinition" {
			continue
		}
		if err := in.cluster.Apply(ctx, o); err != nil {
			return fmt.Errorf("apply %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	in.setPhase(PhaseApplying)
	for _, m := range modules {
		if err := in.cluster.Apply(ctx, Application(m)); err != nil {
			return fmt.Errorf("application %s: %w", m.Name, err)
		}
	}
	return nil
}

// State renvoie la phase, l'erreur éventuelle et les modules demandés.
func (in *Installer) State() (phase, failure string, modules []string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.phase, in.failure, append([]string(nil), in.modules...)
}

func (in *Installer) setPhase(p string) {
	in.mu.Lock()
	in.phase = p
	in.mu.Unlock()
}

func (in *Installer) waitCRDs(ctx context.Context, crds []string) error {
	deadline := time.Now().Add(crdWait)
	for _, name := range crds {
		for {
			ok, err := in.cluster.CRDEstablished(ctx, name)
			if err == nil && ok {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("crd %s not established", name)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			in.sleep(time.Second)
		}
	}
	return nil
}

// Application construit l'Application Argo CD d'un module : chart officiel épinglé, synchronisation automatique.
func Application(m Module) *unstructured.Unstructured {
	source := map[string]any{
		"repoURL":        m.RepoURL,
		"chart":          m.Chart,
		"targetRevision": m.Version,
	}
	if len(m.Values) > 0 {
		source["helm"] = map[string]any{"valuesObject": m.Values}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":       ApplicationName(m),
			"namespace":  ArgoNamespace,
			"labels":     map[string]any{ModuleLabel: m.Name},
			"finalizers": []any{"resources-finalizer.argocd.argoproj.io"},
		},
		"spec": map[string]any{
			"project": "default",
			"source":  source,
			"destination": map[string]any{
				"server":    "https://kubernetes.default.svc",
				"namespace": m.Namespace,
			},
			"syncPolicy": map[string]any{
				"automated":   map[string]any{"prune": true, "selfHeal": true},
				"syncOptions": []any{"CreateNamespace=true", "ServerSideApply=true"},
			},
		},
	}}
}

// decode lit un flux YAML multi-documents en objets ; les documents vides sont ignorés.
func decode(data []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []*unstructured.Unstructured
	for {
		obj := map[string]any{}
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		if len(obj) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: obj})
	}
}

func names(modules []Module) []string {
	out := make([]string, 0, len(modules))
	for _, m := range modules {
		out = append(out, m.Name)
	}
	return out
}
