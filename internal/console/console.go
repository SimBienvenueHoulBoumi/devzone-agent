// Package console installe la console devzone (sentinel et son interface) sur un Kubernetes quelconque, depuis
// les images publiées sur ghcr : c'est l'installation autonome d'une organisation (devzonectl console install),
// qui n'a besoin ni d'Ansible, ni des sources, ni d'un service tiers.
package console

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	// Namespace : namespace de la console (le même que l'installation par infra-ansible).
	Namespace = "devzone-sentinel"
	// ImageRegistry : préfixe des images publiées à chaque version des composants.
	ImageRegistry = "ghcr.io/simbienvenuehoulboumi/"
	// EventsTokenSecret : jeton partagé avec les sondes, généré une fois.
	EventsTokenSecret = "sentinel-events-token"
	// SigningKeySecret : graine Ed25519 qui signe les instructions envoyées aux agents, générée une fois.
	SigningKeySecret = "sentinel-agent-signing-key"
	// LocalRegistrationSecret : jeton d'enregistrement du cluster de la console, tenu par la console (#158) ;
	// lisible par l'administrateur du cluster seulement.
	LocalRegistrationSecret = "sentinel-local-registration"
	// LocalRegistrationKey : clé du jeton dans ce Secret.
	LocalRegistrationKey = "token"
)

// clusterNameRe et environments : règles de la console pour le nom et l'environnement d'un cluster.
var (
	clusterNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	environments  = map[string]bool{"dev": true, "recette": true, "prod": true}
)

// readyPoll : intervalle de lecture de l'état des modules et des déploiements ; raccourci dans les tests.
var readyPoll = 5 * time.Second

// BaseModules : modules du catalogue dont la console a besoin (entrée, certificats, base, identité, SSO), installés
// par le même code que l'agent ; un module déjà présent hors devzone (release Helm) est laissé tel quel.
var BaseModules = []string{"traefik", "cert-manager", "cloudnative-pg", "zitadel", "sso"}

// Deployments : déploiements de la console attendus prêts en fin d'installation.
var Deployments = []string{"sentinel", "sentinel-web"}

//go:embed console.yaml
var manifest string

var tmpl = template.Must(template.New("console").Option("missingkey=error").Parse(manifest))

// imageRe : référence d'image sans espace ni caractère de gabarit (registre/nom:tag ou @sha256:…).
var imageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*(@sha256:[a-f0-9]{64})?$`)

// domainRe : nom DNS en minuscules, au moins deux étiquettes RFC 1123.
var domainRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ErrInvalidOptions : domaine ou image refusés.
var ErrInvalidOptions = errors.New("invalid console options")

// Options : ce qui varie d'une installation à l'autre.
type Options struct {
	// Domain : la console répond sur https://<Domain>, les services sur <module>.<Domain>.
	Domain        string
	Namespace     string
	SentinelImage string
	WebImage      string
	// Issuer : ClusterIssuer cert-manager du certificat de la console (celui des modules du socle).
	Issuer string
	// SSONamespace : namespace des middlewares sso-<rôle> ; autre que sso, un SSO existant est adopté et le
	// module sso n'est pas installé.
	SSONamespace string
	// ZitadelService : Service de Zitadel dans le namespace zitadel (page Membres, préparation des comptes).
	ZitadelService string
	// InternalIngress : Traefik sans répartiteur de charge (machine locale).
	InternalIngress bool
	// Extra : modules du catalogue installés en plus du socle (gitlab, nexus…).
	Extra []string
	// LocalCluster et LocalEnvironment : nom et environnement sous lesquels la console enregistre son propre
	// cluster ; vide, la console attend un enregistrement depuis l'onboarding.
	LocalCluster     string
	LocalEnvironment string
	// NoUpdateCheck : la console ne cherche pas les versions publiées (une lecture par jour sur GitHub).
	NoUpdateCheck bool
}

// Defaults : options d'une installation sur domain, avec les images épinglées dans versions.yaml.
func Defaults(domain string) Options {
	return Options{
		Domain:         domain,
		Namespace:      Namespace,
		SentinelImage:  ImageRegistry + "devzone-sentinel:" + bootstrap.ConsoleVersion("sentinel"),
		WebImage:       ImageRegistry + "devzone-sentinel-web:" + bootstrap.ConsoleVersion("sentinel-web"),
		Issuer:         bootstrap.SelfSignedIssuer,
		SSONamespace:   "sso",
		ZitadelService: bootstrap.ZitadelService,
	}
}

// Validate refuse un domaine ou une image qui sortirait du gabarit (injection dans le YAML).
func (o Options) Validate() error {
	if len(o.Domain) > 253 || !domainRe.MatchString(o.Domain) {
		return fmt.Errorf("%w: domain %q", ErrInvalidOptions, o.Domain)
	}
	for name, v := range map[string]string{"namespace": o.Namespace, "issuer": o.Issuer, "sso namespace": o.SSONamespace, "zitadel service": o.ZitadelService} {
		if !domainRe.MatchString(v+".x") || strings.Contains(v, ".") {
			return fmt.Errorf("%w: %s %q", ErrInvalidOptions, name, v)
		}
	}
	for _, img := range []string{o.SentinelImage, o.WebImage} {
		if !imageRe.MatchString(img) {
			return fmt.Errorf("%w: image %q", ErrInvalidOptions, img)
		}
	}
	if o.LocalCluster != "" && (!clusterNameRe.MatchString(o.LocalCluster) || !environments[o.LocalEnvironment]) {
		return fmt.Errorf("%w: local cluster %q (%q)", ErrInvalidOptions, o.LocalCluster, o.LocalEnvironment)
	}
	return nil
}

// Request : demande d'installation des modules du socle sur le domaine, avec l'émetteur autosigné.
// Avec un ClusterIssuer existant, il remplace l'autorité autosignée, qui n'est pas créée.
func (o Options) Request() (bootstrap.Request, error) {
	req, err := bootstrap.ParseRequest("modules=" + strings.Join(o.Modules(), ",") + ";domain=" + o.Domain + ";issuer=" + bootstrap.IssuerSelfSigned)
	if err != nil {
		return req, err
	}
	if o.Issuer != bootstrap.SelfSignedIssuer {
		req.Issuer, req.ClusterIssuer = "", o.Issuer
	}
	req.SSONamespace, req.ZitadelService = o.SSONamespace, o.ZitadelService
	req.InternalIngress = o.InternalIngress
	return req, nil
}

// Modules : modules du socle à installer, sans sso quand un SSO existant est adopté, puis les modules en plus.
func (o Options) Modules() []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range append(append([]string(nil), BaseModules...), o.Extra...) {
		if seen[m] || (m == "sso" && o.SSONamespace != "sso") {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

// Objects rend les objets appliqués à chaque installation (ordre du manifeste : namespace d'abord).
func Objects(o Options) ([]*unstructured.Unstructured, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, o); err != nil {
		return nil, err
	}
	var out []*unstructured.Unstructured
	for _, doc := range strings.Split(buf.String(), "\n---\n") {
		obj := map[string]any{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return nil, fmt.Errorf("console manifest: %w", err)
		}
		if len(obj) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: obj})
	}
	return out, nil
}

// CAConfigMap et caKey : autorité privée montée dans la console (/etc/devzone-ca), même clé que le poste
// devzone (rôle sentinel d'infra-ansible).
const (
	CAConfigMap = "devzone-ca"
	caKey       = "devzone-ca.crt"
	// caWait borne l'attente de l'autorité autosignée, émise par cert-manager pendant l'installation du socle.
	caWait = 2 * time.Minute
)

// CAKey : nom du fichier de l'autorité dans /etc/devzone-ca (gabarit).
func (Options) CAKey() string { return caKey }

// Cluster : ce dont l'installation a besoin (bootstrap.Kube avec les droits du kubeconfig).
type Cluster interface {
	Apply(ctx context.Context, obj *unstructured.Unstructured) error
	GetSecret(ctx context.Context, namespace, name string) (map[string]string, bool, error)
	CreateSecret(ctx context.Context, obj *unstructured.Unstructured) error
	DeploymentReady(ctx context.Context, namespace, name string) (bool, error)
}

// Install applique la console : objets du manifeste, puis secrets générés s'ils manquent (jamais réécrits :
// les sondes et les agents déjà enregistrés gardent leur jeton et leur clé), puis attend les déploiements.
func Install(ctx context.Context, c Cluster, o Options, wait time.Duration) error {
	objs, err := Objects(o)
	if err != nil {
		return err
	}
	// Le namespace d'abord : les secrets générés y sont créés avant les déploiements qui les montent.
	if err := c.Apply(ctx, objs[0]); err != nil {
		return fmt.Errorf("apply %s %s: %w", objs[0].GetKind(), objs[0].GetName(), err)
	}
	if err := ensureSecrets(ctx, c, o.Namespace); err != nil {
		return err
	}
	// Avant les déploiements : la console publie son autorité aux agents dès son démarrage.
	if err := applyCA(ctx, c, o); err != nil {
		return err
	}
	for _, obj := range objs[1:] {
		if err := c.Apply(ctx, obj); err != nil {
			return fmt.Errorf("apply %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}
	return waitDeployments(ctx, c, o.Namespace, wait)
}

// applyCA donne à la console l'autorité autosignée de devzone (Secret devzone-ca de cert-manager). Avec un
// ClusterIssuer adopté, rien : son autorité est fournie par qui l'a créé (ConfigMap devzone-ca, ex. infra-ansible),
// ou c'est une autorité publique que les agents connaissent déjà.
func applyCA(ctx context.Context, c Cluster, o Options) error {
	if o.Issuer != bootstrap.SelfSignedIssuer {
		return nil
	}
	deadline := time.Now().Add(caWait)
	for {
		data, found, err := c.GetSecret(ctx, "cert-manager", bootstrap.SelfSignedCASecret)
		if err != nil {
			return fmt.Errorf("secret cert-manager/%s: %w", bootstrap.SelfSignedCASecret, err)
		}
		pem := data["ca.crt"]
		if pem == "" {
			pem = data["tls.crt"]
		}
		if found && pem != "" {
			return c.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": CAConfigMap, "namespace": o.Namespace},
				"data":     map[string]any{caKey: pem},
			}})
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("certificate authority cert-manager/%s not issued after %s", bootstrap.SelfSignedCASecret, caWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyPoll):
		}
	}
}

// ensureSecrets crée le jeton des sondes et la clé de signature s'ils manquent, et le secret des réglages vide.
func ensureSecrets(ctx context.Context, c Cluster, ns string) error {
	token, err := randomText(32)
	if err != nil {
		return err
	}
	seed, err := randomText(32)
	if err != nil {
		return err
	}
	for name, data := range map[string]map[string]any{
		EventsTokenSecret: {"token": token},
		SigningKeySecret:  {"privateKey": seed},
		// Réglages saisis dans la console (jetons GitLab, registre) : vide à la création.
		"sentinel-secrets": {},
		// Tenu par la console, qui ne peut que modifier des Secrets nommés : créé vide.
		LocalRegistrationSecret: {},
	} {
		_, found, err := c.GetSecret(ctx, ns, name)
		if err != nil {
			return fmt.Errorf("secret %s/%s: %w", ns, name, err)
		}
		if found {
			continue
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
			"metadata":   map[string]any{"name": name, "namespace": ns},
			"stringData": data,
		}}
		if err := c.CreateSecret(ctx, obj); err != nil {
			return fmt.Errorf("secret %s/%s: %w", ns, name, err)
		}
	}
	return nil
}

// randomText : n octets aléatoires en base64 URL sans remplissage (format lu par la sentinelle pour la graine).
func randomText(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// waitDeployments attend que chaque déploiement de la console soit prêt, au plus wait.
func waitDeployments(ctx context.Context, c Cluster, ns string, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for _, name := range Deployments {
		for {
			ready, err := c.DeploymentReady(ctx, ns, name)
			if err != nil {
				return fmt.Errorf("deployment %s/%s: %w", ns, name, err)
			}
			if ready {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("deployment %s/%s not ready after %s", ns, name, wait)
			case <-time.After(readyPoll):
			}
		}
	}
	return nil
}

// ModuleLister : état des Applications des modules (bootstrap.Kube.Modules).
type ModuleLister interface {
	Modules(ctx context.Context) ([]bootstrap.ModuleStatus, error)
}

// WaitModules attend que chaque module demandé soit sain (Healthy, et Synced ou installé hors devzone).
// external : modules laissés tels quels car déjà installés hors devzone, réputés sains.
func WaitModules(ctx context.Context, l ModuleLister, names, external []string, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	skip := map[string]bool{}
	for _, n := range external {
		skip[n] = true
	}
	for {
		mods, err := l.Modules(ctx)
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("modules: %w", err)
		}
		state := map[string]bootstrap.ModuleStatus{}
		for _, m := range mods {
			state[m.Name] = m
		}
		var pending []string
		for _, n := range names {
			m := state[n]
			if !skip[n] && (m.Health != "Healthy" || m.Sync != "Synced") {
				pending = append(pending, n)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("modules not healthy after %s: %s", wait, strings.Join(pending, ", "))
		case <-time.After(readyPoll):
		}
	}
}
