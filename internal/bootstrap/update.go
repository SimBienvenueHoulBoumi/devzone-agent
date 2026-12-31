package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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

// stepLimits : au-delà, l'étape a échoué. GitLab a jusqu'à 20 minutes pour démarrer, une fois son image téléchargée.
var stepLimits = map[string]time.Duration{
	StepStopping: 15 * time.Minute, StepCopying: 2 * time.Hour, StepApplying: 15 * time.Minute, StepStarting: 45 * time.Minute,
}

var (
	// ErrAsleep : un service en veille est d'abord réveillé.
	ErrAsleep = errors.New("service asleep")
	// ErrNoVersion : rien de plus récent à installer, ou aucune version à laquelle revenir.
	ErrNoVersion = errors.New("no version to move to")
)

// appImages : image du logiciel, quand sa version ne suit pas celle du chart.
var appImages = map[string]string{"gitlab": gitlabImage, "nexus": "sonatype/nexus3"}

// chartApps : version livrée par les charts installés avant que l'étiquette de l'image soit épinglée.
var chartApps = map[string]string{"nexus 5.28.0": "3.98.3"}

// savedVersion : version d'avant la dernière mise à jour, à laquelle revenir. Data : une copie des volumes existe.
type savedVersion struct {
	Version string         `json:"version"`
	Source  map[string]any `json:"source"`
	Data    bool           `json:"data"`
}

// serviceUpdate : mise à jour d'un service. Back : retour à la version précédente.
type serviceUpdate struct {
	Step  string        `json:"step,omitempty"`
	Back  bool          `json:"back,omitempty"`
	From  string        `json:"from,omitempty"`
	To    string        `json:"to,omitempty"`
	Since time.Time     `json:"since"`
	Job   string        `json:"job,omitempty"`
	Error string        `json:"error,omitempty"`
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

// ParseUpdate lit « module=gitlab;to=new » ou « module=gitlab;to=previous ».
func ParseUpdate(params string) (m Module, back bool, err error) {
	name, to, ok := strings.Cut(params, ";to=")
	if !ok || (to != "new" && to != "previous") {
		return Module{}, false, fmt.Errorf("params: expected module=…;to=new or previous")
	}
	if m, err = ParseModule(name); err != nil {
		return Module{}, false, err
	}
	if !erasable(m.Name) {
		return Module{}, false, fmt.Errorf("%w: %q is updated with the base", ErrUnknownModule, m.Name)
	}
	return m, to == "previous", nil
}

// cleanVersion retire d'une étiquette d'image ce qui n'est pas la version du logiciel.
func cleanVersion(tag string) string {
	return strings.TrimSuffix(strings.TrimSuffix(tag, "-ce.0"), "-ubi")
}

// serviceVersion lit la version demandée par la source d'une Application ; vide si elle n'est pas reconnue.
func serviceVersion(module string, source map[string]any) string {
	chart, _ := source["targetRevision"].(string)
	image, ok := appImages[module]
	if !ok {
		return chart
	}
	values, _, _ := unstructured.NestedMap(source, "helm", "valuesObject")
	if module == "nexus" {
		if tag, _, _ := unstructured.NestedString(values, "image", "tag"); tag != "" {
			return cleanVersion(tag)
		}
		return chartApps[module+" "+chart]
	}
	return cleanVersion(imageTag(values, image))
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
	if _, ok := appImages[module]; ok {
		return cleanVersion(appVersion(module))
	}
	return pinned(module)
}

// versionsOf renvoie la version en place d'un service, et celle à proposer si elle est plus récente.
func versionsOf(module string, source map[string]any) (current, available string) {
	if !erasable(module) {
		return "", ""
	}
	current = serviceVersion(module, source)
	if known := knownVersion(module); older(current, known) {
		available = known
	}
	return current, available
}

// flawed : la version précède le correctif d'une faille publiée.
func flawed(module, version string) bool { return older(version, versions.Fixes[module]) }

// older compare deux versions X.Y.Z ; faux si l'une n'est pas lisible.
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
	return out, len(out) == 3
}

// keepsVersion : le service est en place dans une version plus ancienne, et sa mise à jour n'a pas été demandée.
func (in *Installer) keepsVersion(ctx context.Context, m Module) (bool, error) {
	if in.newVersion || !erasable(m.Name) {
		return false, nil
	}
	source, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
	if err != nil || !found {
		return false, err
	}
	_, available := versionsOf(m.Name, source)
	return available != "", nil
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

// Update demande la mise à jour d'un service, ou son retour à la version précédente (back). KeepServices en fait les
// étapes. Refusé (ErrBusy) pendant une autre opération.
func (in *Installer) Update(ctx context.Context, m Module, back bool) error {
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
	if anyActive(updates) || contains(erasures, m.Name) {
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
	current, available := versionsOf(m.Name, source)
	next := serviceUpdate{Step: StepStopping, Back: back, From: current, To: available, Since: in.now(), Saved: u.Saved, Torn: u.Torn}
	if back {
		if u.Saved == nil {
			return ErrNoVersion
		}
		next.To = u.Saved.Version
	} else if available == "" {
		return ErrNoVersion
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
	if m.Name == "gitlab" {
		if err := in.cluster.HibernateDatabase(ctx, gitlabNamespace, gitlabDatabase, false); err != nil {
			return err
		}
	}
	if standbyWorkloads[m.Name][1] == "" {
		return nil
	}
	return in.setAsleep(ctx, m, false)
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
		if err := in.resume(ctx, m); err != nil {
			return u, err
		}
		u.Step = StepStarting
		return u, nil
	case StepStarting:
		ready, err := in.cluster.ApplicationReady(ctx, ApplicationName(m))
		if w := standbyWorkloads[m.Name]; err == nil && ready && w[1] != "" {
			ready, err = in.cluster.WorkloadReady(ctx, w[0], w[1])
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
	w := standbyWorkloads[m.Name]
	if w[1] == "" {
		return in.giveUp(ctx, m, u, "this service holds volumes that cannot be copied"), nil
	}
	images, err := in.cluster.WorkloadImages(ctx, w[0], w[1])
	if err != nil {
		return u, err
	}
	i := slices.IndexFunc(images, func(image string) bool { return strings.Contains(image, appImages[m.Name]+":") })
	if i < 0 {
		return u, fmt.Errorf("image of %s not found", m.Name)
	}
	if err := in.setAsleep(ctx, m, true); err != nil {
		return u, err
	}
	if m.Name == "gitlab" {
		// GitLab d'abord : arrêtée la première, sa base perdrait ses dernières écritures.
		if slices.ContainsFunc(volumes, func(v Volume) bool { return v.InUse && !strings.HasPrefix(v.Name, gitlabDatabase) }) {
			return u, nil
		}
		if err := in.cluster.HibernateDatabase(ctx, gitlabNamespace, gitlabDatabase, true); err != nil {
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

// copyJob copie les volumes d'un service arrêté, ou les remet. Il tourne avec l'image du service, déjà dans le cluster et
// dans le registre d'une installation hors ligne ; root, pour lire et rendre les fichiers à leurs propriétaires.
func copyJob(m Module, name, image string, volumes []Volume, back bool) *unstructured.Unstructured {
	script := copyScript
	if back {
		script = restoreScript
	}
	mounts := []any{map[string]any{"name": "copy", "mountPath": "/copy", "readOnly": back}}
	claims := []any{map[string]any{"name": "copy", "persistentVolumeClaim": map[string]any{"claimName": copyClaim}}}
	for i, v := range volumes {
		id := fmt.Sprintf("data-%d", i)
		mounts = append(mounts, map[string]any{"name": id, "mountPath": "/data/" + v.Name, "readOnly": !back})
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
	if got := serviceVersion(m.Name, source); got != knownVersion(m.Name) {
		return fmt.Errorf("version %q still in place", got)
	}
	return nil
}
