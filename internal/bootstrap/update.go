package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// updatesConfigMap : mises à jour de service (namespace argocd) ; un agent redémarré reprend où il en était.
	updatesConfigMap = "devzone-updates"
	// copyClaim : volume qui garde la copie des données d'un service, dans son namespace.
	copyClaim = "devzone-copy"
	copyLabel = "devzone.dev/copy"
)

// Étapes d'une mise à jour. Sans étape, la dernière est finie.
const (
	StepStopping = "stopping"
	StepCopying  = "copying"
	StepApplying = "applying"
	StepStarting = "starting"
	StepFailed   = "failed"
)

// Cibles d'une mise à jour, à côté d'une version précise : la plus récente, ou celle d'avant.
const (
	ToNew      = "new"
	ToPrevious = "previous"
)

// stepLimits : au-delà, l'étape a échoué. GitLab a jusqu'à 20 minutes pour démarrer, une fois son image téléchargée.
var stepLimits = map[string]time.Duration{
	StepStopping: 15 * time.Minute, StepCopying: 2 * time.Hour, StepApplying: 15 * time.Minute, StepStarting: 45 * time.Minute,
}

// placingLimit : attente au plus qu'Argo CD pose la nouvelle version ; ensuite, le service est relancé quand même.
const placingLimit = 3 * time.Minute

var (
	// ErrAsleep : un service en veille est d'abord réveillé.
	ErrAsleep = errors.New("service asleep")
	// ErrNoVersion : rien de plus récent à installer, ou aucune version à laquelle revenir.
	ErrNoVersion = errors.New("no version to move to")
)

// tagVersion : version du logiciel, en tête de l'étiquette de son image (19.6.4-ce.0, 18.7-system-trixie).
var tagVersion = regexp.MustCompile(`^\d+\.\d+(\.\d+)?`)

// savedVersion : version d'avant la dernière mise à jour, à laquelle revenir. Data : une copie des volumes existe.
type savedVersion struct {
	Version string         `json:"version"`
	Source  map[string]any `json:"source"`
	Data    bool           `json:"data"`
}

// serviceUpdate : mise à jour d'un service. Back : retour à la version précédente.
type serviceUpdate struct {
	Step  string    `json:"step,omitempty"`
	Back  bool      `json:"back,omitempty"`
	From  string    `json:"from,omitempty"`
	To    string    `json:"to,omitempty"`
	Since time.Time `json:"since"`
	Job   string    `json:"job,omitempty"`
	Error string    `json:"error,omitempty"`
	// Tag : étiquette de l'image demandée ; vide, celle de cet agent.
	Tag   string        `json:"tag,omitempty"`
	Saved *savedVersion `json:"saved,omitempty"`
	// Torn : une remise en place a échoué, les volumes sont à moitié écrits ; seul un nouveau retour est permis.
	Torn bool `json:"torn,omitempty"`
}

// UpdateStatus : mise à jour en cours, ou en échec, rapportée à la console.
type UpdateStatus struct {
	Step  string `json:"step"`
	Back  bool   `json:"back,omitempty"`
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Error string `json:"error,omitempty"`
}

func (u serviceUpdate) active() bool { return u.Step != "" && u.Step != StepFailed }

func (u serviceUpdate) status() *UpdateStatus {
	if u.Step == "" {
		return nil
	}
	return &UpdateStatus{Step: u.Step, Back: u.Back, From: u.From, To: u.To, Error: shortMessage(u.Error)}
}

// previous : version à laquelle revenir ; vide pendant une mise à jour.
func (u serviceUpdate) previous() string {
	if u.Saved == nil || u.active() {
		return ""
	}
	return u.Saved.Version
}

// ParseUpdate lit « module=gitlab;to=new », « to=previous » ou « to=19.7.0 ».
func ParseUpdate(params string) (m Module, to string, err error) {
	name, to, ok := strings.Cut(params, ";to=")
	if _, version := numbers(to); !ok || (to != ToNew && to != ToPrevious && !version) {
		return Module{}, "", fmt.Errorf("params: expected module=…;to=new, previous or a version")
	}
	if m, err = ParseModule(name); err != nil {
		return Module{}, "", err
	}
	if !erasable(m.Name) {
		return Module{}, "", fmt.Errorf("%w: %q is updated with the base", ErrUnknownModule, m.Name)
	}
	if to != ToNew && to != ToPrevious && strings.Count(to, ".") != strings.Count(knownVersion(m.Name), ".") {
		return Module{}, "", fmt.Errorf("params: %q is not a version of %s", to, m.Name)
	}
	return m, to, nil
}

// cleanVersion lit la version du logiciel dans l'étiquette de son image ; vide si elle n'en porte pas.
func cleanVersion(tag string) string {
	return tagVersion.FindString(tag)
}

// serviceTag lit l'étiquette de l'image d'un service dans la source de son Application ; vide si le chart la choisit.
func serviceTag(module string, source map[string]any) string {
	app, ok := versions.Apps[module]
	if !ok {
		return ""
	}
	values, _, _ := unstructured.NestedMap(source, "helm", "valuesObject")
	tag := imageTag(values, app.Image)
	if tag == "" {
		// Valeurs qui ne changent que l'étiquette : le dépôt reste celui du chart.
		tag, _, _ = unstructured.NestedString(values, "image", "tag")
	}
	return tag
}

// serviceVersion lit la version demandée par la source d'une Application ; vide si elle n'est pas reconnue.
func serviceVersion(module string, source map[string]any) string {
	chart, _ := source["targetRevision"].(string)
	app, ok := versions.Apps[module]
	if !ok {
		return chart
	}
	if tag := serviceTag(module, source); tag != "" {
		return cleanVersion(tag)
	}
	return app.Charts[chart]
}

// imageTag cherche dans des valeurs l'étiquette de l'image repository, d'où qu'elle soit tirée.
func imageTag(v any, repository string) string {
	switch v := v.(type) {
	case map[string]any:
		if r, _ := v["repository"].(string); r == repository || strings.HasSuffix(r, "/"+repository) {
			tag, _ := v["tag"].(string)
			return tag
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if tag := imageTag(v[k], repository); tag != "" {
				return tag
			}
		}
	case string:
		// Image d'un seul tenant (base CloudNativePG), tirée au besoin d'un autre registre.
		if name, tag := splitImage(v); name == repository || strings.HasSuffix(name, "/"+repository) {
			return tag
		}
	case []any:
		for _, item := range v {
			if tag := imageTag(item, repository); tag != "" {
				return tag
			}
		}
	}
	return ""
}

// knownVersion : version que cet agent installe.
func knownVersion(module string) string {
	if _, ok := versions.Apps[module]; ok {
		return cleanVersion(appVersion(module))
	}
	return pinned(module)
}

// versionsOf renvoie la version en place d'un service, et celles à proposer, de la plus récente à la plus ancienne.
func (t Tried) versionsOf(module string, source map[string]any) (current string, choices []string) {
	if !erasable(module) {
		return "", nil
	}
	current = serviceVersion(module, source)
	return current, t.choices(module, current)
}

// older compare deux versions X.Y.Z, ou X.Y comme PostgreSQL ; faux si l'une n'est pas lisible.
func older(a, b string) bool {
	x, okX := numbers(a)
	y, okY := numbers(b)
	return okX && okY && slices.Compare(x, y) < 0
}

func numbers(version string) ([]int, bool) {
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out[i] = n
	}
	return out, len(out) == 3 || len(out) == 2
}

// keepsVersion : le service est en place dans une autre version, et sa mise à jour n'a pas été demandée.
// Pourquoi aussi une version plus récente : choisie dans la liste publiée, elle ne doit jamais redescendre, ses données
// ne se liraient plus.
func (in *Installer) keepsVersion(ctx context.Context, m Module) (bool, error) {
	if in.newVersion || !erasable(m.Name) {
		return false, nil
	}
	source, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
	if err != nil || !found {
		return false, err
	}
	current := serviceVersion(m.Name, source)
	return current != "" && current != knownVersion(m.Name), nil
}

func busyIf(busy bool) error {
	if busy {
		return ErrBusy
	}
	return nil
}

// loadUpdates lit les mises à jour gardées dans le cluster.
func (in *Installer) loadUpdates(ctx context.Context) (map[string]serviceUpdate, error) {
	data, _, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, updatesConfigMap)
	if err != nil {
		return nil, fmt.Errorf("service updates: %w", err)
	}
	out := map[string]serviceUpdate{}
	for name, raw := range data {
		var u serviceUpdate
		if !erasable(name) || json.Unmarshal([]byte(raw), &u) != nil {
			continue
		}
		out[name] = u
	}
	in.mu.Lock()
	in.updates = out
	in.mu.Unlock()
	return maps.Clone(out), nil
}

// saveUpdates remplace les mises à jour gardées dans le cluster.
func (in *Installer) saveUpdates(ctx context.Context, updates map[string]serviceUpdate) error {
	data := map[string]any{}
	for name, u := range updates {
		raw, err := json.Marshal(u)
		if err != nil {
			return err
		}
		data[name] = string(raw)
	}
	if err := in.cluster.Apply(ctx, agentConfigMap(updatesConfigMap, data)); err != nil {
		return fmt.Errorf("service updates: %w", err)
	}
	in.mu.Lock()
	in.updates = maps.Clone(updates)
	in.mu.Unlock()
	return nil
}

// updating indique si une mise à jour avance, d'après le cluster.
func (in *Installer) updating(ctx context.Context) (bool, error) {
	updates, err := in.loadUpdates(ctx)
	if err != nil {
		return false, err
	}
	return anyActive(updates), nil
}

func anyActive(updates map[string]serviceUpdate) bool {
	for _, u := range updates {
		if u.active() {
			return true
		}
	}
	return false
}

// anyUpdate : comme updating, d'après la dernière lecture.
func (in *Installer) anyUpdate() bool { return anyActive(in.serviceUpdates()) }

func (in *Installer) serviceUpdates() map[string]serviceUpdate {
	in.mu.Lock()
	defer in.mu.Unlock()
	return maps.Clone(in.updates)
}

// forgetUpdate oublie la version précédente d'un service dont les données s'effacent.
func (in *Installer) forgetUpdate(ctx context.Context, module string) error {
	updates, err := in.loadUpdates(ctx)
	if err != nil {
		return err
	}
	if _, ok := updates[module]; !ok {
		return nil
	}
	delete(updates, module)
	return in.saveUpdates(ctx, updates)
}

// Update demande la mise à jour d'un service vers to : la version la plus récente (ToNew), une version proposée, ou celle
// d'avant (ToPrevious). KeepServices en fait les étapes. Refusé (ErrBusy) pendant une autre opération.
func (in *Installer) Update(ctx context.Context, m Module, to string) error {
	back := to == ToPrevious
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if busy {
		return ErrBusy
	}
	defer in.exclusive()()
	updates, err := in.loadUpdates(ctx)
	if err != nil {
		return err
	}
	erasures, err := in.pendingErasures(ctx)
	if err != nil {
		return err
	}
	if _, erasing := erasures[m.Name]; erasing || anyActive(updates) {
		return ErrBusy
	}
	source, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
	if err != nil {
		return err
	}
	if !found {
		return ErrNotInstalled
	}
	u := updates[m.Name]
	if u.Torn && !back {
		return ErrBusy
	}
	if asleep, err := in.asleep(ctx, m.Name); err != nil {
		return err
	} else if asleep && !u.Torn {
		return ErrAsleep
	}
	tried := in.triedVersions()
	current, choices := tried.versionsOf(m.Name, source)
	next := serviceUpdate{Step: StepStopping, Back: back, From: current, Since: in.now(), Saved: u.Saved, Torn: u.Torn}
	if back {
		if u.Saved == nil {
			return ErrNoVersion
		}
		next.To = u.Saved.Version
	} else {
		if to == ToNew && len(choices) > 0 {
			to = choices[0]
		}
		if !contains(choices, to) {
			return ErrNoVersion
		}
		next.To, next.Tag = to, tried.tag(m.Name, to)
	}
	updates[m.Name] = next
	if err := in.saveUpdates(ctx, updates); err != nil {
		return err
	}
	select {
	case in.wake <- struct{}{}:
	default:
	}
	return nil
}

// advanceUpdates fait avancer les mises à jour demandées ; chaque étape est gardée avant la suivante.
func (in *Installer) advanceUpdates(ctx context.Context, logger *slog.Logger) error {
	updates, err := in.loadUpdates(ctx)
	if err != nil || !anyActive(updates) {
		return err
	}
	defer in.exclusive()()
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(updates)) {
		u := updates[name]
		if !u.active() {
			continue
		}
		m, _ := lookup(name)
		next, err := in.updateStep(ctx, m, u)
		if err != nil {
			errs = append(errs, fmt.Errorf("update %s: %w", name, err))
			if in.now().Sub(u.Since) < stepLimits[u.Step] {
				continue
			}
			next = in.giveUp(ctx, m, u, err.Error())
		} else if next.Step == u.Step && in.now().Sub(u.Since) >= stepLimits[u.Step] {
			next = in.giveUp(ctx, m, u, u.Step+" took too long")
		}
		if next.Step == u.Step {
			continue
		}
		next.Since = in.now()
		updates[name] = next
		if err := in.saveUpdates(ctx, updates); err != nil {
			return errors.Join(append(errs, err)...)
		}
		logger.Info("service update", "module", name, "from", next.From, "to", next.To, "step", firstNonEmpty(next.Step, "done"), "err", next.Error)
	}
	return errors.Join(errs...)
}

// giveUp arrête la mise à jour. Avant que la nouvelle version soit appliquée, le service repart comme il était ; une
// copie remise à moitié ne peut pas démarrer : il reste arrêté, et le retour peut être redemandé.
func (in *Installer) giveUp(ctx context.Context, m Module, u serviceUpdate, reason string) serviceUpdate {
	restored := u.Back && u.Step == StepCopying
	u.Torn = u.Torn || restored
	if u.Step != StepStarting && !u.Torn {
		if err := in.resume(ctx, m); err != nil {
			reason += "; not started again: " + err.Error()
		}
	}
	u.Step, u.Error, u.Job = StepFailed, reason, ""
	return u
}

// resume relance le service et sa base.
func (in *Installer) resume(ctx context.Context, m Module) error {
	if db, ok := serviceDatabases[m.Name]; ok {
		if err := in.cluster.HibernateDatabase(ctx, m.Namespace, db, false); err != nil {
			return err
		}
	}
	if standbyWorkloads[m.Name][1] == "" {
		return nil
	}
	return in.setAsleep(ctx, m, false, false)
}

// updateStep fait un pas et renvoie l'état suivant ; la même étape, il faut attendre.
func (in *Installer) updateStep(ctx context.Context, m Module, u serviceUpdate) (serviceUpdate, error) {
	switch u.Step {
	case StepStopping:
		return in.stopForUpdate(ctx, m, u)
	case StepCopying:
		job, found, err := in.cluster.JobState(ctx, m.Namespace, u.Job)
		switch {
		case err != nil:
			return u, err
		case !found:
			return in.giveUp(ctx, m, u, "the copy was deleted"), nil
		case job.Failed:
			return in.giveUp(ctx, m, u, "data not copied: "+firstNonEmpty(job.Message, "unknown reason")), nil
		case !job.Done:
			return u, nil
		}
		if !u.Back {
			source, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
			if err != nil || !found {
				return u, errors.Join(err, errMissing(found))
			}
			u.Saved = &savedVersion{Version: u.From, Source: source, Data: true}
		}
		u.Step, u.Job = StepApplying, ""
		return u, nil
	case StepApplying:
		if err := in.applyVersion(ctx, m, u); err != nil {
			return u, err
		}
		// Relancé avant qu'Argo CD ait posé la nouvelle version, le service démarrerait d'abord avec l'ancienne.
		if placed, err := in.placed(ctx, m, u.To); err != nil || (!placed && in.now().Sub(u.Since) < placingLimit) {
			return u, err
		}
		if err := in.resume(ctx, m); err != nil {
			return u, err
		}
		u.Step = StepStarting
		return u, nil
	case StepStarting:
		ready, err := in.cluster.ApplicationReady(ctx, ApplicationName(m))
		if err == nil && ready && standbyWorkloads[m.Name][1] != "" {
			_, ready, err = in.workload(ctx, m.Name)
		}
		if err != nil || !ready {
			return u, err
		}
		if u.Back {
			// La copie vient d'être reprise : le service vit de nouveau avec cette version.
			u.Saved, u.Torn = nil, false
		}
		u.Step, u.Error = "", ""
		return u, nil
	}
	return u, fmt.Errorf("unknown step %q", u.Step)
}

// placed indique si la charge arrêtée porte déjà l'image de cette version.
func (in *Installer) placed(ctx context.Context, m Module, version string) (bool, error) {
	if standbyWorkloads[m.Name][1] == "" {
		return true, nil
	}
	images, _, err := in.workload(ctx, m.Name)
	return slices.ContainsFunc(images, func(image string) bool {
		_, tag, found := strings.Cut(image, appImage(m.Name)+":")
		return found && cleanVersion(tag) == version
	}), err
}

func errMissing(found bool) error {
	if found {
		return nil
	}
	return ErrNotInstalled
}

// stopForUpdate arrête le service et sa base, puis lance la copie de ses volumes, ou leur remise en place.
func (in *Installer) stopForUpdate(ctx context.Context, m Module, u serviceUpdate) (serviceUpdate, error) {
	volumes, err := in.cluster.Volumes(ctx, m.Namespace)
	if err != nil {
		return u, err
	}
	volumes = slices.DeleteFunc(volumes, func(v Volume) bool { return v.Name == copyClaim })
	if len(volumes) == 0 {
		// Rien à copier : les métriques ne gardent pas de volume.
		if !u.Back {
			source, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
			if err != nil || !found {
				return u, errors.Join(err, errMissing(found))
			}
			u.Saved = &savedVersion{Version: u.From, Source: source}
		}
		u.Step = StepApplying
		return u, nil
	}
	if standbyWorkloads[m.Name][1] == "" {
		return in.giveUp(ctx, m, u, "this service holds volumes that cannot be copied"), nil
	}
	images, _, err := in.workload(ctx, m.Name)
	if err != nil {
		return u, err
	}
	i := slices.IndexFunc(images, func(image string) bool { return strings.Contains(image, appImage(m.Name)+":") })
	if i < 0 {
		return u, fmt.Errorf("image of %s not found", m.Name)
	}
	if err := in.setAsleep(ctx, m, true, false); err != nil {
		return u, err
	}
	if db, ok := serviceDatabases[m.Name]; ok {
		// Le service d'abord : arrêtée la première, sa base perdrait ses dernières écritures.
		if slices.ContainsFunc(volumes, func(v Volume) bool { return v.InUse && !strings.HasPrefix(v.Name, db) }) {
			return u, nil
		}
		if err := in.cluster.HibernateDatabase(ctx, m.Namespace, db, true); err != nil {
			return u, err
		}
	}
	if slices.ContainsFunc(volumes, func(v Volume) bool { return v.InUse }) {
		return u, nil
	}
	if !u.Back {
		if err := in.ensureCopyClaim(ctx, m, volumes); err != nil {
			return u, err
		}
		// La copie d'avant est remplacée : on ne peut plus y revenir.
		u.Saved = nil
	}
	u.Job = fmt.Sprintf("%s-%d", copyClaim, in.now().Unix())
	if err := in.cluster.Apply(ctx, copyJob(m, u.Job, images[i], volumes, u.Back)); err != nil {
		return u, err
	}
	u.Step = StepCopying
	return u, nil
}

// ensureCopyClaim crée le volume des copies, grand comme tous ceux du service ; il est ensuite réutilisé.
func (in *Installer) ensureCopyClaim(ctx context.Context, m Module, volumes []Volume) error {
	var total int64
	for _, v := range volumes {
		total += v.Bytes
	}
	return in.cluster.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": copyClaim, "namespace": m.Namespace, "labels": map[string]any{ManagedLabel: "true"}},
		"spec": map[string]any{
			"accessModes": []any{"ReadWriteOnce"},
			"resources":   map[string]any{"requests": map[string]any{"storage": strconv.FormatInt(total, 10)}},
		},
	}})
}

// Copie : la place est vérifiée avant ; « done » n'est écrit qu'à la fin, une copie coupée ne sera jamais remise.
const copyScript = `set -eu
rm -rf /copy/done /copy/data
need=$(du -sk /data | cut -f1)
free=$(df -Pk /copy | tail -n 1 | tr -s ' ' | cut -d ' ' -f 4)
if [ "$free" -lt $((need + need / 10 + 102400)) ]; then
  echo "not enough free space: $((need / 1024)) MB to copy, $((free / 1024)) MB free"; exit 1
fi
mkdir /copy/data
cp -a /data/. /copy/data/
sync
touch /copy/done`

const restoreScript = `set -eu
[ -e /copy/done ] || { echo "no complete copy"; exit 1; }
for v in /data/*; do [ -d "/copy/data/${v##*/}" ] || { echo "volume ${v##*/} is not in the copy"; exit 1; }; done
for v in /data/*; do
  rm -rf "$v"/* "$v"/.[!.]* "$v"/..?*
  cp -a "/copy/data/${v##*/}/." "$v/"
done
sync`

// copyJob copie les volumes d'un service arrêté, ou les remet.
func copyJob(m Module, name, image string, volumes []Volume, back bool) *unstructured.Unstructured {
	script := copyScript
	if back {
		script = restoreScript
	}
	return volumeJob(m, name, image, script, volumes, true, !back)
}

// volumeJob lance script sur les volumes d'un service arrêté (/data/<volume>), avec celui des copies (/copy) si copies ;
// keep : les volumes du service ne sont que lus. Il tourne avec l'image du service, déjà dans le cluster et dans le
// registre d'une installation hors ligne ; root, pour lire et rendre les fichiers à leurs propriétaires.
func volumeJob(m Module, name, image, script string, volumes []Volume, copies, keep bool) *unstructured.Unstructured {
	var mounts, claims []any
	if copies {
		mounts = append(mounts, map[string]any{"name": "copy", "mountPath": "/copy", "readOnly": !keep})
		claims = append(claims, map[string]any{"name": "copy", "persistentVolumeClaim": map[string]any{"claimName": copyClaim}})
	}
	for i, v := range volumes {
		id := fmt.Sprintf("data-%d", i)
		mounts = append(mounts, map[string]any{"name": id, "mountPath": "/data/" + v.Name, "readOnly": keep})
		claims = append(claims, map[string]any{"name": id, "persistentVolumeClaim": map[string]any{"claimName": v.Name}})
	}
	labels := map[string]any{ManagedLabel: "true", copyLabel: m.Name}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": name, "namespace": m.Namespace, "labels": labels},
		"spec": map[string]any{
			"backoffLimit": int64(1), "activeDeadlineSeconds": int64(stepLimits[StepCopying].Seconds()),
			"ttlSecondsAfterFinished": int64(86400),
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"restartPolicy": "Never", "automountServiceAccountToken": false,
					"containers": []any{map[string]any{
						"name": "copy", "image": image, "command": []any{"sh", "-c", script},
						"terminationMessagePolicy": "FallbackToLogsOnError",
						"securityContext": map[string]any{
							"runAsUser": int64(0), "runAsNonRoot": false, "allowPrivilegeEscalation": false,
							"capabilities": map[string]any{"drop": []any{"ALL"}, "add": []any{"CHOWN", "DAC_OVERRIDE", "FOWNER"}},
						},
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "100m", "memory": "128Mi"},
							"limits":   map[string]any{"memory": "1Gi"},
						},
						"volumeMounts": mounts,
					}},
					"volumes": claims,
				},
			},
		},
	}}
}

// applyVersion applique la version demandée, avec le même code qu'une installation, ou la source gardée avant la mise
// à jour ; le service est relancé ensuite.
func (in *Installer) applyVersion(ctx context.Context, m Module, u serviceUpdate) error {
	ctx, cancel := context.WithTimeout(ctx, stepLimits[StepApplying])
	defer cancel()
	req, known, err := in.installedRequest(ctx)
	if err != nil {
		return err
	}
	if !known {
		return errors.New("domain of the platform unknown")
	}
	if u.Back {
		app := Application(m, req)
		app.Object["spec"].(map[string]any)["source"] = u.Saved.Source
		return in.cluster.Apply(ctx, app)
	}
	target := knownVersion(m.Name)
	if u.Tag != "" {
		target = u.To
		req.tags = map[string]string{m.Name: u.Tag}
	}
	in.setZitadelService(req.ZitadelService)
	pass := &Installer{cluster: in.cluster, now: in.now, sleep: in.sleep, zitadel: in.zitadel, nexus: in.nexus, registry: in.registry,
		zitadelService: req.ZitadelService, newVersion: true}
	if err := pass.installModule(ctx, m, req); err != nil {
		return err
	}
	if w := pass.Warnings()[m.Name]; w != "" {
		return errors.New(w)
	}
	source, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
	if err != nil || !found {
		return errors.Join(err, errMissing(found))
	}
	if got := serviceVersion(m.Name, source); got != target {
		return fmt.Errorf("version %q still in place", got)
	}
	return nil
}
