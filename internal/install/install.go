// Package install installe l'agent devzone dans un cluster depuis un poste qui a son kubeconfig
// (devzonectl agent install), et pose ou retire l'opt-in au bootstrap du socle.
//
// Pourquoi client-go et non kubectl : l'outil autonome ne doit dépendre de rien d'autre que du kubeconfig.
// Pourquoi le jeton va directement dans le Secret : il n'apparaît ni dans un manifeste, ni dans une sortie.
package install

import (
	"bytes"
	"context"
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
			if err := setAgentContainer(o.Object, version, platform); err != nil {
				return nil, err
			}
		}
	}
	return objs, nil
}

// Run installe l'agent : namespace, Secret (jeton) et ConfigMap (autorité locale), reste du manifeste,
// opt-in éventuel, puis attente du démarrage. Chaque étape est rapportée sur out.
func Run(ctx context.Context, opts Options, cluster Cluster, out io.Writer) error {
	if opts.Token == "" {
		return errors.New("empty registration token")
	}
	objs, err := Render(opts.Version, opts.Platform)
	if err != nil {
		return err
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
func setAgentContainer(obj map[string]any, version, platform string) error {
	containers, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
	for i, c := range containers {
		ctr, _ := c.(map[string]any)
		if ctr == nil || ctr["name"] != agentContainer {
			continue
		}
		ctr["image"] = ImageRepo + ":" + version
		env, _ := ctr["env"].([]any)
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
