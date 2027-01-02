package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	// automaticIdle : délai sans activité d'un service dont personne n'a réglé la veille ; tightIdle, quand la mémoire
	// manque. Pourquoi pas moins : GitLab met plusieurs minutes à revenir.
	automaticIdle, tightIdle = 30 * time.Minute, minIdle
	// roomIdle : ce délai quand un autre service démarre et que les deux ne tiennent pas ensemble.
	roomIdle = settled
	// defaultLimit : part de la mémoire du cluster, en pour cent, au-delà de laquelle elle manque.
	defaultLimit = 70
	// minLimit : le socle seul dépasse le tiers d'une petite machine ; plus bas, la mémoire manquerait toujours.
	minLimit, maxLimit = 50, 95
	// policyKey : gestion choisie, dans settingsConfigMap. Aucun module ne porte ce nom (vérifié par un test).
	policyKey = "memory"
)

// MemoryPolicy : gestion automatique de la mémoire, suivie par les services sans réglage propre.
type MemoryPolicy struct {
	Automatic bool
	Limit     int
}

// defaultPolicy : active sans rien demander. Pourquoi : une mémoire gardée par un service inutile ne se voit qu'une fois
// qu'elle manque, et personne ne règle d'avance un service qu'il n'utilise pas encore.
var defaultPolicy = MemoryPolicy{Automatic: true, Limit: defaultLimit}

func (p MemoryPolicy) String() string {
	return onOff(p.Automatic) + ";" + strconv.Itoa(p.Limit)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func parsePolicy(automatic, limit string) (MemoryPolicy, bool) {
	n, err := strconv.Atoi(limit)
	if err != nil || n < minLimit || n > maxLimit || (automatic != "on" && automatic != "off") {
		return MemoryPolicy{}, false
	}
	return MemoryPolicy{Automatic: automatic == "on", Limit: n}, true
}

// IsMemoryPolicy distingue, dans une instruction « settings », la gestion générale du réglage d'un service.
func IsMemoryPolicy(params string) bool { return strings.HasPrefix(params, "memory=") }

// ParseMemoryPolicy lit « memory=on;limit=70 ».
func ParseMemoryPolicy(params string) (MemoryPolicy, error) {
	automatic, limit, ok := strings.Cut(strings.TrimPrefix(params, "memory="), ";limit=")
	p, valid := parsePolicy(automatic, limit)
	if !ok || !valid || !IsMemoryPolicy(params) {
		return MemoryPolicy{}, fmt.Errorf("params: expected memory=on or off;limit=%d to %d", minLimit, maxLimit)
	}
	return p, nil
}

// MemoryStatus : mémoire du cluster et gestion choisie, pour les messages de vie. Used et Total en octets, absents tant
// qu'ils ne sont pas mesurés.
type MemoryStatus struct {
	Automatic bool  `json:"automatic"`
	Limit     int   `json:"limit"`
	Used      int64 `json:"used,omitempty"`
	Total     int64 `json:"total,omitempty"`
}

// tight : la mémoire du cluster, et coming qu'un service qui démarre va prendre, dépassent la limite choisie.
func (m MemoryStatus) tight(coming int64) bool {
	return m.Total > 0 && float64(m.Used+coming)*100 >= float64(m.Total)*float64(m.Limit)
}

// awakeMemory : mémoire d'un service réveillé, base comprise. Mesurée pour GitLab en mode économe (2,8 Gio) ; pour Nexus,
// entre sa réservation (1,5 Gio) et sa limite (3 Gio). Un service qui s'endort seul est ici (vérifié par un test).
var awakeMemory = map[string]int64{"gitlab": 3 << 30, "nexus": 2 << 30}

// comingMemory : ce qu'un service qui démarre va encore prendre.
func comingMemory(module string, used int64) int64 { return max(0, awakeMemory[module]-used) }

// shortDelay : délai d'un service que personne n'a réglé quand la mémoire manque ; 0, elle ne manque pas.
func (m MemoryStatus) shortDelay(coming int64) time.Duration {
	switch {
	case coming > 0 && m.tight(coming):
		return roomIdle
	case m.tight(0):
		return tightIdle
	}
	return 0
}

// memoryReader : mémoire utilisée et allouable du cluster. Sans elle, la limite ne joue pas.
type memoryReader interface {
	ClusterMemory(ctx context.Context) (used, total int64, err error)
}

// readMemory mesure la mémoire du cluster.
func (in *Installer) readMemory(ctx context.Context) error {
	r, ok := in.cluster.(memoryReader)
	if !ok {
		return nil
	}
	used, total, err := r.ClusterMemory(ctx)
	if err != nil {
		// Une ancienne mesure ferait endormir des services pour une mémoire peut-être libérée depuis.
		used, total = 0, 0
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	in.memoryUsed, in.memoryTotal = used, total
	return err
}

// memoryStatus : nil tant que la gestion n'a pas été lue dans le cluster.
func (in *Installer) memoryStatus() *MemoryStatus {
	in.mu.Lock()
	defer in.mu.Unlock()
	if !in.policyRead {
		return nil
	}
	return &MemoryStatus{Automatic: in.policy.Automatic, Limit: in.policy.Limit, Used: in.memoryUsed, Total: in.memoryTotal}
}

// SetMemoryPolicy enregistre la gestion choisie ; elle s'applique à la mesure suivante.
func (in *Installer) SetMemoryPolicy(ctx context.Context, p MemoryPolicy) error {
	defer in.exclusive()()
	all, err := in.loadSettings(ctx)
	if err != nil {
		return err
	}
	if err := in.saveSettings(ctx, all, p); err != nil {
		return err
	}
	_, err = in.loadSettings(ctx)
	return err
}

// saveSettings écrit la gestion générale et les seuls réglages choisis : les autres services la suivent.
func (in *Installer) saveSettings(ctx context.Context, all map[string]ServiceSettings, p MemoryPolicy) error {
	data := map[string]any{policyKey: p.String()}
	for name, s := range all {
		if !s.Automatic {
			data[name] = s.String()
		}
	}
	return in.cluster.Apply(ctx, agentConfigMap(settingsConfigMap, data))
}

// automaticSettings : réglages d'un service que personne n'a réglé.
func (in *Installer) automaticSettings(ctx context.Context, module string, p MemoryPolicy) (ServiceSettings, error) {
	s := ServiceSettings{Automatic: true}
	if p.Automatic && sleepsAlone(module) {
		s.Idle = automaticIdle
	}
	if !canEconomize(module) {
		return s, nil
	}
	// Le mode en place, pas celui voulu : sinon l'entretien redémarrerait un GitLab en cours d'utilisation.
	secret, found, err := in.cluster.GetSecret(ctx, gitlabNamespace, gitlabConfigSecret)
	s.Economy = p.Automatic
	if found {
		s.Economy = strings.Contains(secret["config"], gitlabEconomyStart)
	}
	return s, err
}

// economize passe en mode économe un service endormi : il le prend à son réveil, sans couper personne.
func (in *Installer) economize(ctx context.Context, module string) error {
	if !in.work.TryLock() {
		return nil
	}
	defer in.work.Unlock()
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying || in.waking[module] || in.economized[module]
	in.mu.Unlock()
	if busy {
		return nil
	}
	if updating, err := in.updating(ctx); err != nil || updating {
		return err
	}
	// Relu sous le verrou : une visite a pu le réveiller.
	if asleep, err := in.asleep(ctx, module); err != nil || !asleep {
		return err
	}
	req, known, err := in.installedRequest(ctx)
	if err != nil || !known {
		return err
	}
	m, _ := lookup(module)
	in.setZitadelService(req.ZitadelService)
	req.economy = true
	if _, err := in.keepService(ctx, m, req); err != nil {
		return fmt.Errorf("%s: economical mode: %w", module, err)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.economized == nil {
		in.economized = map[string]bool{}
	}
	in.economized[module] = true
	return nil
}

// sleepCandidate : service sans activité depuis plus que son délai.
type sleepCandidate struct {
	module string
	idle   time.Duration
	memory int64
	// early : endormi avant son délai habituel, parce que la mémoire manque.
	early bool
}

// dueForSleep : le service a dépassé son délai. Le manque de mémoire (short, 0 sans lui) ne raccourcit que celui que
// personne n'a choisi.
func dueForSleep(s ServiceSettings, idle, short time.Duration) (due, early bool) {
	if s.Idle <= 0 {
		return false, false
	}
	if idle >= s.Idle {
		return true, false
	}
	early = s.Automatic && short > 0 && idle >= short
	return early, early
}

// putToSleep endort les services inutiles, le plus gourmand d'abord. Ceux pris avant leur délai le sont un par passage :
// le premier peut suffire à libérer la mémoire.
func (in *Installer) putToSleep(ctx context.Context, candidates []sleepCandidate, logger *slog.Logger) error {
	var errs []error
	relieved := false
	for _, c := range candidates {
		if c.early && relieved {
			continue
		}
		slept, err := in.fallAsleep(ctx, c.module)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if slept {
			relieved = true
			logger.Info("service put to sleep", "module", c.module, "idle", c.idle.Round(time.Second).String(), "freed", c.memory, "memoryShort", c.early)
		}
	}
	return errors.Join(errs...)
}
