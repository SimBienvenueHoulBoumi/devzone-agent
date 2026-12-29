package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// StandbyFieldManager : gestionnaire des champs de la mise en veille. Pourquoi distinct de FieldManager : une
	// installation ne réveille pas le service, et le réveil rend les champs sans avoir à retenir l'ancienne valeur.
	StandbyFieldManager = "devzone-standby"
	// AsleepAnnotation : sur l'Application d'un module en veille ; seule trace, lue aussi par les sondes.
	AsleepAnnotation = "devzone.dev/asleep"
)

// ErrNotInstalled : le module n'a pas d'Application (absent, ou installé hors devzone).
var ErrNotInstalled = errors.New("module not installed")

// standbyReplicas : modules qui peuvent être mis en veille, et l'endroit du nombre de répliques dans leurs valeurs.
// Pourquoi cette liste : la plateforme fonctionne sans eux ; les autres modules la portent.
var standbyReplicas = map[string][]string{
	"gitlab": {"controllers", "gitlab", "replicas"},
	"nexus":  {"replicas"},
}

// ParseStandby lit « module=gitlab;state=asleep » (ou « state=awake »).
func ParseStandby(params string) (Module, bool, error) {
	name, state, ok := strings.Cut(params, ";state=")
	if !ok || (state != "asleep" && state != "awake") {
		return Module{}, false, fmt.Errorf("params: expected module=…;state=asleep or awake")
	}
	m, err := ParseModule(name)
	if err != nil {
		return Module{}, false, err
	}
	if standbyReplicas[m.Name] == nil {
		return Module{}, false, fmt.Errorf("%w: %q cannot be put to sleep", ErrUnknownModule, m.Name)
	}
	return m, state == "asleep", nil
}

// Standby met un module en veille ou le réveille ; ses volumes restent. Argo CD arrête ou relance ensuite le service.
// Refusé (ErrBusy) pendant une installation.
func (in *Installer) Standby(ctx context.Context, m Module, asleep bool) error {
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if busy {
		return ErrBusy
	}
	_, found, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(m))
	if err != nil {
		return err
	}
	if !found {
		return ErrNotInstalled
	}
	obj, err := standbyApplication(m, asleep)
	if err != nil {
		return err
	}
	if c, ok := in.cluster.(managerApplier); ok {
		return c.ApplyAs(ctx, StandbyFieldManager, obj)
	}
	return in.cluster.Apply(ctx, obj)
}

// standbyApplication : champs de la veille seulement. Au réveil, aucun : le serveur retire ceux posés avant.
func standbyApplication(m Module, asleep bool) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": ApplicationName(m), "namespace": ArgoNamespace},
	}}
	if !asleep {
		return obj, nil
	}
	obj.SetAnnotations(map[string]string{AsleepAnnotation: "true"})
	path := append([]string{"spec", "source", "helm", "valuesObject"}, standbyReplicas[m.Name]...)
	return obj, unstructured.SetNestedField(obj.Object, int64(0), path...)
}

// asleep indique si le module est en veille ; absent, il ne l'est pas.
func (in *Installer) asleep(ctx context.Context, module string) (bool, error) {
	asleep, _, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(Module{Name: module}))
	return asleep, err
}

// isAsleep lit la trace de veille d'une Application.
func isAsleep(app *unstructured.Unstructured) bool {
	return app.GetAnnotations()[AsleepAnnotation] == "true"
}
