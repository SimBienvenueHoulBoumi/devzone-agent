// Package bootstrap installe le socle devzone sur un cluster dont le propriétaire l'a accepté (#29) :
// Argo CD (manifeste épinglé embarqué), puis une Application Argo CD par module choisi dans un
// catalogue fermé. Argo CD déploie ensuite les modules en GitOps depuis leurs charts officiels.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Module est un service du socle : chart officiel épinglé, namespace et mémoire demandée.
type Module struct {
	Name        string
	RepoURL     string
	Chart       string
	Version     string
	Namespace   string
	MemoryBytes int64
	Values      map[string]any
	// Path : dossier kustomize du dépôt git RepoURL (Version = tag) quand le module n'a pas de chart.
	Path string
	// Requires : modules à demander dans la même instruction (installés avant, dans l'ordre du catalogue).
	Requires []string
	// NeedsDomain : le module publie une adresse sous le domaine signé (domain=…).
	NeedsDomain bool
	// NeedsIssuer : le module monte la CA de son certificat (issuer=selfsigned obligatoire).
	NeedsIssuer bool
	// Platform : module du socle (classe devzone-platform) ; sinon service (classe devzone-services).
	Platform bool
	// kustomize calcule les réglages kustomize d'un module publié par Path (images, correctifs).
	kustomize func(req Request) map[string]any
	// values calcule les valeurs dépendant de la demande (domaine, émetteur) ; fusionnées avec Values.
	values func(req Request) map[string]any
	// prepare applique ce que le chart attend déjà présent (namespace, secrets générés, base) ; avant l'Application.
	prepare func(ctx context.Context, in *Installer, req Request) error
	// operands : images lancées par le module hors de son chart (paquet hors ligne).
	operands []string
	// releaseChart : chart Helm joint à la release du tag Version de RepoURL, pour un module publié par Path ;
	// l'installation depuis le registre de l'organisation (paquet hors ligne) passe par lui, avec releaseValues.
	releaseChart  string
	releaseValues func(req Request) map[string]any
}

// helmChart : nom du chart qu'une installation Helm de ce module laisserait.
func (m Module) helmChart() string {
	if m.Chart != "" {
		return m.Chart
	}
	return m.releaseChart
}

// ReleaseChart renvoie le chart joint à la release du module (nom, version sans « v », adresse de l'archive) ;
// ok est faux si le module n'en publie pas.
func (m Module) ReleaseChart() (name, version, url string, ok bool) {
	if m.releaseChart == "" {
		return "", "", "", false
	}
	version = strings.TrimPrefix(m.Version, "v")
	url = strings.TrimSuffix(m.RepoURL, ".git") + "/releases/download/" + m.Version + "/" + m.releaseChart + "-" + version + ".tgz"
	return m.releaseChart, version, url, true
}

// ReleaseValues renvoie les valeurs du chart de release pour la demande (images du registre s'il y en a un).
func (m Module) ReleaseValues(req Request) map[string]any {
	if m.releaseValues == nil {
		return map[string]any{}
	}
	return m.releaseValues(req)
}

// Request est une demande de bootstrap signée : modules du catalogue, domaine et émetteur de certificats.
type Request struct {
	Modules []Module
	Domain  string
	Issuer  string
	// ClusterIssuer : ClusterIssuer existant de l'administrateur, utilisé à la place de devzone-selfsigned ;
	// réglé par devzonectl seulement, jamais lu dans une instruction signée.
	ClusterIssuer string
	// SSONamespace et ZitadelService : middlewares sso-<rôle> et Service de Zitadel utilisés, ceux de devzone ou
	// d'une installation adoptée ; réglés par devzonectl, relus dans le cluster ensuite (adoption.go), jamais lus
	// dans une instruction signée.
	SSONamespace, ZitadelService string
	// InternalIngress : Traefik en ClusterIP, sans répartiteur de charge (machine locale) ; réglé par devzonectl, relu
	// dans le cluster ensuite (adoption.go), jamais lu dans une instruction signée.
	InternalIngress bool
	// Registry : registre de l'organisation où le paquet hors ligne est chargé ; vide, sources publiques.
	// Choisi par le propriétaire du cluster (devzonectl), jamais par une instruction signée.
	Registry string
	// tags : étiquette d'image d'un service, à la place de celle de cet agent.
	tags map[string]string
	// economy : GitLab avec moins de processus.
	economy bool
}

// tag renvoie l'étiquette de l'image d'un service : celle demandée, sinon celle de cet agent.
func (r Request) tag(app string) string {
	if t := r.tags[app]; t != "" {
		return t
	}
	return appVersion(app)
}

// traefikValues : sur une machine locale, aucun répartiteur de charge ne donne d'adresse à Traefik. Son Service
// resterait en attente et Argo CD ne le verrait jamais sain ; l'accès passe par une redirection de port.
func traefikValues(req Request) map[string]any {
	if !req.InternalIngress {
		return nil
	}
	return map[string]any{"service": map[string]any{"spec": map[string]any{"type": "ClusterIP"}}}
}

// TLSIssuer : ClusterIssuer des certificats des modules ; vide sans émetteur (certificat par défaut de Traefik).
func (r Request) TLSIssuer() string {
	switch {
	case r.ClusterIssuer != "":
		return r.ClusterIssuer
	case r.Issuer == IssuerSelfSigned:
		return SelfSignedIssuer
	}
	return ""
}

// IssuerSelfSigned : émetteur cert-manager autosigné créé par l'agent (seule valeur admise).
const IssuerSelfSigned = "selfsigned"

// domainRe : nom DNS en minuscules, au moins deux étiquettes RFC 1123.
var domainRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ErrInvalidRequest : domaine, émetteur, dépendance ou clé de paramètre invalide.
var ErrInvalidRequest = errors.New("invalid bootstrap request")

const mi = int64(1) << 20

// ArgoCDMemoryBytes : mémoire demandée par Argo CD lui-même, toujours installé.
const ArgoCDMemoryBytes = 1024 * mi

// IngressClass : classe des Ingress des modules et de la console, celle créée par le module traefik.
const IngressClass = "traefik"

// catalog : liste fermée des modules installables. Versions dans versions.yaml (reprises des rôles ansible
// de la plateforme, où elles sont éprouvées). Une instruction ne peut choisir qu'ici : ni dépôt, ni chart, ni valeur venus d'ailleurs.
var catalog = []Module{
	{
		Name: "traefik", Platform: true, RepoURL: "https://traefik.github.io/charts", Chart: "traefik", Version: pinned("traefik"),
		Namespace: "traefik", MemoryBytes: 256 * mi,
		// Pourquoi : le chart nomme sinon sa classe d'après la release (devzone-traefik), que les Ingress des
		// modules, en classe traefik, ne désignent pas.
		Values: map[string]any{"ingressClass": map[string]any{"enabled": true, "isDefaultClass": true, "name": IngressClass}, "resources": memoryRequest("128Mi")},
		values: traefikValues,
	},
	{
		Name: "cert-manager", Platform: true, RepoURL: "https://charts.jetstack.io", Chart: "cert-manager", Version: pinned("cert-manager"),
		Namespace: "cert-manager", MemoryBytes: 512 * mi,
		Values: map[string]any{
			"crds": map[string]any{"enabled": true}, "resources": memoryRequest("64Mi"),
			"cainjector": map[string]any{"resources": memoryRequest("64Mi")},
			"webhook":    map[string]any{"resources": memoryRequest("32Mi")},
		},
	},
	{
		Name: "cloudnative-pg", Platform: true, RepoURL: "https://cloudnative-pg.github.io/charts", Chart: "cloudnative-pg", Version: pinned("cloudnative-pg"),
		Namespace: "cnpg-system", MemoryBytes: 256 * mi,
		Values: map[string]any{"resources": memoryRequest("96Mi")},
	},
	{
		Name: "kyverno", Platform: true, RepoURL: "https://kyverno.github.io/kyverno/", Chart: "kyverno", Version: pinned("kyverno"),
		Namespace: "kyverno", MemoryBytes: 1024 * mi,
	},
	{
		Name: "harbor", RepoURL: "https://helm.goharbor.io", Chart: "harbor", Version: pinned("harbor"),
		Namespace: "harbor", MemoryBytes: 2048 * mi,
		Values: map[string]any{
			"expose":      map[string]any{"type": "clusterIP", "tls": map[string]any{"enabled": false}},
			"externalURL": "http://harbor.harbor.svc",
		},
	},
	// Zitadel : version du rôle identity ; base CloudNativePG et secrets préparés par l'agent (zitadel.go).
	{
		Name: "zitadel", Platform: true, RepoURL: "https://charts.zitadel.com", Chart: "zitadel", Version: pinned("zitadel"),
		Namespace: "zitadel", MemoryBytes: 1536 * mi,
		Requires: []string{"traefik", "cloudnative-pg"}, NeedsDomain: true,
		values: zitadelValues, prepare: zitadelPrepare, operands: []string{PinnedImage("postgresql")},
	},
	// SSO : oauth2-proxy (chart officiel) devant les services, connexion par Zitadel ; projet, rôles, action et
	// application OIDC créés dans Zitadel par l'agent, middlewares Traefik sso-<rôle> (sso.go).
	{
		Name: "sso", Platform: true, RepoURL: "https://oauth2-proxy.github.io/manifests", Chart: "oauth2-proxy", Version: pinned("sso"),
		Namespace: ssoNamespace, MemoryBytes: 128 * mi,
		Requires: []string{"traefik", "cert-manager", "zitadel"}, NeedsDomain: true, NeedsIssuer: true,
		values: ssoValues, prepare: ssoPrepare,
	},
	// Nexus CE : pas de chart officiel CE (nxrm-ha impose la licence Pro) ; chart communautaire maintenu,
	// base H2 embarquée, mot de passe root généré par l'agent (nexus.go).
	{
		Name: "nexus", RepoURL: "https://stevehipwell.github.io/helm-charts/", Chart: "nexus3", Version: pinned("nexus"),
		Namespace: "nexus", MemoryBytes: 3072 * mi,
		Requires: []string{"traefik"}, NeedsDomain: true,
		values: nexusValues, prepare: nexusPrepare,
	},
	// Monitoring : kube-prometheus-stack (Prometheus, Grafana, kube-state-metrics, node-exporter), chart de
	// la communauté Prometheus ; aucun rôle ansible à reprendre. Compte Grafana généré (monitoring.go).
	{
		Name: "monitoring", RepoURL: "https://prometheus-community.github.io/helm-charts", Chart: "kube-prometheus-stack",
		Version: pinned("monitoring"), Namespace: "monitoring", MemoryBytes: 2048 * mi,
		Requires: []string{"traefik"}, NeedsDomain: true,
		values: monitoringValues, prepare: monitoringPrepare,
	},
	// GitLab : image Omnibus officielle par le chart générique app-template ; base CloudNativePG, compte root
	// généré dans le cluster (gitlab.go). Mémoire : 4 Gio demandés ; 3,6 mesurés au plus, base comprise.
	{
		Name: "gitlab", RepoURL: "https://bjw-s-labs.github.io/helm-charts", Chart: "app-template", Version: pinned("gitlab"),
		Namespace: gitlabNamespace, MemoryBytes: 4 * 1024 * mi,
		Requires: []string{"traefik", "cloudnative-pg"}, NeedsDomain: true,
		values: gitlabValues, prepare: gitlabPrepare, operands: []string{PinnedImage("postgresql")},
	},
	// Bases de données et files de messages des applications (dataservices.go) ; mémoire mesurée, arrondie au-dessus.
	{
		Name: "postgresql", RepoURL: dataServiceRepo, Chart: dataServiceChart, Version: pinned("postgresql"),
		Namespace: "postgresql", MemoryBytes: 256 * mi, Requires: []string{"cloudnative-pg"},
		values: postgresqlValues, prepare: dataServicePrepare("postgresql"),
		operands: []string{appImage("postgresql") + ":" + appVersion("postgresql")},
	},
	{
		Name: "mysql", RepoURL: dataServiceRepo, Chart: dataServiceChart, Version: pinned("mysql"),
		Namespace: "mysql", MemoryBytes: 384 * mi,
		values: dataServiceValuesOf("mysql"), prepare: dataServicePrepare("mysql"),
	},
	{
		Name: "mongodb", RepoURL: dataServiceRepo, Chart: dataServiceChart, Version: pinned("mongodb"),
		Namespace: "mongodb", MemoryBytes: 384 * mi,
		values: dataServiceValuesOf("mongodb"), prepare: dataServicePrepare("mongodb"),
	},
	{
		Name: "rabbitmq", RepoURL: dataServiceRepo, Chart: dataServiceChart, Version: pinned("rabbitmq"),
		Namespace: "rabbitmq", MemoryBytes: 256 * mi, Requires: []string{"traefik"}, NeedsDomain: true,
		values: dataServiceValuesOf("rabbitmq"), prepare: dataServicePrepare("rabbitmq"),
	},
	{
		Name: "kafka", RepoURL: dataServiceRepo, Chart: dataServiceChart, Version: pinned("kafka"),
		Namespace: "kafka", MemoryBytes: 896 * mi, Requires: []string{"traefik"}, NeedsDomain: true,
		values: dataServiceValuesOf("kafka"), prepare: dataServicePrepare("kafka"),
	},
	// Opérateur d'organisations : manifestes kustomize du dépôt public, image publiée sur ghcr au même tag ;
	// compte Zitadel en lecture seule et son jeton créés dans le cluster (operator.go).
	{
		Name: "devzone-org-operator", RepoURL: operatorRepo, Path: "config/default", Version: pinned("devzone-org-operator"),
		Namespace: operatorNamespace, MemoryBytes: 256 * mi,
		Requires: []string{"zitadel"}, NeedsDomain: true,
		kustomize: operatorKustomize, prepare: operatorPrepare,
		releaseChart: "devzone-org-operator", releaseValues: operatorChartValues,
	},
}

// ErrUnknownModule : un module hors catalogue a été demandé.
var ErrUnknownModule = errors.New("unknown module")

// Catalog renvoie une copie du catalogue, triée par nom.
func Catalog() []Module {
	out := append([]Module(nil), catalog...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ParseModules lit les paramètres signés et ne renvoie que les modules (voir ParseRequest).
func ParseModules(params string) ([]Module, error) {
	req, err := ParseRequest(params)
	return req.Modules, err
}

// ParseRequest lit les paramètres signés « modules=a,b[;domain=d][;issuer=selfsigned] ».
// Modules du catalogue sans doublon, rangés dans l'ordre du catalogue (dépendances d'abord) ; une liste vide
// est permise (Argo CD seul). Refus : clé inconnue ou répétée, domaine invalide ou manquant pour un module qui
// en a besoin, émetteur hors liste, dépendance absente de la demande.
func ParseRequest(params string) (Request, error) {
	parts := strings.Split(params, ";")
	value, ok := strings.CutPrefix(parts[0], "modules=")
	if !ok {
		return Request{}, fmt.Errorf("params: expected modules=…")
	}
	var req Request
	seenKey := map[string]bool{}
	for _, part := range parts[1:] {
		key, val, _ := strings.Cut(part, "=")
		if seenKey[key] {
			return Request{}, fmt.Errorf("%w: repeated %q", ErrInvalidRequest, key)
		}
		seenKey[key] = true
		switch key {
		case "domain":
			if len(val) > 253 || !domainRe.MatchString(val) {
				return Request{}, fmt.Errorf("%w: domain", ErrInvalidRequest)
			}
			req.Domain = val
		case "issuer":
			if val != IssuerSelfSigned {
				return Request{}, fmt.Errorf("%w: issuer", ErrInvalidRequest)
			}
			req.Issuer = val
		default:
			return Request{}, fmt.Errorf("%w: unknown key %q", ErrInvalidRequest, key)
		}
	}
	chosen := map[string]bool{}
	for _, name := range strings.Split(value, ",") {
		if name == "" || chosen[name] {
			continue
		}
		if _, found := lookup(name); !found {
			return Request{}, fmt.Errorf("%w: %q", ErrUnknownModule, name)
		}
		chosen[name] = true
	}
	for _, m := range catalog {
		if !chosen[m.Name] {
			continue
		}
		for _, dep := range m.Requires {
			if !chosen[dep] {
				return Request{}, fmt.Errorf("%w: %s requires %s", ErrInvalidRequest, m.Name, dep)
			}
		}
		if m.NeedsDomain && req.Domain == "" {
			return Request{}, fmt.Errorf("%w: %s requires a domain", ErrInvalidRequest, m.Name)
		}
		if m.NeedsIssuer && req.Issuer == "" {
			return Request{}, fmt.Errorf("%w: %s requires an issuer", ErrInvalidRequest, m.Name)
		}
		req.Modules = append(req.Modules, m)
	}
	if req.Issuer != "" && !chosen["cert-manager"] {
		return Request{}, fmt.Errorf("%w: issuer requires cert-manager", ErrInvalidRequest)
	}
	return req, nil
}

// Host : adresse publiée d'un module sous le domaine de la demande.
func (r Request) Host(module string) string {
	return module + "." + r.Domain
}

// ParseModule lit le paramètre signé « module=a » et renvoie ce module du catalogue.
func ParseModule(params string) (Module, error) {
	name, ok := strings.CutPrefix(params, "module=")
	if !ok || name == "" {
		return Module{}, fmt.Errorf("params: expected module=…")
	}
	m, found := lookup(name)
	if !found {
		return Module{}, fmt.Errorf("%w: %q", ErrUnknownModule, name)
	}
	return m, nil
}

func lookup(name string) (Module, bool) {
	for _, m := range catalog {
		if m.Name == name {
			return m, true
		}
	}
	return Module{}, false
}
