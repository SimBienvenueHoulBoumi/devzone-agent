// Package install installe l'agent devzone dans un cluster depuis un poste qui a son kubeconfig
// (devzonectl agent install), et pose ou retire l'opt-in au bootstrap du socle.
//
// Pourquoi client-go et non kubectl : l'outil autonome ne doit dépendre de rien d'autre que du kubeconfig.
// Pourquoi le jeton va directement dans le Secret : il n'apparaît ni dans un manifeste, ni dans une sortie.
package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/deploy"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

// Noms figés par le manifeste de l'agent.
const (
	Namespace      = "devzone-agent"
	SecretName     = "devzone-agent"
	TokenKey       = "registrationToken"
	CAConfigMap    = "devzone-ca"
	CAKey          = "devzone-ca.crt"
	DeploymentName = "devzone-agent"
	ImageRepo      = "ghcr.io/simbienvenuehoulboumi/devzone-agent/agent"
	agentContainer = "agent"
	maxTokenBytes  = 4096
	pollInterval   = 2 * time.Second
)

var versionRe = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// Cluster est le port vers le cluster cible ; Kube l'implémente avec client-go.
type Cluster interface {
	// Apply applique l'objet côté serveur.
	Apply(ctx context.Context, obj *unstructured.Unstructured) error
	// Delete supprime l'objet ; absent, ce n'est pas une erreur.
	Delete(ctx context.Context, obj *unstructured.Unstructured) error
	// UpsertSecretKey écrit une clé du Secret, en le créant s'il manque ; les autres clés sont conservées.
	UpsertSecretKey(ctx context.Context, namespace, name, key string, value []byte) error
	// UpsertConfigMapKey écrit une clé de la ConfigMap, en la créant si elle manque.
	UpsertConfigMapKey(ctx context.Context, namespace, name, key, value string) error
	// DeploymentReady indique si le Deployment a au moins un réplica disponible.
	DeploymentReady(ctx context.Context, namespace, name string) (bool, error)
	// Get lit l'objet désigné par obj (apiVersion, kind, namespace, nom) ; found est faux s'il n'existe pas.
	Get(ctx context.Context, obj *unstructured.Unstructured) (current *unstructured.Unstructured, found bool, err error)
}

// Options décrit une installation. Token n'est jamais affiché.
type Options struct {
	// Context est le contexte kubeconfig résolu, affiché pour que l'utilisateur sache où il installe.
	Context  string
	Platform string
	Version  string
	Token    string
	// CA est l'autorité locale de la plateforme (PEM) ; vide, les racines système suffisent.
	CA []byte
	// AllowBootstrap applique aussi l'opt-in : la console pourra installer Argo CD et les modules du socle.
	AllowBootstrap bool
	// Wait borne l'attente du démarrage de l'agent ; 0 n'attend pas.
	Wait time.Duration
	// Registry : registre de l'organisation (paquet hors ligne) ; l'image de l'agent et ses installations en
	// viennent. Vide : sources publiques.
	Registry string
	// NoUpdateCheck : l'agent ne lit pas les versions essayées publiées sur GitHub.
	NoUpdateCheck bool
}

// ValidatePlatform exige une URL https ; le message ne reprend pas la valeur saisie.
func ValidatePlatform(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("--platform must be an https URL (e.g. https://devzone.example)")
	}
	return nil
}

// ValidateVersion exige une release publiée au format vX.Y.Z.
func ValidateVersion(v string) error {
	if !versionRe.MatchString(v) {
		return errors.New("invalid agent version (vX.Y.Z expected): use --version")
	}
	return nil
}

// ReadToken renvoie le jeton donné, ou le lit sur stdin si arg vaut « - ». Le jeton n'apparaît dans aucune erreur.
func ReadToken(arg string, stdin io.Reader) (string, error) {
	if arg == "" {
		return "", errors.New("--token is required (registration token, or - to read it from standard input)")
	}
	if arg != "-" {
		return arg, nil
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxTokenBytes))
	if err != nil {
		return "", fmt.Errorf("read the token from standard input: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("empty token on standard input")
	}
	return tok, nil
}

// Render renvoie les objets du manifeste de l'agent, image et URL de la plateforme réglées.
func Render(version, platform string) ([]*unstructured.Unstructured, error) {
	return RenderFrom(version, platform, "")
}

// RenderFrom : Render, avec l'image de l'agent et ses installations tirées de registry (vide : ghcr).
func RenderFrom(version, platform, registry string) ([]*unstructured.Unstructured, error) {
	if registry != "" {
		if err := bootstrap.ValidateRegistry(registry); err != nil {
			return nil, err
		}
	}
	if err := ValidateVersion(version); err != nil {
		return nil, err
	}
	if err := ValidatePlatform(platform); err != nil {
		return nil, err
	}
	objs, err := decode(deploy.Agent)
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		if o.GetKind() == "Deployment" {
			if err := setAgentContainer(o.Object, version, platform, registry); err != nil {
				return nil, err
			}
		}
	}
	return objs, nil
}

// updateCheckEnv : « off », l'agent ne lit pas les versions essayées publiées sur GitHub.
const updateCheckEnv = "DEVZONE_UPDATE_CHECK"

// skipUpdateCheck coupe cette lecture dans le déploiement de l'agent.
func skipUpdateCheck(objs []*unstructured.Unstructured) error {
	for _, o := range objs {
		if o.GetKind() != "Deployment" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		for _, c := range containers {
			if ctr, _ := c.(map[string]any); ctr != nil && ctr["name"] == agentContainer {
				env, _ := ctr["env"].([]any)
				ctr["env"] = append(env, map[string]any{"name": updateCheckEnv, "value": "off"})
			}
		}
		if err := unstructured.SetNestedSlice(o.Object, containers, "spec", "template", "spec", "containers"); err != nil {
			return err
		}
	}
	return nil
}

// DigestAnnotation : empreinte du jeton et de l'autorité de l'installation, sur le modèle de pod de l'agent.
const DigestAnnotation = "devzone.internal/install-digest"

// installDigest : empreinte SHA-256 tronquée (jamais le jeton lui-même) du jeton et de l'autorité.
func installDigest(token string, ca []byte) string {
	h := sha256.New()
	h.Write([]byte(token))
	h.Write([]byte{0})
	h.Write(ca)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Run installe l'agent : namespace, Secret (jeton) et ConfigMap (autorité locale), reste du manifeste,
// opt-in éventuel, puis attente du démarrage. Chaque étape est rapportée sur out.
func Run(ctx context.Context, opts Options, cluster Cluster, out io.Writer) error {
	if opts.Token == "" {
		return errors.New("empty registration token")
	}
	objs, err := RenderFrom(opts.Version, opts.Platform, opts.Registry)
	if err != nil {
		return err
	}
	if opts.NoUpdateCheck {
		if err := skipUpdateCheck(objs); err != nil {
			return err
		}
	}
	// Pourquoi : l'agent ne lit son jeton et son autorité qu'au démarrage ; une réinstallation avec d'autres
	// valeurs doit le redémarrer, une réinstallation identique non.
	for _, o := range objs {
		if o.GetKind() == "Deployment" {
			if err := unstructured.SetNestedField(o.Object, installDigest(opts.Token, opts.CA),
				"spec", "template", "metadata", "annotations", DigestAnnotation); err != nil {
				return err
			}
		}
	}
	step(out, "context %s", opts.Context)
	for _, o := range objs {
		if o.GetKind() == "Namespace" {
			if err := cluster.Apply(ctx, o); err != nil {
				return fmt.Errorf("namespace %s: %w", o.GetName(), err)
			}
		}
	}
	if err := cluster.UpsertSecretKey(ctx, Namespace, SecretName, TokenKey, []byte(opts.Token)); err != nil {
		return fmt.Errorf("secret %s/%s: %w", Namespace, SecretName, err)
	}
	step(out, "registration token stored in secret %s/%s", Namespace, SecretName)
	if len(opts.CA) > 0 {
		if err := cluster.UpsertConfigMapKey(ctx, Namespace, CAConfigMap, CAKey, string(opts.CA)); err != nil {
			return fmt.Errorf("configmap %s/%s: %w", Namespace, CAConfigMap, err)
		}
		step(out, "local certificate authority stored in configmap %s/%s", Namespace, CAConfigMap)
	}
	for _, o := range objs {
		if o.GetKind() == "Namespace" {
			continue
		}
		if err := cluster.Apply(ctx, o); err != nil {
			return fmt.Errorf("apply %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	step(out, "agent %s manifest applied (platform %s)", opts.Version, opts.Platform)
	if opts.AllowBootstrap {
		if err := applyAll(ctx, cluster, deploy.Installer); err != nil {
			return fmt.Errorf("bootstrap opt-in: %w", err)
		}
		step(out, "base bootstrap allowed (revoke with: devzonectl agent revoke-bootstrap)")
	}
	if opts.Wait <= 0 {
		return nil
	}
	return waitReady(ctx, cluster, opts.Wait, out)
}

// Allow applique l'opt-in au bootstrap sur un agent déjà installé.
func Allow(ctx context.Context, kubeContext string, cluster Cluster, out io.Writer) error {
	if err := applyAll(ctx, cluster, deploy.Installer); err != nil {
		return fmt.Errorf("bootstrap opt-in: %w", err)
	}
	step(out, "base bootstrap allowed on context %s (revoke with: devzonectl agent revoke-bootstrap)", kubeContext)
	return nil
}

// Revoke retire l'opt-in : l'agent repasse en lecture seule ; les modules installés restent gérés par Argo CD.
func Revoke(ctx context.Context, kubeContext string, cluster Cluster, out io.Writer) error {
	objs, err := decode(deploy.Installer)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if err := cluster.Delete(ctx, o); err != nil {
			return fmt.Errorf("delete %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	step(out, "base bootstrap revoked on context %s", kubeContext)
	return nil
}

// sleep est remplaçable par les tests.
var sleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// waitReady attend qu'un réplica de l'agent soit disponible, au plus timeout.
func waitReady(ctx context.Context, cluster Cluster, timeout time.Duration, out io.Writer) error {
	step(out, "waiting for the agent to start (at most %s)", timeout)
	deadline := time.Now().Add(timeout)
	for {
		ok, err := cluster.DeploymentReady(ctx, Namespace, DeploymentName)
		if err == nil && ok {
			step(out, "agent started: it registers with the platform and shows up in the console")
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("agent not started after %s: kubectl -n %s describe deployment %s", timeout, Namespace, DeploymentName)
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func applyAll(ctx context.Context, cluster Cluster, manifest []byte) error {
	objs, err := decode(manifest)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if err := cluster.Apply(ctx, o); err != nil {
			return fmt.Errorf("apply %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	return nil
}

func step(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, "✔ "+format+"\n", args...)
}

// decode lit un manifeste multi-documents ; les documents vides (commentaires seuls) sont ignorés.
func decode(manifest []byte) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, part := range bytes.Split(manifest, []byte("\n---\n")) {
		var obj map[string]any
		if err := yaml.Unmarshal(part, &obj); err != nil {
			return nil, fmt.Errorf("embedded manifest unreadable: %w", err)
		}
		if len(obj) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: obj})
	}
	if len(out) == 0 {
		return nil, errors.New("embedded manifest empty")
	}
	return out, nil
}

// setAgentContainer règle l'image du conteneur de l'agent et sa variable PLATFORM_URL.
func setAgentContainer(obj map[string]any, version, platform, registry string) error {
	containers, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
	for i, c := range containers {
		ctr, _ := c.(map[string]any)
		if ctr == nil || ctr["name"] != agentContainer {
			continue
		}
		ctr["image"] = ImageRepo + ":" + version
		env, _ := ctr["env"].([]any)
		if registry != "" {
			ctr["image"] = bootstrap.MirrorImage(registry, ImageRepo+":"+version)
			env = append(env, map[string]any{"name": "DEVZONE_REGISTRY", "value": registry})
			ctr["env"] = env
		}
		for _, e := range env {
			v, _ := e.(map[string]any)
			if v != nil && v["name"] == "PLATFORM_URL" {
				v["value"] = platform
				containers[i] = ctr
				return unstructured.SetNestedSlice(obj, containers, "spec", "template", "spec", "containers")
			}
		}
		return errors.New("embedded manifest: PLATFORM_URL missing from the agent container")
	}
	return errors.New("embedded manifest: agent container missing")
}

// UpgradeOptions décrit une mise à jour d'un agent déjà installé.
type UpgradeOptions struct {
	Context string
	Version string
	// Wait borne l'attente du déploiement de la nouvelle version ; 0 n'attend pas.
	Wait time.Duration
}

// Upgrade passe l'agent installé à opts.Version sans nouvel enregistrement : l'URL de la plateforme est relue
// dans le déploiement en place ; le Secret du jeton et la ConfigMap de l'autorité ne sont pas touchés. L'accord
// au bootstrap n'est réappliqué que s'il est déjà donné (ses droits peuvent changer d'une version à l'autre).
func Upgrade(ctx context.Context, opts UpgradeOptions, cluster Cluster, out io.Writer) error {
	current, found, err := cluster.Get(ctx, ref("apps/v1", "Deployment", Namespace, DeploymentName))
	if err != nil {
		return fmt.Errorf("deployment %s/%s: %w", Namespace, DeploymentName, err)
	}
	if !found {
		return fmt.Errorf("no agent installed on context %s: install it with devzonectl agent install", opts.Context)
	}
	platform, previous, registry, offline, err := installedAgent(current.Object)
	if err != nil {
		return err
	}
	objs, err := RenderFrom(opts.Version, platform, registry)
	if err != nil {
		return err
	}
	if offline {
		if err := skipUpdateCheck(objs); err != nil {
			return err
		}
	}
	step(out, "context %s: agent %s -> %s (platform %s)", opts.Context, previous, opts.Version, platform)
	for _, o := range objs {
		if err := cluster.Apply(ctx, o); err != nil {
			return fmt.Errorf("apply %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	step(out, "agent %s manifest applied", opts.Version)
	_, allowed, err := cluster.Get(ctx, ref("rbac.authorization.k8s.io/v1", "RoleBinding", Namespace, bootstrapBinding))
	if err != nil {
		return fmt.Errorf("bootstrap opt-in: %w", err)
	}
	if allowed {
		if err := applyAll(ctx, cluster, deploy.Installer); err != nil {
			return fmt.Errorf("bootstrap opt-in: %w", err)
		}
		step(out, "base bootstrap opt-in kept")
	}
	if opts.Wait <= 0 {
		return nil
	}
	return waitRolledOut(ctx, cluster, opts.Wait, out)
}

// bootstrapBinding : RoleBinding de l'accord au bootstrap (deploy/devzone-installer.yaml), signe qu'il est donné.
const bootstrapBinding = "devzone-agent-bootstrap"

func ref(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{}
	o.SetAPIVersion(apiVersion)
	o.SetKind(kind)
	o.SetNamespace(namespace)
	o.SetName(name)
	return o
}

// installedAgent lit PLATFORM_URL, DEVZONE_REGISTRY, DEVZONE_UPDATE_CHECK (offline : coupée) et la version de l'image du conteneur de l'agent en place.
func installedAgent(obj map[string]any) (platform, version, registry string, offline bool, err error) {
	containers, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
	for _, c := range containers {
		ctr, _ := c.(map[string]any)
		if ctr == nil || ctr["name"] != agentContainer {
			continue
		}
		image, _ := ctr["image"].(string)
		if i := strings.LastIndex(image, ":"); i >= 0 {
			version = image[i+1:]
		}
		env, _ := ctr["env"].([]any)
		for _, e := range env {
			if v, _ := e.(map[string]any); v != nil && v["name"] == "PLATFORM_URL" {
				platform, _ = v["value"].(string)
			}
			if v, _ := e.(map[string]any); v != nil && v["name"] == "DEVZONE_REGISTRY" {
				registry, _ = v["value"].(string)
			}
			if v, _ := e.(map[string]any); v != nil && v["name"] == updateCheckEnv {
				offline = v["value"] == "off"
			}
		}
		if err := ValidatePlatform(platform); err != nil {
			return "", "", "", false, fmt.Errorf("installed agent: %w", err)
		}
		return platform, version, registry, offline, nil
	}
	return "", "", "", false, errors.New("installed agent: container agent missing")
}

// waitRolledOut attend que la nouvelle version soit déployée : génération observée, réplicas à jour et disponibles.
func waitRolledOut(ctx context.Context, cluster Cluster, timeout time.Duration, out io.Writer) error {
	step(out, "waiting for the new version to roll out (at most %s)", timeout)
	deadline := time.Now().Add(timeout)
	for {
		d, found, err := cluster.Get(ctx, ref("apps/v1", "Deployment", Namespace, DeploymentName))
		if err == nil && found && rolledOut(d.Object) {
			step(out, "agent upgraded: it reconnects to the platform by itself")
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("agent not rolled out after %s: kubectl -n %s rollout status deployment %s", timeout, Namespace, DeploymentName)
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func rolledOut(obj map[string]any) bool {
	gen, _, _ := unstructured.NestedInt64(obj, "metadata", "generation")
	observed, _, _ := unstructured.NestedInt64(obj, "status", "observedGeneration")
	want, found, _ := unstructured.NestedInt64(obj, "spec", "replicas")
	if !found {
		want = 1
	}
	updated, _, _ := unstructured.NestedInt64(obj, "status", "updatedReplicas")
	available, _, _ := unstructured.NestedInt64(obj, "status", "availableReplicas")
	total, _, _ := unstructured.NestedInt64(obj, "status", "replicas")
	return observed >= gen && updated >= want && available >= want && total == updated
}
