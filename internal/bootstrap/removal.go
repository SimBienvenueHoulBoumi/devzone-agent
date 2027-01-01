package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// eraseConfigMap : effacements demandés et pas finis (namespace argocd), une clé par module. Pourquoi dans le cluster :
// un redémarrage de l'agent ne doit pas laisser des données dont l'administrateur a demandé l'effacement.
const eraseConfigMap = "devzone-erase"

// services : modules destinés aux utilisateurs, seuls dans leur namespace, que l'agent entretient et peut effacer.
// dataSecrets : sans eux les données ne se rouvrent plus ; ils ne sont jamais recréés sur un service déjà installé.
var services = map[string]struct{ dataSecrets []string }{
	"gitlab":     {[]string{"gitlab-db-app", "gitlab-root"}},
	"nexus":      {[]string{"nexus-root", nexusKeySecret}},
	"monitoring": {[]string{"grafana-admin"}},
}

// ErrNotErasable : les données de ce module ne peuvent pas être effacées par la console.
var ErrNotErasable = errors.New("data cannot be erased")

func erasable(module string) bool {
	_, ok := services[module]
	return ok
}

// ParseRemoval lit « module=gitlab » (données gardées) ou « module=gitlab;data=erase ».
func ParseRemoval(params string) (Module, bool, error) {
	name, data, chosen := strings.Cut(params, ";data=")
	if chosen && data != "erase" {
		return Module{}, false, fmt.Errorf("params: expected module=…[;data=erase]")
	}
	m, err := ParseModule(name)
	if err != nil {
		return Module{}, false, err
	}
	if chosen && !erasable(m.Name) {
		return Module{}, false, fmt.Errorf("%w: %q", ErrNotErasable, m.Name)
	}
	return m, chosen, nil
}

// Remove supprime l'Application du module, dont le finalizer d'Argo CD retire les ressources, et arrête sa base.
// Volumes, base et secrets restent : une nouvelle installation les reprend. Avec erase, KeepServices supprime ensuite
// le namespace du service. Refusé (ErrBusy) pendant une installation, qui pourrait le recréer.
func (in *Installer) Remove(ctx context.Context, m Module, erase bool) error {
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if busy {
		return ErrBusy
	}
	if updating, err := in.updating(ctx); err != nil || updating {
		return errors.Join(err, busyIf(updating))
	}
	defer in.exclusive()()
	in.notice(m.Name, "")
	if erase {
		if err := in.checkErasable(ctx, m); err != nil {
			return err
		}
		pending, err := in.pendingErasures(ctx)
		if err != nil {
			return err
		}
		// La copie part avec le namespace : il n'y a plus de version à laquelle revenir.
		if err := in.forgetUpdate(ctx, m.Name); err != nil {
			return err
		}
		// Noté avant tout retrait : à partir d'ici l'effacement va à son terme, même si l'agent redémarre.
		if err := in.saveErasures(ctx, append(pending, m.Name)); err != nil {
			return err
		}
		select {
		case in.wake <- struct{}{}:
		default:
		}
	}
	if err := in.cluster.DeleteApplication(ctx, ApplicationName(m)); err != nil {
		if erase {
			return nil // repris par KeepServices.
		}
		return err
	}
	if db, ok := serviceDatabases[m.Name]; ok && !erase {
		return in.cluster.HibernateDatabase(ctx, m.Namespace, db, true)
	}
	return nil
}

// checkErasable refuse un module hors liste, et un namespace qui contient autre chose que ce service.
func (in *Installer) checkErasable(ctx context.Context, m Module) error {
	if !erasable(m.Name) {
		return fmt.Errorf("%w: %q", ErrNotErasable, m.Name)
	}
	helm, err := in.cluster.HelmReleasePresent(ctx, m.Namespace, "")
	if err != nil {
		return err
	}
	apps, err := in.cluster.ApplicationsIn(ctx, m.Namespace)
	if err != nil {
		return err
	}
	if helm || slices.ContainsFunc(apps, func(name string) bool { return name != ApplicationName(m) }) {
		return fmt.Errorf("%w: namespace %s holds another installation", ErrNotErasable, m.Namespace)
	}
	return nil
}

// pendingErasures lit les effacements demandés et pas finis.
func (in *Installer) pendingErasures(ctx context.Context) ([]string, error) {
	data, _, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, eraseConfigMap)
	if err != nil {
		return nil, fmt.Errorf("pending erasures: %w", err)
	}
	var out []string
	for name := range data {
		if erasable(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// saveErasures remplace la liste des effacements en cours.
func (in *Installer) saveErasures(ctx context.Context, modules []string) error {
	data := map[string]any{}
	for _, name := range modules {
		data[name] = "pending"
	}
	if err := in.cluster.Apply(ctx, agentConfigMap(eraseConfigMap, data)); err != nil {
		return fmt.Errorf("pending erasures: %w", err)
	}
	in.setErasing(modules)
	return nil
}

func (in *Installer) setErasing(modules []string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.erasing = slices.Compact(slices.Sorted(slices.Values(modules)))
}

// agentConfigMap : état gardé par l'agent dans le namespace argocd.
func agentConfigMap(name string, data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": name, "namespace": ArgoNamespace, "labels": map[string]any{ManagedLabel: "true"}},
		"data":     data,
	}}
}

// finishErasures avance les effacements demandés : l'Application d'abord, puis le namespace et ses volumes. Chaque
// passage reprend où en est le cluster ; un module n'est rayé que lorsque son namespace a disparu.
func (in *Installer) finishErasures(ctx context.Context) error {
	pending, err := in.pendingErasures(ctx)
	if err != nil {
		return err
	}
	in.setErasing(pending)
	if len(pending) == 0 {
		return nil
	}
	var errs []error
	var left []string
	for _, name := range pending {
		done, err := in.eraseStep(ctx, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("erase %s: %w", name, err))
		}
		if !done {
			left = append(left, name)
		}
	}
	if len(left) != len(pending) {
		errs = append(errs, in.saveErasures(ctx, left))
	}
	return errors.Join(errs...)
}

// eraseStep fait un pas ; done : il n'y a plus rien à faire pour ce module.
func (in *Installer) eraseStep(ctx context.Context, name string) (done bool, err error) {
	m, _ := lookup(name)
	if err := in.checkErasable(ctx, m); err != nil {
		// Le namespace a reçu autre chose depuis la demande : rien n'est effacé.
		return errors.Is(err, ErrNotErasable), err
	}
	apps, err := in.cluster.ApplicationsIn(ctx, m.Namespace)
	if err != nil {
		return false, err
	}
	if len(apps) > 0 {
		return false, in.cluster.DeleteApplication(ctx, ApplicationName(m))
	}
	return in.cluster.DeleteNamespace(ctx, m.Namespace)
}
