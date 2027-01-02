package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// standbyInterval : délai entre deux mesures ; wakingInterval, pendant un réveil.
	standbyInterval, wakingInterval = time.Minute, 3 * time.Second
	// minIdle et maxIdle bornent le délai sans activité. Pourquoi 15 minutes : GitLab met plusieurs minutes à démarrer.
	minIdle, maxIdle = 15 * time.Minute, 7 * 24 * time.Hour
	// workingCPU : au-dessus, en millièmes de cœur, le service travaille même sans visite (import, ménage, indexation).
	// Mesuré au repos : 83 pour GitLab, 8 pour Nexus.
	workingCPU = 300
	// settingsConfigMap : réglages choisis dans la console ; une nouvelle installation du socle les garde.
	settingsConfigMap = "devzone-service-settings"
	// activityConfigMap : dernière activité connue. Pourquoi : un agent redémarré ou mis à jour ne remet pas le délai à zéro.
	activityConfigMap = "devzone-service-activity"
	// settled : durée sans activité à partir de laquelle elle est gardée ; une écriture par période calme suffit.
	settled = 5 * time.Minute
)

// alwaysOn : services facultatifs qui ne dorment jamais, et pourquoi. Un service est ici ou dans standbyWorkloads
// (vérifié par un test) : la mémoire d'un nouveau service n'est pas oubliée.
var alwaysOn = map[string]string{
	"monitoring": "elle mesure en continu : endormie, elle ne verrait plus les pannes",
}

// ErrNoSetting : réglage que ce service n'a pas.
var ErrNoSetting = errors.New("setting not available for this service")

// ServiceSettings : réglages d'un service. Idle : délai sans activité avant la veille ; zéro, jamais. Economy : moins de
// processus (GitLab seulement). Automatic : personne ne les a choisis, ils suivent MemoryPolicy.
type ServiceSettings struct {
	Idle      time.Duration
	Economy   bool
	Automatic bool
}

// Usage : consommation d'un namespace.
type Usage struct{ CPUMilli, Memory int64 }

// activityReader : mesures du cluster. Distinct de Cluster : sans elles, la veille automatique ne fait rien.
type activityReader interface {
	// Requests compte, par service de Traefik, les requêtes reçues depuis son démarrage. Les sondes n'y passent pas.
	Requests(ctx context.Context) (map[string]float64, error)
	// Usages : consommation par namespace.
	Usages(ctx context.Context) (map[string]Usage, error)
}

// activity : dernière mesure d'un service. idleSince : aucune activité vue depuis ; zéro, pas encore mesurée.
type activity struct {
	requests  float64
	idleSince time.Time
}

// loadActivity reprend une fois, après un démarrage, la dernière activité gardée. Le compteur a changé depuis : il y a eu
// des visites, le délai repart.
func (in *Installer) loadActivity(ctx context.Context) error {
	if in.savedActivity != nil {
		return nil
	}
	data, _, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, activityConfigMap)
	if err != nil {
		return err
	}
	in.savedActivity = map[string]string{}
	in.mu.Lock()
	defer in.mu.Unlock()
	in.activities = map[string]activity{}
	for module := range standbyWorkloads {
		count, since, _ := strings.Cut(data[module], ";")
		requests, e1 := strconv.ParseFloat(count, 64)
		idleSince, e2 := time.Parse(time.RFC3339, since)
		if e1 == nil && e2 == nil && !idleSince.After(in.now()) {
			in.savedActivity[module] = data[module]
			in.activities[module] = activity{requests, idleSince}
		}
	}
	return nil
}

// saveActivity garde la dernière activité des services calmes, si elle a changé.
func (in *Installer) saveActivity(ctx context.Context) error {
	data, changed := map[string]any{}, false
	in.mu.Lock()
	for module := range standbyWorkloads {
		a, known := in.activities[module]
		value := in.savedActivity[module]
		if known && in.now().Sub(a.idleSince) >= settled {
			value = strconv.FormatFloat(a.requests, 'f', -1, 64) + ";" + a.idleSince.UTC().Format(time.RFC3339)
		}
		if value != "" {
			data[module] = value
			changed = changed || value != in.savedActivity[module]
		}
	}
	in.mu.Unlock()
	if !changed {
		return nil
	}
	if err := in.cluster.Apply(ctx, agentConfigMap(activityConfigMap, data)); err != nil {
		return err
	}
	for module, value := range data {
		in.savedActivity[module] = value.(string)
	}
	return nil
}

// ParseSettings lit « module=gitlab;idle=7200;economy=on » (secondes ; 0, jamais en veille), ou « idle=auto;economy=auto »,
// qui rend le service à la gestion automatique.
func ParseSettings(params string) (Module, ServiceSettings, error) {
	fields := strings.Split(params, ";")
	invalid := errors.New("params: expected module=…;idle=<seconds>;economy=on or off")
	if len(fields) != 3 {
		return Module{}, ServiceSettings{}, invalid
	}
	m, err := ParseModule(fields[0])
	if err != nil {
		return Module{}, ServiceSettings{}, err
	}
	if !sleepsAlone(m.Name) {
		return Module{}, ServiceSettings{}, fmt.Errorf("%w: %q has no settings", ErrUnknownModule, m.Name)
	}
	if fields[1] == "idle=auto" && fields[2] == "economy=auto" {
		return m, ServiceSettings{Automatic: true}, nil
	}
	s, ok := parseSettings(strings.TrimPrefix(fields[1], "idle="), strings.TrimPrefix(fields[2], "economy="))
	if !ok || !strings.HasPrefix(fields[1], "idle=") || !strings.HasPrefix(fields[2], "economy=") {
		return Module{}, ServiceSettings{}, invalid
	}
	return m, s, nil
}

func parseSettings(idle, economy string) (ServiceSettings, bool) {
	seconds, err := strconv.ParseInt(idle, 10, 32)
	d := time.Duration(seconds) * time.Second
	if err != nil || (d != 0 && (d < minIdle || d > maxIdle)) || (economy != "on" && economy != "off") {
		return ServiceSettings{}, false
	}
	return ServiceSettings{Idle: d, Economy: economy == "on"}, true
}

func (s ServiceSettings) String() string {
	return fmt.Sprintf("%d;%s", int64(s.Idle/time.Second), onOff(s.Economy))
}

// canEconomize : le service a un mode économe. Pourquoi pas Nexus : sa mémoire est déjà sous le minimum de l'éditeur.
func canEconomize(module string) bool { return module == "gitlab" }

// loadSettings lit la gestion automatique, puis les réglages de chaque service : ceux choisis, sinon ceux de cette
// gestion. Un réglage illisible vaut aucun.
func (in *Installer) loadSettings(ctx context.Context) (map[string]ServiceSettings, error) {
	data, _, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, settingsConfigMap)
	if err != nil {
		return nil, err
	}
	automatic, limit, _ := strings.Cut(data[policyKey], ";")
	policy, ok := parsePolicy(automatic, limit)
	if !ok {
		policy = defaultPolicy
	}
	out := map[string]ServiceSettings{}
	for module := range standbyWorkloads {
		idle, economy, _ := strings.Cut(data[module], ";")
		s, ok := parseSettings(idle, economy)
		if !ok {
			if s, err = in.automaticSettings(ctx, module, policy); err != nil {
				return nil, err
			}
		}
		out[module] = s
	}
	in.mu.Lock()
	in.settings, in.policy, in.policyRead = out, policy, true
	in.mu.Unlock()
	return out, nil
}

// Configure enregistre les réglages d'un service ; le mode économe est appliqué aussitôt et redémarre le service, sauf en
// veille : il le prend à son réveil.
func (in *Installer) Configure(ctx context.Context, m Module, s ServiceSettings) error {
	if s.Economy && !canEconomize(m.Name) {
		return ErrNoSetting
	}
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if busy {
		return ErrBusy
	}
	if updating, err := in.updating(ctx); err != nil || updating {
		return errors.Join(err, busyIf(err == nil))
	}
	defer in.exclusive()()
	if _, found, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(m)); err != nil {
		return err
	} else if !found {
		return ErrNotInstalled
	}
	all, err := in.loadSettings(ctx)
	if err != nil {
		return err
	}
	// Rendu à la gestion automatique, le service garde son mode jusqu'à sa prochaine veille.
	changed := !s.Automatic && all[m.Name].Economy != s.Economy
	all[m.Name] = s
	in.mu.Lock()
	policy := in.policy
	in.mu.Unlock()
	if err := in.saveSettings(ctx, all, policy); err != nil {
		return err
	}
	if _, err := in.loadSettings(ctx); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	req, known, err := in.installedRequest(ctx)
	if err != nil || !known {
		return errors.Join(err, busyIf(err == nil))
	}
	in.setZitadelService(req.ZitadelService)
	_, err = in.keepService(ctx, m, req)
	return err
}

// KeepStandby mesure les services, endort ceux qui ne servent plus et tient la porte de ceux qui dorment ; rend la main
// avec ctx. allowed : opt-in du propriétaire.
func (in *Installer) KeepStandby(ctx context.Context, allowed func(context.Context) bool, logger *slog.Logger) {
	last, delay := "", wakingInterval
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-in.visited:
			timer.Stop()
		case <-timer.C:
		}
		delay = standbyInterval
		if !allowed(ctx) {
			continue
		}
		pass, cancel := context.WithTimeout(ctx, standbyInterval)
		opening, err := in.watchStandby(pass, logger)
		cancel()
		if opening {
			delay = wakingInterval
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != "" && msg != last {
			logger.Warn("standby not checked, retrying", "err", msg)
		}
		last = msg
	}
}

// watchStandby fait une mesure ; opening : un service réveillé n'est pas encore prêt.
func (in *Installer) watchStandby(ctx context.Context, logger *slog.Logger) (opening bool, err error) {
	settings, err := in.loadSettings(ctx)
	if err != nil {
		return false, err
	}
	if err := in.loadActivity(ctx); err != nil {
		return false, err
	}
	if domain, err := in.installedDomain(ctx); err == nil {
		in.mu.Lock()
		in.domain = domain
		in.mu.Unlock()
	}
	var requests map[string]float64
	var usages map[string]Usage
	var unread error
	if r, ok := in.cluster.(activityReader); ok {
		var e1, e2 error
		requests, e1 = r.Requests(ctx)
		usages, e2 = r.Usages(ctx)
		unread = errors.Join(e1, e2)
		in.mu.Lock()
		if e2 == nil {
			in.usages = usages
		}
		in.mu.Unlock()
	} else {
		unread = errors.New("no measure")
	}
	errs := []error{unread, in.readMemory(ctx)}
	memory := in.memoryStatus()
	var awake []sleepCandidate
	var coming int64
	for module, w := range standbyWorkloads {
		asleep, found, err := in.cluster.ApplicationAsleep(ctx, ApplicationName(Module{Name: module}))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !found {
			in.forget(module)
			in.setHeld(module, false)
			errs = append(errs, in.closeDoor(ctx, module))
			continue
		}
		if asleep {
			in.forget(module)
			onVisit, err := in.cluster.WakesOnVisit(ctx, ApplicationName(Module{Name: module}))
			if err != nil {
				errs = append(errs, err)
				continue
			}
			in.setHeld(module, !onVisit)
			errs = append(errs, in.openDoor(ctx, module))
			if s := settings[module]; s.Automatic && memory.Automatic && canEconomize(module) && !s.Economy {
				errs = append(errs, in.economize(ctx, module))
			}
			continue
		}
		in.setHeld(module, false)
		in.mu.Lock()
		delete(in.economized, module)
		in.mu.Unlock()
		if !sleepsAlone(module) {
			errs = append(errs, in.closeDoor(ctx, module))
			continue
		}
		ready, err := in.cluster.WorkloadReady(ctx, w[0], w[1])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ready {
			// Il démarre : la porte reste ouverte jusqu'à ce qu'il réponde, et il n'est pas tenu pour inutile.
			in.forget(module)
			if in.doorOpen(module) {
				opening = true
				coming += comingMemory(module, usages[w[0]].Memory)
			}
			continue
		}
		errs = append(errs, in.closeDoor(ctx, module))
		// Une mesure manquante vaut activité : un service n'est jamais endormi dans le doute.
		working := unread != nil || usages[w[0]].CPUMilli >= workingCPU
		idle := in.measure(module, sumRequests(requests, w[0]), working)
		awake = append(awake, sleepCandidate{module: module, idle: idle, memory: usages[w[0]].Memory})
	}
	// Après la boucle : un service qui démarre compte, quel que soit l'ordre de lecture.
	short := memory.shortDelay(coming)
	// Le cache d'abord : un service ne s'endort avant son délai que si la mémoire manque encore ensuite. Un service qui
	// démarre, lui, n'attend pas.
	recent, err := in.freeCache(ctx, memory, short > 0, logger)
	errs = append(errs, err)
	if recent && coming == 0 {
		short = 0
	}
	var candidates []sleepCandidate
	for _, c := range awake {
		var due bool
		if due, c.early = dueForSleep(settings[c.module], c.idle, short); due {
			candidates = append(candidates, c)
		}
	}
	slices.SortFunc(candidates, func(a, b sleepCandidate) int {
		return cmp.Or(cmp.Compare(b.memory, a.memory), cmp.Compare(a.module, b.module))
	})
	errs = append(errs, in.putToSleep(ctx, candidates, logger), in.saveActivity(ctx))
	return opening, errors.Join(errs...)
}

// sumRequests additionne les requêtes des services de Traefik d'un namespace (« gitlab-devzone-gitlab-80@kubernetes »).
func sumRequests(requests map[string]float64, namespace string) float64 {
	sum := 0.0
	for name, n := range requests {
		if strings.HasPrefix(name, namespace+"-") {
			sum += n
		}
	}
	return sum
}

// measure retient la mesure et renvoie la durée sans activité. Un compteur qui change, même en baisse (Traefik
// redémarré), vaut activité.
func (in *Installer) measure(module string, requests float64, working bool) time.Duration {
	in.mu.Lock()
	defer in.mu.Unlock()
	a, known := in.activities[module]
	if !known || working || a.requests != requests {
		a.idleSince = in.now()
	}
	a.requests = requests
	if in.activities == nil {
		in.activities = map[string]activity{}
	}
	in.activities[module] = a
	return in.now().Sub(a.idleSince)
}

// forget : au prochain passage, le délai repart de zéro.
func (in *Installer) forget(module string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	delete(in.activities, module)
}

// fallAsleep endort un service inutile ; sans effet (faux) pendant une autre opération.
func (in *Installer) fallAsleep(ctx context.Context, module string) (bool, error) {
	if !in.work.TryLock() {
		return false, nil
	}
	defer in.work.Unlock()
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if updating, err := in.updating(ctx); err != nil || busy || updating {
		return false, err
	}
	m, known := lookup(module)
	if !known {
		return false, ErrUnknownModule
	}
	return true, in.setAsleep(ctx, m, true, true)
}

// standbyState : réglages et mesures d'un service, pour les messages de vie.
func (in *Installer) standbyState(module, namespace string) (s ServiceSettings, memory int64, idleSince time.Time) {
	if in == nil {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.settings[module], in.usages[namespace].Memory, in.activities[module].idleSince
}
