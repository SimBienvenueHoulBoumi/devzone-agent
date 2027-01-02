package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// servicesConfigMap : domaine et émetteur de la dernière installation, dont l'entretien a besoin (namespace argocd).
	servicesConfigMap = "devzone-services"
	// upkeepInterval : délai entre deux vérifications des réglages ; upkeepTimeout borne un passage.
	upkeepInterval = 10 * time.Minute
	upkeepTimeout  = 3 * time.Minute
	// idleInterval et erasingInterval : réveils sans et avec un effacement en cours.
	idleInterval, erasingInterval = time.Minute, 5 * time.Second
	// maxCorrections par correctionWindow : au-delà, deux acteurs se contredisent, une personne doit trancher.
	maxCorrections   = 3
	correctionWindow = time.Hour
	// signInAnnotation : empreinte des identifiants de connexion ; elle fait redémarrer le service quand ils changent.
	signInAnnotation = "devzone.dev/sign-in"
	// economyAnnotation : GitLab redémarre quand le mode économe change, car il lit sa configuration au démarrage.
	economyAnnotation = "devzone.dev/economy"
)

// signIn : application Zitadel par laquelle un service se connecte, et Secret où sont ses identifiants.
var signIns = map[string]struct{ namespace, secret, idKey, project, app string }{
	"gitlab":     {gitlabNamespace, gitlabOIDCSecret, "clientId", gitlabProject, "gitlab"},
	"monitoring": {monitoringNamespace, grafanaOIDCSecret, "client-id", SSOProject, "grafana"},
}

// exclusive réserve les services à l'appelant ; un entretien en cours est interrompu, il reprendra plus tard.
func (in *Installer) exclusive() (release func()) {
	for !in.work.TryLock() {
		in.mu.Lock()
		if in.cancelUpkeep != nil {
			in.cancelUpkeep()
		}
		in.mu.Unlock()
		in.sleep(50 * time.Millisecond)
	}
	return in.work.Unlock
}

// saveServices retient de quoi préparer de nouveau les services installés.
func (in *Installer) saveServices(ctx context.Context, req Request) error {
	if req.Domain == "" {
		return nil
	}
	if err := in.cluster.Apply(ctx, agentConfigMap(servicesConfigMap, map[string]any{"domain": req.Domain, "issuer": req.Issuer})); err != nil {
		return fmt.Errorf("services: %w", err)
	}
	return nil
}

// installedDomain : domaine des services en place, vide tant qu'aucun n'en publie un : une erreur de saisie se corrige
// encore. L'installation plus ancienne le garde avec les accès.
func (in *Installer) installedDomain(ctx context.Context) (string, error) {
	domain := ""
	for _, name := range []string{servicesConfigMap, accessConfigMap} {
		data, _, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, name)
		if err != nil {
			return "", err
		}
		domain = firstNonEmpty(domain, data["domain"])
	}
	if domain == "" {
		return "", nil
	}
	for _, m := range catalog {
		if !m.NeedsDomain {
			continue
		}
		if _, installed, err := in.cluster.ApplicationSource(ctx, ApplicationName(m)); err != nil || installed {
			return domain, err
		}
	}
	return "", nil
}

// installedRequest reconstitue la demande des services en place ; ok est faux si le domaine n'est pas connu.
func (in *Installer) installedRequest(ctx context.Context) (req Request, ok bool, err error) {
	data, found, err := in.cluster.GetConfigMap(ctx, ArgoNamespace, servicesConfigMap)
	if err != nil {
		return req, false, err
	}
	if !found {
		// Installation plus ancienne : le domaine est gardé avec les accès, l'émetteur se reconnaît à son autorité.
		if data, found, err = in.cluster.GetConfigMap(ctx, ArgoNamespace, accessConfigMap); err != nil || !found {
			return req, false, err
		}
		if _, own, err := in.cluster.GetSecret(ctx, "cert-manager", SelfSignedCASecret); err != nil {
			return req, false, err
		} else if own {
			req.Issuer = IssuerSelfSigned
		}
	} else {
		req.Issuer = data["issuer"]
	}
	if req.Domain = data["domain"]; req.Domain == "" {
		return req, false, nil
	}
	for _, m := range catalog {
		if _, installed, err := in.cluster.ApplicationSource(ctx, ApplicationName(m)); err != nil {
			return req, false, err
		} else if installed {
			req.Modules = append(req.Modules, m)
		}
	}
	req.Registry = in.registry
	settings, err := in.loadSettings(ctx)
	if err != nil {
		return req, false, err
	}
	req.economy = settings["gitlab"].Economy
	req, err = in.resolveAdoption(ctx, req)
	return req, err == nil, err
}

// KeepServices termine les effacements demandés et garde en état les réglages des services installés ; rend la main
// avec ctx. allowed : opt-in du propriétaire.
func (in *Installer) KeepServices(ctx context.Context, allowed func(context.Context) bool, logger *slog.Logger) {
	corrections := map[string][]time.Time{}
	var checked time.Time
	last := ""
	delay := erasingInterval // premier passage peu après le démarrage : un effacement a pu être interrompu.
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-in.wake:
			timer.Stop()
		case <-timer.C:
		}
		if !allowed(ctx) {
			continue
		}
		err := errors.Join(in.finishErasures(ctx), in.advanceUpdates(ctx, logger))
		if in.now().Sub(checked) >= upkeepInterval {
			checked = in.now()
			err = errors.Join(err, in.findExternal(ctx), in.keepServices(ctx, corrections, logger))
		}
		delay = idleInterval
		if _, erasing := in.serviceState(); len(erasing) > 0 || in.anyUpdate() {
			delay = erasingInterval
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		// Une même panne n'est journalisée qu'une fois.
		if msg != "" && msg != last {
			logger.Warn("services not checked, retrying", "err", msg)
		}
		last = msg
	}
}

// keepServices vérifie une fois chaque service installé et éveillé. Sans effet pendant une autre opération.
func (in *Installer) keepServices(ctx context.Context, corrections map[string][]time.Time, logger *slog.Logger) error {
	if !in.work.TryLock() {
		return nil
	}
	defer in.work.Unlock()
	ctx, cancel := context.WithTimeout(ctx, upkeepTimeout)
	defer cancel()
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.cancelUpkeep = cancel
	in.mu.Unlock()
	defer func() {
		in.mu.Lock()
		in.cancelUpkeep = nil
		in.mu.Unlock()
	}()
	if busy || in.anyUpdate() {
		return nil
	}
	req, known, err := in.installedRequest(ctx)
	if err != nil || !known {
		return err
	}
	in.setZitadelService(req.ZitadelService)
	var errs []error
	for _, m := range req.Modules {
		if !erasable(m.Name) {
			continue
		}
		if awake, err := in.awake(ctx, m.Name); err != nil {
			errs = append(errs, err)
			continue
		} else if !awake {
			continue
		}
		recent := slices.DeleteFunc(corrections[m.Name], func(t time.Time) bool { return in.now().Sub(t) > correctionWindow })
		corrections[m.Name] = recent
		if len(recent) >= maxCorrections {
			in.notice(m.Name, fmt.Sprintf("settings changed again after %d corrections within an hour, left as they are", maxCorrections))
			continue
		}
		changes, err := in.keepService(ctx, m, req)
		if len(changes) > 0 {
			corrections[m.Name] = append(recent, in.now())
			logger.Info("service settings put back", "module", m.Name, "changes", strings.Join(changes, ", "))
		}
		if errors.Is(err, errDataSecret) {
			in.notice(m.Name, err.Error())
			continue
		}
		if ctx.Err() != nil {
			// Interrompu par une demande de l'administrateur : ce n'est pas une panne.
			return errors.Join(errs...)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", m.Name, err))
			continue
		}
		in.notice(m.Name, "")
	}
	return errors.Join(errs...)
}

// errDataSecret : un secret dont dépendent les données manque ; en tirer un autre les rendrait illisibles.
var errDataSecret = errors.New("secret lost, restore it from a backup")

// keepService prépare de nouveau un service installé, avec le même code que son installation, et renvoie ce qui a
// changé dans le cluster. Jamais une autre version ni d'autres valeurs que celles en place : une mise à jour reste une
// décision de l'administrateur.
func (in *Installer) keepService(ctx context.Context, m Module, req Request) ([]string, error) {
	live, found, err := in.cluster.ApplicationSource(ctx, ApplicationName(m))
	if err != nil || !found {
		return nil, err
	}
	if live["targetRevision"] != m.Version || (opensInBrowser(m.Name) && !signsIn(live, req)) {
		return nil, nil
	}
	for _, name := range services[m.Name].dataSecrets {
		if _, found, err := in.cluster.GetSecret(ctx, m.Namespace, name); err != nil {
			return nil, err
		} else if !found {
			return nil, fmt.Errorf("%w: %s/%s", errDataSecret, m.Namespace, name)
		}
	}
	// Le service garde sa version : ses réglages se comparent avec elle.
	req.tags = map[string]string{m.Name: serviceTag(m.Name, live)}
	tracked := &trackedCluster{Cluster: in.cluster}
	pass := &Installer{cluster: tracked, now: in.now, zitadel: in.zitadel, nexus: in.nexus, registry: in.registry, upkeep: true,
		zitadelService: req.ZitadelService, sleep: func(d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		}}
	if err := pass.dropStaleSignIn(ctx, m.Name, req); err != nil {
		return tracked.changes, err
	}
	if err := m.prepare(ctx, pass, req); err != nil {
		return tracked.changes, err
	}
	if w := pass.Warnings()[m.Name]; w != "" {
		return tracked.changes, errors.New(w)
	}
	if f, ok := pass.overrides[m.Name]; ok {
		m.values = f
	}
	app := Application(m, req)
	wanted, _, err := unstructured.NestedMap(app.Object, "spec", "source")
	if err != nil {
		return tracked.changes, err
	}
	// Autre chose que l'adresse de Traefik ou les identifiants a changé : une nouvelle recette, laissée à une installation.
	if sameJSON(live, wanted) {
		return tracked.changes, nil
	}
	if !sameJSON(recipe(live), recipe(wanted)) {
		// Le mode économe vient de changer : seule différence admise.
		req.economy = !req.economy
		other, _, err := unstructured.NestedMap(Application(m, req).Object, "spec", "source")
		if err != nil || !canEconomize(m.Name) || !sameJSON(recipe(live), recipe(other)) {
			return tracked.changes, err
		}
	}
	if err := in.cluster.Apply(ctx, app); err != nil {
		return tracked.changes, err
	}
	return append(tracked.changes, "Application "+app.GetName()), nil
}

// opensInBrowser : le service a des rôles, donc une page derrière la connexion de la plateforme.
func opensInBrowser(module string) bool {
	for _, d := range descriptions {
		if d.Name == module {
			return len(d.Roles) > 0
		}
	}
	return false
}

// signsIn : le service en place se connecte par la plateforme. Installé avec sa seule connexion locale, il n'a rien à garder.
func signsIn(source map[string]any, req Request) bool {
	b, err := json.Marshal(source)
	return err == nil && (strings.Contains(string(b), req.Host("zitadel")) || strings.Contains(string(b), req.ssoNS()+"-sso-"))
}

// dropStaleSignIn supprime des identifiants que Zitadel ne connaît plus ; la préparation en crée d'autres.
func (in *Installer) dropStaleSignIn(ctx context.Context, module string, req Request) error {
	s, ok := signIns[module]
	if !ok {
		return nil
	}
	creds, found, err := in.cluster.GetSecret(ctx, s.namespace, s.secret)
	if err != nil || !found {
		return err
	}
	admin, found, err := in.cluster.GetSecret(ctx, "zitadel", zitadelAdminSecret)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: secret zitadel/%s absent", errZitadelNotReady, zitadelAdminSecret)
	}
	call := in.zitadelCall(ctx, req.Host("zitadel"), admin["pat"])
	// Zitadel sans le projet de la plateforme : il n'est pas prêt, ou ce n'est pas le bon ; rien n'en est déduit.
	if id, _, err := findProject(call, SSOProject); err != nil {
		return err
	} else if id == "" {
		return fmt.Errorf("%w: project missing", errZitadelNotReady)
	}
	projectID, _, err := findProject(call, s.project)
	if err != nil {
		return err
	}
	var apps struct {
		Result []struct {
			OIDCConfig struct {
				ClientID string `json:"clientId"`
			} `json:"oidcConfig"`
		} `json:"result"`
	}
	if projectID != "" {
		if err := call(http.MethodPost, "/management/v1/projects/"+projectID+"/apps/_search", byName("nameQuery", s.app), &apps); err != nil {
			return err
		}
	}
	if len(apps.Result) > 0 && apps.Result[0].OIDCConfig.ClientID == creds[s.idKey] {
		return nil
	}
	return in.cluster.DeleteSecret(ctx, s.namespace, s.secret)
}

// recipe retire d'une source ce qui dépend du cluster : adresse de Traefik et empreinte des identifiants.
func recipe(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, item := range v {
			if k == signInAnnotation {
				continue
			}
			if k == "hostAliases" {
				out[k] = "traefik"
				continue
			}
			r := recipe(item)
			if m, ok := r.(map[string]any); ok && len(m) == 0 {
				continue
			}
			out[k] = r
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = recipe(item)
		}
		return out
	}
	return v
}

// sameJSON compare sans tenir compte du type des nombres, qui change selon que l'objet vient du cluster ou du code.
func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

// trackedCluster note ce qu'un passage d'entretien change.
type trackedCluster struct {
	Cluster
	changes []string
}

func (t *trackedCluster) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	reporter, ok := t.Cluster.(interface {
		ApplyReport(ctx context.Context, obj *unstructured.Unstructured) (bool, error)
	})
	if !ok {
		return t.Cluster.Apply(ctx, obj)
	}
	changed, err := reporter.ApplyReport(ctx, obj)
	if changed {
		t.changes = append(t.changes, obj.GetKind()+" "+obj.GetNamespace()+"/"+obj.GetName())
	}
	return err
}

func (t *trackedCluster) CreateSecret(ctx context.Context, obj *unstructured.Unstructured) error {
	err := t.Cluster.CreateSecret(ctx, obj)
	if err == nil {
		t.changes = append(t.changes, "Secret "+obj.GetNamespace()+"/"+obj.GetName())
	}
	return err
}

// notice retient pourquoi un service n'est pas remis en état ; vide, il l'est.
func (in *Installer) notice(module, message string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if message == "" {
		delete(in.notices, module)
		return
	}
	if in.notices == nil {
		in.notices = map[string]string{}
	}
	in.notices[module] = message
}

// serviceState renvoie les remarques de l'entretien et les effacements en cours.
func (in *Installer) serviceState() (notices map[string]string, erasing []string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	notices = make(map[string]string, len(in.notices))
	for k, v := range in.notices {
		notices[k] = v
	}
	return notices, slices.Clone(in.erasing)
}
