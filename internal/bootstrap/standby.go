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
	// wakesOnVisitAnnotation : avec la précédente, sur un service endormi parce qu'il ne servait pas ; une visite le
	// réveille. Absente, un administrateur l'a mis en veille : lui seul le réveille.
	wakesOnVisitAnnotation = "devzone.dev/wakes-on-visit"
)

// ErrNotInstalled : le module n'a pas d'Application (absent, ou installé hors devzone).
var ErrNotInstalled = errors.New("module not installed")

// respectIgnored : une synchronisation garde les champs qu'Argo CD ignore, donc les 0 réplique d'un service en veille.
const respectIgnored = "RespectIgnoreDifferences=true"

// standbyWorkloads : modules qui peuvent être mis en veille, avec le namespace et le StatefulSet à arrêter (une seule réplique).
// Pourquoi cette liste : la plateforme fonctionne sans eux ; les autres modules la portent.
// Pourquoi pas les valeurs du chart : celui de Nexus fixe une réplique tant qu'il n'a pas de licence.
var standbyWorkloads = map[string][2]string{
	"gitlab":     {gitlabNamespace, "devzone-gitlab"},
	"nexus":      {nexusNamespace, nexusService},
	"postgresql": {"postgresql", postgresqlCluster},
	"mysql":      {"mysql", "devzone-mysql"},
	"mongodb":    {"mongodb", "devzone-mongodb"},
	"rabbitmq":   {"rabbitmq", "devzone-rabbitmq"},
	"kafka":      {"kafka", "devzone-kafka"},
}

// sleepsByHand : services que seul un administrateur endort et réveille, et pourquoi.
var sleepsByHand = map[string]string{
	"postgresql": noVisits, "mysql": noVisits, "mongodb": noVisits, "rabbitmq": noVisits, "kafka": noVisits,
}

// noVisits : l'activité se mesure aux visites web, et une application s'y connecte sans passer par Traefik.
const noVisits = "ses connexions ne se voient pas : il s'endormirait pendant qu'une application s'en sert"

// sleepsAlone : le service peut s'endormir de lui-même quand il ne sert pas.
func sleepsAlone(module string) bool {
	return standbyWorkloads[module][1] != "" && sleepsByHand[module] == ""
}

// serviceDatabases : base CloudNativePG d'un service, dans son namespace, arrêtée et relancée avec lui. Celle de
// PostgreSQL est le service lui-même.
var serviceDatabases = map[string]string{"gitlab": gitlabDatabase, "postgresql": postgresqlCluster}

// isDatabase : la charge du service est une base CloudNativePG, pas un StatefulSet.
func isDatabase(module string) bool {
	return serviceDatabases[module] != "" && serviceDatabases[module] == standbyWorkloads[module][1]
}

// workload lit les images de la charge d'un service, et si elle tourne dans sa dernière version.
func (in *Installer) workload(ctx context.Context, module string) (images []string, ready bool, err error) {
	w := standbyWorkloads[module]
	if isDatabase(module) {
		image, ready, err := in.cluster.Database(ctx, w[0], w[1])
		return []string{image}, ready, err
	}
	if images, err = in.cluster.WorkloadImages(ctx, w[0], w[1]); err != nil {
		return nil, false, err
	}
	ready, err = in.cluster.WorkloadReady(ctx, w[0], w[1])
	return images, ready, err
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
	if standbyWorkloads[m.Name][1] == "" {
		return Module{}, false, fmt.Errorf("%w: %q cannot be put to sleep", ErrUnknownModule, m.Name)
	}
	return m, state == "asleep", nil
}

// Standby met un module en veille ou le réveille ; ses volumes restent.
// Refusé (ErrBusy) pendant une installation.
func (in *Installer) Standby(ctx context.Context, m Module, asleep bool) error {
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if busy {
		return ErrBusy
	}
	// Des données remises à moitié (Torn) : le service ne doit pas démarrer dessus.
	if updating, err := in.updating(ctx); err != nil || updating || in.serviceUpdates()[m.Name].Torn {
		return errors.Join(err, busyIf(err == nil))
	}
	defer in.exclusive()()
	return in.setAsleep(ctx, m, asleep, false)
}

// setAsleep arrête ou relance le service ; l'appelant a l'exclusivité. onVisit : une visite pourra le réveiller.
func (in *Installer) setAsleep(ctx context.Context, m Module, asleep, onVisit bool) error {
	_, found, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(m))
	if err != nil {
		return err
	}
	if !found {
		return ErrNotInstalled
	}
	if asleep {
		// Avant l'arrêt : une Application plus ancienne n'a pas encore l'option.
		if err := in.cluster.EnsureSyncOption(ctx, ApplicationName(m), respectIgnored); err != nil {
			return err
		}
	}
	apply := in.cluster.Apply
	if c, ok := in.cluster.(managerApplier); ok {
		apply = func(ctx context.Context, obj *unstructured.Unstructured) error {
			return c.ApplyAs(ctx, StandbyFieldManager, obj)
		}
	}
	if !asleep {
		// Avant de rendre les champs : en cas d'échec, le service reste en veille et le réveil peut être redemandé.
		if err := in.scale(ctx, m.Name, 1); err != nil {
			return err
		}
	}
	if err := apply(ctx, standbyApplication(m, asleep, onVisit)); err != nil {
		return err
	}
	in.setHeld(m.Name, asleep && !onVisit)
	if asleep {
		in.release()
		return errors.Join(in.scale(ctx, m.Name, 0), in.openDoor(ctx, m.Name))
	}
	// Encore : keepAsleep a pu l'arrêter entre-temps, et Argo CD ne relance pas GitLab, dont le chart laisse le nombre vide.
	return in.scale(ctx, m.Name, 1)
}

// scale arrête (0) ou relance (1) la charge d'un module ; absente, il n'y a rien à faire.
func (in *Installer) scale(ctx context.Context, module string, replicas int64) error {
	w := standbyWorkloads[module]
	if isDatabase(module) {
		return in.cluster.HibernateDatabase(ctx, w[0], w[1], replicas == 0)
	}
	return in.cluster.ScaleStatefulSet(ctx, w[0], w[1], replicas)
}

// keepAsleep arrête de nouveau les services en veille qui ont été relancés.
// Pourquoi : une synchronisation déjà commencée au moment de la mise en veille remet une réplique.
func (in *Installer) keepAsleep(ctx context.Context) error {
	var errs []error
	for module := range standbyWorkloads {
		asleep, err := in.asleep(ctx, module)
		if err == nil && asleep {
			err = in.scale(ctx, module, 0)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s standby: %w", module, err))
		}
	}
	return errors.Join(errs...)
}

// standbyApplication : champs de la veille seulement. Au réveil, aucun : le serveur retire ceux posés avant.
func standbyApplication(m Module, asleep, onVisit bool) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": ApplicationName(m), "namespace": ArgoNamespace},
	}}
	if !asleep {
		return obj
	}
	annotations := map[string]string{AsleepAnnotation: "true"}
	if onVisit {
		annotations[wakesOnVisitAnnotation] = "true"
	}
	obj.SetAnnotations(annotations)
	if isDatabase(m.Name) {
		// L'arrêt est une annotation, qu'Argo CD ne connaît pas et laisse en place.
		return obj
	}
	w := standbyWorkloads[m.Name]
	obj.Object["spec"] = map[string]any{"ignoreDifferences": []any{map[string]any{
		"group": "apps", "kind": "StatefulSet", "namespace": w[0], "name": w[1], "jsonPointers": []any{"/spec/replicas"},
	}}}
	return obj
}

// asleep indique si le module est en veille ; absent, il ne l'est pas.
func (in *Installer) asleep(ctx context.Context, module string) (bool, error) {
	asleep, _, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(Module{Name: module}))
	return asleep, err
}

// awake indique si le service est installé et n'est pas en veille ; retiré, ses secrets gardés ne le font pas appeler.
func (in *Installer) awake(ctx context.Context, module string) (bool, error) {
	asleep, found, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(Module{Name: module}))
	return found && !asleep, err
}

// isAsleep lit la trace de veille d'une Application.
func isAsleep(app *unstructured.Unstructured) bool {
	return app.GetAnnotations()[AsleepAnnotation] == "true"
}

// wakesOnVisit indique si une visite réveille ce service en veille.
func wakesOnVisit(app *unstructured.Unstructured) bool {
	return isAsleep(app) && app.GetAnnotations()[wakesOnVisitAnnotation] == "true"
}

// setHeld retient qu'un administrateur a mis le service en veille : les visites ne le réveillent pas.
func (in *Installer) setHeld(module string, held bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.held == nil {
		in.held = map[string]bool{}
	}
	in.held[module] = held
}

func (in *Installer) isHeld(module string) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.held[module]
}
