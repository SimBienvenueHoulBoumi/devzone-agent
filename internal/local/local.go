// Package local installe devzone sur la machine de l'utilisateur (devzonectl up) : cluster minikube, console, puis
// accès depuis le navigateur. Il fait pour un nouvel utilisateur ce que infra-ansible fait pour le poste de
// développement, sans dépôt privé ni outil supplémentaire.
//
// Trois règles : rien n'est modifié avant l'accord de l'utilisateur ; une plateforme que devzonectl n'a pas créée
// n'est jamais touchée ; les droits root ne servent qu'à une commande courte (machine.go).
package local

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultName et DefaultDomain : profil minikube et domaine, comme infra-ansible.
	DefaultName   = "devzone"
	DefaultDomain = "devzone.internal"
	// Ports locaux du transfert vers Traefik, distincts de ceux d'infra-ansible (18080 et 18443).
	DefaultHTTPPort, DefaultHTTPSPort = 28080, 28443
	// ConsoleNamespace : sa présence prouve que le cluster redémarré est bien celui qui a été installé.
	ConsoleNamespace = "devzone-sentinel"
)

// Services : services au choix de l'utilisateur, avec la mémoire à prévoir (Go).
var Services = map[string]int{"gitlab": 5, "nexus": 3, "monitoring": 2,
	"postgresql": 1, "mysql": 1, "mongodb": 1, "rabbitmq": 1, "kafka": 1}

// baseMemoryGB : système du cluster, Argo CD, connexion et console.
const baseMemoryGB = 6

// maxRoomGB : mémoire prise au plus quand la machine en a davantage que les services choisis n'en demandent. Pourquoi pas
// plus : une VM remplit de cache tout ce qu'elle reçoit et ne le rend pas à macOS.
const maxRoomGB = 12

// ErrForeign : la plateforme trouvée n'a pas été créée par devzonectl up.
var ErrForeign = errors.New("this platform was not created by devzonectl up: nothing was changed")

// Exec lance les programmes de la machine ; remplacé dans les tests.
type Exec interface {
	// Output renvoie la sortie standard ; l'erreur porte la sortie d'erreur.
	Output(ctx context.Context, env []string, name string, args ...string) (string, error)
	// Run relie le programme au terminal de l'utilisateur (sudo y demande lui-même le mot de passe).
	Run(ctx context.Context, env []string, name string, args ...string) error
	LookPath(name string) (string, error)
}

// Cluster : ce que devzonectl lit dans la plateforme installée.
type Cluster interface {
	NodeReady(ctx context.Context) (bool, error)
	NamespaceExists(ctx context.Context, name string) (bool, error)
	// EnsureDNS fait pointer le domaine et ses sous-domaines vers Traefik à l'intérieur du cluster.
	EnsureDNS(ctx context.Context, domain string) error
	// Announce dépose les versions disponibles ; la console les propose, l'administrateur décide.
	Announce(ctx context.Context, release map[string]string) error
	CA(ctx context.Context) ([]byte, error)
	Password(ctx context.Context) (string, error)
}

// Platform : une plateforme locale et la machine qui la porte.
type Platform struct {
	Name, Domain        string
	HTTPPort, HTTPSPort int
	// MachineAccess : noms d'hôtes, certificat et ports 80/443 de la machine (droits root).
	MachineAccess bool
	Modules       []string
	// MemoryGB : mémoire du cluster ; 0, selon les services.
	MemoryGB int
	// totalGB : mémoire de la machine, lue par Up ; 0 si elle est illisible.
	totalGB int
	// Yes : accord donné d'avance.
	Yes bool
	// NoUpdateCheck : la console installée ne cherche pas les nouvelles versions.
	NoUpdateCheck bool
	// Release : versions connues de ce devzonectl, annoncées à une console déjà installée ; nil, rien à annoncer.
	Release map[string]string

	OS, Home string
	UID      int
	// CPUs : processeurs de la machine.
	CPUs int
	// Self : programme en cours, copié pour les services en arrière-plan.
	Self string
	Exec Exec
	In   io.Reader
	Out  io.Writer
	// Open ouvre le cluster ; Install installe la console, l'agent et les services.
	Open    func(kubeconfig, name string) (Cluster, error)
	Install func(ctx context.Context, kubeconfig, name string, modules []string) error
	// Machine : fichiers du système, sous une autre racine dans les tests.
	Machine Machine
	// Poll : délai entre deux lectures d'état.
	Poll time.Duration
	// probe : le nom répond en HTTPS, avec l'autorité et sans erreur ; busy : un programme écoute déjà sur ce port.
	probe    func(ctx context.Context, addr, host string, ca []byte) error
	argoWait time.Duration // attente d'Argo CD avant de continuer sans lui
	busy     func(addr string) bool
}

// marker : trace laissée dans le profil minikube ; elle disparaît avec lui (minikube delete).
type marker struct {
	Domain    string   `json:"domain"`
	Modules   []string `json:"modules"`
	Installed bool     `json:"installed"`
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)

// New prépare une plateforme avec les vérifications réelles du réseau.
func New(p Platform) *Platform {
	p.probe, p.busy, p.CPUs = probeHTTP, portBusy, runtime.NumCPU()
	p.argoWait = argoWait
	return &p
}

func (p *Platform) dir() string        { return filepath.Join(p.Home, ".devzone", "local", p.Name) }
func (p *Platform) kubeconfig() string { return filepath.Join(p.dir(), "kubeconfig") }
func (p *Platform) caFile() string     { return filepath.Join(p.dir(), "ca.crt") }
func (p *Platform) binary() string     { return filepath.Join(p.dir(), "devzonectl") }

// minikubeHome suit la règle de minikube pour MINIKUBE_HOME.
func (p *Platform) minikubeHome() string {
	h := os.Getenv("MINIKUBE_HOME")
	switch {
	case h == "":
		return filepath.Join(p.Home, ".minikube")
	case filepath.Base(h) == ".minikube":
		return h
	}
	return filepath.Join(h, ".minikube")
}

func (p *Platform) profileDir() string {
	return filepath.Join(p.minikubeHome(), "profiles", p.Name)
}
func (p *Platform) markerFile() string {
	return filepath.Join(p.profileDir(), "devzonectl.json")
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// load lit la trace. found faux : aucune plateforme ; ErrForeign : le profil vient d'ailleurs.
func (p *Platform) load() (m marker, found bool, err error) {
	raw, err := os.ReadFile(p.markerFile())
	if errors.Is(err, os.ErrNotExist) {
		if exists(filepath.Join(p.profileDir(), "config.json")) {
			return m, false, fmt.Errorf("minikube profile %q: %w", p.Name, ErrForeign)
		}
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, false, fmt.Errorf("%s: %w", p.markerFile(), err)
	}
	return m, true, nil
}

func (p *Platform) save(m marker) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(p.profileDir(), 0o755); err != nil {
		return err
	}
	return writeFile(p.markerFile(), raw, 0o644)
}

// writeFile remplace un fichier d'un seul coup : une coupure ne laisse jamais un fichier à moitié écrit.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".devzonectl-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Validate refuse les noms et ports qui sortiraient des fichiers de service ou de /etc/hosts.
func (p *Platform) Validate() error {
	if p.OS != "darwin" && p.OS != "linux" {
		return fmt.Errorf("devzonectl up supports macOS and Linux, not %s", p.OS)
	}
	if !nameRe.MatchString(p.Name) {
		return fmt.Errorf("invalid name %q", p.Name)
	}
	if err := (Access{Domain: p.Domain, HTTPPort: p.HTTPPort, HTTPSPort: p.HTTPSPort}).Validate(); err != nil {
		return err
	}
	for _, m := range p.Modules {
		if _, ok := Services[m]; !ok {
			return fmt.Errorf("unknown service %q: choose among %s", m, strings.Join(slices.Sorted(maps.Keys(Services)), ", "))
		}
	}
	if p.MemoryGB != 0 && p.MemoryGB < baseMemoryGB {
		return fmt.Errorf("--memory %d: at least %d GB", p.MemoryGB, baseMemoryGB)
	}
	if p.UID == 0 {
		return errors.New("run devzonectl as your own user, without sudo: it asks for your password when it needs it")
	}
	return nil
}

// memoryGB : mémoire donnée au cluster. Une VM ne s'agrandit pas : sans choix de l'utilisateur, elle prend jusqu'à la
// moitié de la machine, pour qu'un service puisse être ajouté plus tard.
func (p *Platform) memoryGB() int {
	if p.MemoryGB != 0 {
		return p.MemoryGB
	}
	return max(p.neededGB(), min(p.totalGB/2, maxRoomGB))
}

// neededGB : le choix de l'utilisateur, sinon ce que demandent les services.
func (p *Platform) neededGB() int {
	if p.MemoryGB != 0 {
		return p.MemoryGB
	}
	total := baseMemoryGB
	for _, m := range p.Modules {
		total += Services[m]
	}
	return total
}

func (p *Platform) say(format string, args ...any) { fmt.Fprintf(p.Out, format+"\n", args...) }

// confirm pose la question et n'accepte que la réponse attendue.
func (p *Platform) confirm(question string, accepted ...string) bool {
	fmt.Fprint(p.Out, question)
	line, _ := bufio.NewReader(p.In).ReadString('\n')
	return slices.Contains(accepted, strings.ToLower(strings.TrimSpace(line)))
}

// Up installe la plateforme, ou reprend où elle en est : créée mais arrêtée, elle redémarre ; installée, seul
// l'accès est vérifié. Une console installée n'est jamais réinstallée : elle se met à jour depuis la console, et
// repasser les versions de ce devzonectl pourrait la faire reculer.
func (p *Platform) Up(ctx context.Context) error {
	if err := p.Validate(); err != nil {
		return err
	}
	state, found, err := p.load()
	if err != nil {
		return err
	}
	if found && state.Domain != p.Domain {
		return fmt.Errorf("the platform %q already uses the domain %s", p.Name, state.Domain)
	}
	if state.Installed {
		if extra := missing(p.Modules, state.Modules); len(extra) > 0 {
			p.say("⚠ devzone is already installed: add %s from the Services page of the console.", strings.Join(extra, ", "))
		}
		p.Modules = state.Modules
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	total, memoryErr := p.memoryTotalGB(ctx)
	p.totalGB = total
	if err := p.preflight(ctx, found, memoryErr); err != nil {
		return err
	}
	if !state.Installed {
		if err := p.consent(); err != nil {
			return err
		}
	}
	if err := p.ensureTools(ctx); err != nil {
		return err
	}
	if !found {
		state = marker{Domain: p.Domain, Modules: p.Modules}
	}
	// Trace écrite avant la création : une installation interrompue peut être reprise ou supprimée.
	if err := p.save(state); err != nil {
		return err
	}
	cluster, err := p.startCluster(ctx, state.Installed)
	if err != nil {
		return err
	}
	if !state.Installed {
		if err := p.Install(ctx, p.kubeconfig(), p.Name, p.Modules); err != nil {
			resume := p.command("up")
			if len(p.Modules) > 0 {
				resume += " --modules " + strings.Join(p.Modules, ",")
			}
			if p.NoUpdateCheck {
				resume += " --no-update-check"
			}
			return fmt.Errorf("%w\nNothing is lost, resume with: %s", err, resume)
		}
		state.Installed, state.Modules = true, p.Modules
		if err := p.save(state); err != nil {
			return err
		}
	} else if p.Release != nil {
		// Une console installée avant la recherche quotidienne n'apprendrait jamais autrement qu'une version existe.
		if err := cluster.Announce(ctx, p.Release); err != nil {
			p.say("⚠ new versions not announced to the console: %v", err)
		}
	}
	if err := p.openAccess(ctx, cluster); err != nil {
		return err
	}
	p.welcome()
	return nil
}

func missing(want, have []string) []string {
	var out []string
	for _, w := range want {
		if !slices.Contains(have, w) {
			out = append(out, w)
		}
	}
	return out
}

// consent montre ce qui va changer et demande l'accord.
func (p *Platform) consent() error {
	services := "none (add them later from the console)"
	if len(p.Modules) > 0 {
		services = strings.Join(p.Modules, ", ")
	}
	p.say("devzone will be installed on this machine:")
	p.say("  • tools: minikube%s, installed if missing", map[string]string{"darwin": " and QEMU, with Homebrew"}[p.OS])
	p.say("  • a local cluster named %s: %d GB of memory, %d processors, up to %s of disk", p.Name, p.memoryGB(), p.cpus(), diskSize)
	p.say("  • the console, single sign-on and Argo CD; services: %s", services)
	p.say("  • an agent in this cluster, allowed to install and repair these services")
	p.say("  • a background service of your session that forwards your browser to the cluster")
	if p.MachineAccess {
		p.say("  • with your administrator password: devzone names in /etc/hosts, its certificate authority trusted by")
		p.say("    this machine, and a relay on ports 80 and 443, reachable from this machine only")
	}
	if !p.NoUpdateCheck {
		p.say("The console reads the list of new versions on GitHub once a day (--no-update-check to disable).")
	}
	p.say("Allow up to 30 minutes. To remove all of it: %s", p.command("delete"))
	if p.Yes || p.confirm("Continue? [y/N] ", "y", "yes") {
		return nil
	}
	return errors.New("not confirmed: nothing was changed")
}

// command : la commande à montrer à l'utilisateur, avec les options sans lesquelles elle viserait une autre
// plateforme (nom) ou serait refusée (domaine).
func (p *Platform) command(verb string) string {
	c := "devzonectl " + verb
	if p.Name != DefaultName {
		c += " --name " + p.Name
	}
	if verb == "up" && p.Domain != DefaultDomain {
		c += " --domain " + p.Domain
	}
	if !p.MachineAccess && (verb == "up" || verb == "delete") {
		c += " --no-machine-access"
	}
	return c
}

func (p *Platform) welcome() {
	if !p.MachineAccess {
		p.say("\n✔ devzone is running; the cluster answers on https://127.0.0.1:%d (host name %s)", p.HTTPSPort, p.Domain)
		return
	}
	p.say("\n✔ devzone is ready: https://%s", p.Domain)
	p.say("  account:  admin@devzone.zitadel.%s", p.Domain)
	p.say("  password: %s", p.command("password"))
	p.say("  updates:  announced in the console, installed when you decide")
	p.say("  after a restart of this machine: %s", p.command("up"))
}

// Password affiche le mot de passe du premier compte, à la demande expresse de l'utilisateur.
func (p *Platform) Password(ctx context.Context) error {
	if err := p.requireOwn(); err != nil {
		return err
	}
	c, err := p.Open(p.kubeconfig(), p.Name)
	if err != nil {
		return err
	}
	pw, err := c.Password(ctx)
	if err != nil {
		return fmt.Errorf("%w (is devzone running? %s)", err, p.command("up"))
	}
	p.say("%s", pw)
	return nil
}

// requireOwn refuse toute plateforme absente ou créée autrement.
func (p *Platform) requireOwn() error {
	if err := p.Validate(); err != nil {
		return err
	}
	state, found, err := p.load()
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no devzone platform named %q on this machine", p.Name)
	}
	p.Domain = state.Domain
	return nil
}

// Stop arrête la plateforme sans rien supprimer.
func (p *Platform) Stop(ctx context.Context) error {
	if err := p.requireOwn(); err != nil {
		return err
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := p.unloadForward(ctx); err != nil {
		return err
	}
	if err := p.minikube(ctx, "stop", "-p", p.Name); err != nil {
		return fmt.Errorf("minikube stop: %w", err)
	}
	p.say("✔ devzone is stopped, nothing was deleted; start it again with: %s", p.command("up"))
	return nil
}

// Delete supprime la plateforme et tout ce que up a ajouté à la machine. Les droits root sont demandés d'abord :
// un refus laisse la plateforme entière.
func (p *Platform) Delete(ctx context.Context) error {
	if err := p.requireOwn(); err != nil {
		return err
	}
	p.say("This deletes the platform %s with all its data: repositories, packages, accounts. It cannot be undone.", p.Name)
	if !p.Yes && !p.confirm(fmt.Sprintf("Type %s to confirm: ", p.Name), p.Name) {
		return errors.New("not confirmed: nothing was deleted")
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Les outils de la machine servent à une seule plateforme : une autre, sans accès machine, ne les retire pas.
	if p.MachineAccess && p.Machine.Present() {
		p.say("… your administrator password removes the names, the certificate and the relay of ports 80 and 443")
		if err := p.Exec.Run(ctx, nil, "sudo", p.Self, "machine", "remove"); err != nil {
			return fmt.Errorf("machine settings: %w; nothing else was deleted", err)
		}
		p.untrustBrowsers(ctx)
	}
	if err := p.unloadForward(ctx); err != nil {
		return err
	}
	if err := p.minikube(ctx, "delete", "-p", p.Name); err != nil {
		return fmt.Errorf("minikube delete: %w", err)
	}
	// minikube retire le profil ; reste possible s'il ne contenait que la trace.
	if err := errors.Join(os.RemoveAll(p.profileDir()), os.RemoveAll(p.dir())); err != nil {
		return err
	}
	p.say("✔ devzone is deleted. minikube%s stay installed.", map[string]string{"darwin": " and QEMU", "linux": " and Docker"}[p.OS])
	return nil
}

// lock évite deux commandes en même temps ; un verrou laissé par un programme disparu est repris.
func (p *Platform) lock(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(p.dir(), 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(p.dir(), "lock")
	for range 2 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = fmt.Fprint(f, os.Getpid())
			return func() { os.Remove(path) }, errors.Join(err, f.Close())
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		raw, _ := os.ReadFile(path)
		if pid := strings.TrimSpace(string(raw)); pid != "" {
			if name, err := p.Exec.Output(ctx, nil, "ps", "-p", pid, "-o", "comm="); err == nil && strings.Contains(name, "devzonectl") {
				return nil, fmt.Errorf("another devzonectl command is running (process %s)", pid)
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return nil, errors.New("another devzonectl command is starting")
}

// System lance les vrais programmes.
type System struct{}

// Output : voir Exec.
func (System) Output(ctx context.Context, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return string(out), err
}

// Run : voir Exec.
func (System) Run(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// LookPath : voir Exec.
func (System) LookPath(name string) (string, error) { return exec.LookPath(name) }
