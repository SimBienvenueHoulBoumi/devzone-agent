package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	"postgresql": {[]string{accessSecret}},
	"mysql":      {[]string{accessSecret}},
	"mongodb":    {[]string{accessSecret}},
	"rabbitmq":   {[]string{accessSecret}},
	"kafka":      {[]string{accessSecret}},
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
		if pending[m.Name], err = in.serviceImage(ctx, m); err != nil {
			return err
		}
		if err := in.saveErasures(ctx, pending); err != nil {
			return err
		}
		select {
		case in.wake <- struct{}{}:
		default:
		}
	}
	if err := in.cluster.DeleteApplication(ctx, ApplicationName(m)); err != nil {
		if erase {
			in.release()
			return nil // repris par KeepServices.
		}
		return err
	}
	in.release()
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

// serviceImage : image du service en place, déjà sur le nœud ; celle du catalogue s'il n'y a plus d'Application.
func (in *Installer) serviceImage(ctx context.Context, m Module) (string, error) {
	app, ok := versions.Apps[m.Name]
	if !ok {
		return "", nil
	}
	source, _, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
	if err != nil {
		return "", err
	}
	return Request{Registry: in.registry}.Image(app.Image + ":" + firstNonEmpty(serviceTag(m.Name, source), app.Tag)), nil
}

// pendingErasures lit les effacements demandés et pas finis, avec l'image qui videra les volumes de chacun.
func (in *Installer) pendingErasures(ctx context.Context) (map[string]string, error) {
	data, _, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, eraseConfigMap)
	if err != nil {
		return nil, fmt.Errorf("pending erasures: %w", err)
	}
	out := map[string]string{}
	for name, image := range data {
		if erasable(name) {
			out[name] = image
		}
	}
	return out, nil
}

// saveErasures remplace la liste des effacements en cours.
func (in *Installer) saveErasures(ctx context.Context, pending map[string]string) error {
	data := map[string]any{}
	for name, image := range pending {
		data[name] = image
	}
	if err := in.cluster.Apply(ctx, agentConfigMap(eraseConfigMap, data)); err != nil {
		return fmt.Errorf("pending erasures: %w", err)
	}
	in.setErasing(slices.Collect(maps.Keys(pending)))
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
	in.setErasing(slices.Collect(maps.Keys(pending)))
	if len(pending) == 0 {
		return nil
	}
	var errs []error
	left := maps.Clone(pending)
	for _, name := range slices.Sorted(maps.Keys(pending)) {
		done, err := in.eraseStep(ctx, name, pending[name])
		if err != nil {
			errs = append(errs, fmt.Errorf("erase %s: %w", name, err))
		}
		if done {
			delete(left, name)
		}
	}
	if len(left) != len(pending) {
		errs = append(errs, in.saveErasures(ctx, left))
	}
	return errors.Join(errs...)
}

// eraseStep fait un pas ; done : il n'y a plus rien à faire pour ce module.
func (in *Installer) eraseStep(ctx context.Context, name, image string) (done bool, err error) {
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
	if !in.emptied[name] {
		empty, err := in.emptyVolumes(ctx, m, image)
		if !empty {
			return false, err
		}
		if in.emptied == nil {
			in.emptied = map[string]bool{}
		}
		// Retenu : le namespace en cours de suppression refuserait un nouveau Job.
		in.emptied[name] = true
		if err != nil {
			// Un volume illisible ne doit pas bloquer l'effacement : le reste part, et la cause est journalisée.
			_, gone := in.cluster.DeleteNamespace(ctx, m.Namespace)
			return false, errors.Join(err, gone)
		}
	}
	if done, err = in.cluster.DeleteNamespace(ctx, m.Namespace); done {
		delete(in.emptied, name)
	}
	return done, err
}

// emptyVolumes vide les volumes d'un service retiré, copies comprises ; empty : il n'y a plus rien à attendre.
// Pourquoi ne pas s'en remettre au stockage : celui de minikube oublie ses volumes quand la machine redémarre. Leurs
// fichiers restaient sur le disque, et le service réinstallé les reprenait, avec un autre mot de passe.
func (in *Installer) emptyVolumes(ctx context.Context, m Module, image string) (empty bool, err error) {
	volumes, err := in.cluster.Volumes(ctx, m.Namespace)
	if err != nil {
		return false, err
	}
	if len(volumes) == 0 {
		return true, nil
	}
	job, found, err := in.cluster.JobState(ctx, m.Namespace, eraseJob)
	switch {
	case err != nil:
		return false, err
	case found && job.Failed:
		return true, fmt.Errorf("volumes not emptied: %s", firstNonEmpty(job.Message, "unknown reason"))
	case found:
		return job.Done, nil
	}
	if db, ok := serviceDatabases[m.Name]; ok {
		if err := in.cluster.HibernateDatabase(ctx, m.Namespace, db, true); err != nil {
			return false, err
		}
	}
	if slices.ContainsFunc(volumes, func(v Volume) bool { return v.InUse }) {
		return false, nil
	}
	if !strings.Contains(image, ":") {
		// Demande notée par un agent plus ancien.
		if image, err = in.serviceImage(ctx, m); err != nil || image == "" {
			return err == nil, err
		}
	}
	return false, in.cluster.Apply(ctx, volumeJob(m, eraseJob, image, eraseScript, volumes, false, false))
}

const (
	// eraseJob : Job qui vide les volumes d'un service avant la suppression de son namespace.
	eraseJob    = "devzone-erase"
	eraseScript = `set -eu
for v in /data/*; do
  rm -rf "$v"/* "$v"/.[!.]* "$v"/..?*
done
sync`
)
