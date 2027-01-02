package bootstrap

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// DoorPort : port de l'agent qui répond à la place d'un service en veille.
	DoorPort = 8090
	// agentNamespace, agentName : Service de l'agent devant lequel Traefik envoie les visites.
	agentNamespace, agentName = "devzone-agent", "devzone-agent"
	doorTimeout               = 30 * time.Second
)

func doorName(module string) string { return "devzone-wake-" + module }

// openDoor envoie vers l'agent les visites d'un service en veille : elles le réveillent. Sans domaine connu, sans effet.
func (in *Installer) openDoor(ctx context.Context, module string) error {
	if in.doorOpen(module) {
		return nil
	}
	if m, _ := lookup(module); !m.NeedsDomain {
		// Sans page web, il n'y a pas de visite à attendre.
		return nil
	}
	req, known, err := in.installedRequest(ctx)
	if err != nil || !known {
		return err
	}
	labels := map[string]any{ManagedLabel: "true"}
	for _, obj := range []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"name": "devzone-wake", "namespace": agentNamespace, "labels": labels},
			"spec": map[string]any{
				"selector": map[string]any{"app.kubernetes.io/name": agentName},
				"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": int64(DoorPort), "protocol": "TCP"}},
			},
		}},
		{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
			"metadata": map[string]any{"name": doorName(module), "namespace": agentNamespace, "labels": labels},
			"spec": map[string]any{
				"entryPoints": []any{"websecure"},
				"routes": []any{map[string]any{
					"kind": "Rule", "match": fmt.Sprintf("Host(`%s`)", req.Host(module)),
					// Devant toutes les routes du service. Le certificat est celui de son Ingress, que Traefik garde.
					"priority": int64(100000),
					"services": []any{map[string]any{"name": "devzone-wake", "port": "http"}},
				}},
				"tls": map[string]any{},
			},
		}},
	} {
		if err := in.cluster.Apply(ctx, obj); err != nil {
			return fmt.Errorf("waiting page of %s: %w", module, err)
		}
	}
	in.setDoor(module, true)
	return nil
}

// closeDoor rend ses visites au service. La première fois, elle retire aussi ce qu'un agent précédent aurait laissé.
func (in *Installer) closeDoor(ctx context.Context, module string) error {
	in.mu.Lock()
	open, known := in.doors[module]
	in.mu.Unlock()
	if known && !open {
		return nil
	}
	if err := in.cluster.DeleteIngressRoute(ctx, agentNamespace, doorName(module)); err != nil {
		return err
	}
	in.setDoor(module, false)
	return nil
}

func (in *Installer) doorOpen(module string) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.doors[module]
}

func (in *Installer) setDoor(module string, open bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.doors == nil {
		in.doors = map[string]bool{}
	}
	in.doors[module] = open
}

// wakes : la requête vient d'une personne qui ouvre le service, ou d'un outil (git, npm, mvn). Les appels d'un onglet
// resté ouvert, les pages chargées d'avance et les vérifications (HEAD) ne réveillent rien, sinon le service ne dormirait
// jamais.
func wakes(r *http.Request) bool {
	if r.Method == http.MethodHead || strings.Contains(r.Header.Get("Sec-Purpose"), "prefetch") {
		return false
	}
	mode := r.Header.Get("Sec-Fetch-Mode")
	return mode == "" || mode == "navigate"
}

// Door répond à la place des services en veille : 503, et une page qui se recharge jusqu'à ce que le service réponde.
// Un service mis en veille par un administrateur n'est pas réveillé : la page dit où le faire.
// Pourquoi sans connexion exigée : git et npm n'ont pas de session. Un visiteur ne peut que relancer un service installé.
func (in *Installer) Door(ctx context.Context, allowed func(context.Context) bool, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		module, _, _ := strings.Cut(r.Host, ".")
		w.Header().Set("Cache-Control", "no-store")
		if !in.doorOpen(module) {
			// Le service vient de reprendre ses visites, ou un autre nom est demandé.
			w.Header().Set("Retry-After", "5")
			http.Error(w, "not available", http.StatusServiceUnavailable)
			return
		}
		held := in.isHeld(module)
		if !held && wakes(r) && allowed(ctx) {
			in.wakeUp(ctx, module, logger)
		}
		w.Header().Set("Retry-After", "60")
		if !strings.Contains(r.Header.Get("Accept"), "text/html") {
			message := " was asleep and is starting, try again in a few minutes"
			if held {
				message = " is asleep: an administrator must wake it up on the Services page of the console"
			}
			http.Error(w, module+message, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		w.Header().Set("Refresh", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, waitingPage(module, in.consoleHost(), held, strings.HasPrefix(strings.ToLower(r.Header.Get("Accept-Language")), "fr")))
	})
}

// wakeUp relance le service sans faire attendre la visite ; une seule demande à la fois.
func (in *Installer) wakeUp(ctx context.Context, module string, logger *slog.Logger) {
	in.mu.Lock()
	running := in.waking[module] || in.held[module]
	if in.waking == nil {
		in.waking = map[string]bool{}
	}
	in.waking[module] = true
	in.mu.Unlock()
	if running {
		return
	}
	go func() {
		defer func() {
			in.mu.Lock()
			delete(in.waking, module)
			in.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(ctx, doorTimeout)
		defer cancel()
		asleep, err := in.asleep(ctx, module)
		if err == nil && !asleep {
			return
		}
		if m, known := lookup(module); err == nil && known {
			err = in.Standby(ctx, m, false)
		}
		if err != nil {
			logger.Warn("service not woken up by a visit", "module", module, "err", err)
			return
		}
		logger.Info("service woken up by a visit", "module", module)
		select {
		case in.visited <- struct{}{}:
		default:
		}
	}()
}

func moduleTitle(module string) Text {
	for _, d := range descriptions {
		if d.Name == module {
			return d.Title
		}
	}
	return Text{FR: module, EN: module}
}

// consoleHost : domaine de la console ; vide tant qu'il n'a pas été lu.
func (in *Installer) consoleHost() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.domain
}

// waitingPage : held, le service attend un administrateur ; sinon il démarre. console : domaine où le réveiller.
func waitingPage(module, console string, held, french bool) string {
	title := moduleTitle(module).EN
	lang, head, text := "en", "%s is starting", "It was asleep to free memory. This takes a few minutes, and the page opens by itself."
	if french {
		title = moduleTitle(module).FR
		lang, head, text = "fr", "%s démarre", "Ce service était en veille pour libérer de la mémoire. Cela prend quelques minutes, la page s'ouvrira toute seule."
	}
	link := ""
	if held {
		head, text = "%s is asleep", "An administrator put it to sleep to free memory, and must wake it up. This page will then open by itself."
		label := "Open the Services page"
		if french {
			head, text = "%s est en veille", "Un administrateur l'a mis en veille pour libérer de la mémoire, et doit le réveiller. Cette page s'ouvrira ensuite toute seule."
			label = "Ouvrir la page Services"
		}
		if console != "" {
			link = `<p><a href="https://` + html.EscapeString(console) + `/services">` + label + `</a></p>`
		}
	}
	head = html.EscapeString(fmt.Sprintf(head, title))
	return `<!doctype html><html lang="` + lang + `"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>` + head + `</title>
<style>body{margin:0;min-height:100vh;display:grid;place-items:center;font:16px/1.5 system-ui,sans-serif;background:#f4f7f6;color:#12302f}
main{max-width:30rem;padding:2rem}h1{font-size:1.5rem;margin:0 0 .5rem}p{margin:0 0 1rem}a{color:#0c7a70;font-weight:600}</style></head>
<body><main role="status"><h1>` + head + `</h1><p>` + html.EscapeString(text) + `</p>` + link + `</main></body></html>`
}
