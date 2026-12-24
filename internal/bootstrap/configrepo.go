package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Noms du dépôt de configuration dans Argo CD.
const (
	// ConfigRepoSecret : Secret de dépôt lu par Argo CD (label secret-type=repository).
	ConfigRepoSecret = "devzone-config-repo"
	// ConfigCredsSecret : modèle d'identifiants (secret-type=repo-creds) pour les dépôts d'un même préfixe.
	ConfigCredsSecret = "devzone-config-repo-creds"
	// ConfigApplication : Application racine (app of apps) qui suit le dépôt de configuration.
	ConfigApplication   = "devzone-config"
	repoSecretTypeLabel = "argocd.argoproj.io/secret-type"
	defaultConfigBranch = "main"
	defaultConfigPath   = "."
	defaultRepoUsername = "git"
	// ConfigFieldManager : gestionnaire des réglages du dépôt de configuration. Pourquoi distinct de FieldManager :
	// réappliquer le manifeste d'Argo CD (gestionnaire devzone-agent) ne doit pas retirer application.namespaces.
	ConfigFieldManager = "devzone-config-repo"
	maxAppNamespaces   = 10
	appNamespacesKey   = "application.namespaces"
	// appNamespacesAnnotation : posée sur le gabarit des pods qui lisent le réglage, pour les redémarrer s'il change.
	appNamespacesAnnotation = "devzone.io/app-namespaces"
	appNamespacesRole       = "devzone-argocd-server-applications"
)

// ErrInvalidConfigRepo : dépôt de configuration refusé (URL, branche ou chemin).
var ErrInvalidConfigRepo = errors.New("invalid config repository")

// ConfigRepo est le dépôt Git que suit Argo CD. Les identifiants (Password : jeton d'accès, SSHKey : clé privée)
// sont lus sur le poste de l'utilisateur et rangés dans le cluster seulement ; ils ne passent jamais par la console.
type ConfigRepo struct {
	URL      string
	Branch   string
	Path     string
	Username string
	Password string
	SSHKey   string
	// AppNamespaces : namespaces dont Argo CD suit aussi les Applications (dépôt qui les déclare hors d'argocd).
	AppNamespaces []string
	// CredsPrefix : préfixe d'URL (propriétaire ou groupe) auquel les mêmes identifiants servent aussi, pour les
	// charts tirés d'autres dépôts privés. Vide : seuls les identifiants du dépôt de configuration sont posés.
	CredsPrefix string
}

var (
	scpLikeRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._/~-]+$`)
	branchRe  = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
	labelRe   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// ValidateConfigRepo vérifie l'URL (https, ssh:// ou git@hôte:chemin), la branche et le chemin (relatif, sans
// « .. »), puis complète les valeurs par défaut. Le message ne reprend pas les valeurs saisies.
func ValidateConfigRepo(r ConfigRepo) (ConfigRepo, error) {
	r.URL = strings.TrimSpace(r.URL)
	if !validRepoURL(r.URL) {
		return r, fmt.Errorf("%w: url must be https://, ssh:// or user@host:path", ErrInvalidConfigRepo)
	}
	if r.Branch == "" {
		r.Branch = defaultConfigBranch
	}
	if !branchRe.MatchString(r.Branch) || strings.Contains(r.Branch, "..") {
		return r, fmt.Errorf("%w: branch", ErrInvalidConfigRepo)
	}
	if r.Path == "" {
		r.Path = defaultConfigPath
	}
	clean := path.Clean(r.Path)
	if path.IsAbs(r.Path) || clean == ".." || strings.HasPrefix(clean, "../") {
		return r, fmt.Errorf("%w: path must stay inside the repository", ErrInvalidConfigRepo)
	}
	r.Path = clean
	if r.Password != "" && r.SSHKey != "" {
		return r, fmt.Errorf("%w: token and ssh key are exclusive", ErrInvalidConfigRepo)
	}
	if r.Password != "" && r.Username == "" {
		r.Username = defaultRepoUsername
	}
	if r.CredsPrefix != "" {
		if r.Password == "" && r.SSHKey == "" {
			return r, fmt.Errorf("%w: credentials prefix needs a token or an ssh key", ErrInvalidConfigRepo)
		}
		if !validCredsPrefix(r.CredsPrefix, r.URL) {
			return r, fmt.Errorf("%w: credentials prefix must end with / and prefix the repository url", ErrInvalidConfigRepo)
		}
	}
	namespaces, err := validAppNamespaces(r.AppNamespaces)
	if err != nil {
		return r, err
	}
	r.AppNamespaces = namespaces
	return r, nil
}

// validAppNamespaces : noms DNS, sans argocd (déjà suivi), au plus maxAppNamespaces, sans doublon, ordre gardé.
func validAppNamespaces(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range in {
		ns := strings.TrimSpace(raw)
		if ns == "" || seen[ns] {
			continue
		}
		if !labelRe.MatchString(ns) || ns == ArgoNamespace {
			return nil, fmt.Errorf("%w: application namespace", ErrInvalidConfigRepo)
		}
		seen[ns] = true
		out = append(out, ns)
	}
	if len(out) > maxAppNamespaces {
		return nil, fmt.Errorf("%w: at most %d application namespaces", ErrInvalidConfigRepo, maxAppNamespaces)
	}
	return out, nil
}

// validCredsPrefix : préfixe terminé par « / », que l'URL du dépôt prolonge, avec au moins un segment de chemin
// (ou la partie avant « : » d'une URL utilisateur@hôte:chemin) : jamais un hôte entier.
func validCredsPrefix(prefix, repoURL string) bool {
	if !strings.HasSuffix(prefix, "/") || !strings.HasPrefix(repoURL, prefix) || len(prefix) >= len(repoURL) {
		return false
	}
	if scpLikeRe.MatchString(repoURL) {
		_, owner, ok := strings.Cut(prefix, ":")
		return ok && strings.Trim(owner, "/") != ""
	}
	u, err := url.Parse(prefix)
	return err == nil && (u.Scheme == "https" || u.Scheme == "ssh") && u.Host != "" && strings.Trim(u.Path, "/") != ""
}

func validRepoURL(raw string) bool {
	if scpLikeRe.MatchString(raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Path == "" || u.Path == "/" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "ssh"
}

// ConfigureRepo enregistre le dépôt de configuration dans Argo CD puis l'Application racine qui le suit.
// Argo CD doit être installé (InstallArgoCD). Idempotent : appliquer de nouveau remplace URL, branche et identifiants.
func (in *Installer) ConfigureRepo(ctx context.Context, repo ConfigRepo) error {
	repo, err := ValidateConfigRepo(repo)
	if err != nil {
		return err
	}
	if err := in.cluster.Apply(ctx, repoSecret(repo)); err != nil {
		return fmt.Errorf("config repository secret: %w", err)
	}
	if repo.CredsPrefix != "" {
		if err := in.cluster.Apply(ctx, credsSecret(repo)); err != nil {
			return fmt.Errorf("config repository credentials template: %w", err)
		}
	}
	if err := in.followAppNamespaces(ctx, repo.AppNamespaces); err != nil {
		return err
	}
	if err := in.cluster.Apply(ctx, configApplication(repo)); err != nil {
		return fmt.Errorf("config application: %w", err)
	}
	return nil
}

// repoSecret : Secret de dépôt Argo CD ; identifiants seulement s'ils sont fournis (dépôt public sinon).
func repoSecret(r ConfigRepo) *unstructured.Unstructured {
	data := map[string]any{"type": "git", "url": r.URL}
	if r.Password != "" {
		data["username"] = r.Username
		data["password"] = r.Password
	}
	if r.SSHKey != "" {
		data["sshPrivateKey"] = r.SSHKey
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{
			"name": ConfigRepoSecret, "namespace": ArgoNamespace,
			"labels": map[string]any{repoSecretTypeLabel: "repository"},
		},
		"stringData": data,
	}}
}

// credsSecret : modèle d'identifiants Argo CD pour tous les dépôts dont l'URL commence par CredsPrefix.
func credsSecret(r ConfigRepo) *unstructured.Unstructured {
	s := repoSecret(r)
	s.SetName(ConfigCredsSecret)
	s.SetLabels(map[string]string{repoSecretTypeLabel: "repo-creds"})
	data, _, _ := unstructured.NestedMap(s.Object, "stringData")
	data["url"] = r.CredsPrefix
	delete(data, "type")
	_ = unstructured.SetNestedMap(s.Object, data, "stringData")
	return s
}

// configApplication : Application racine, en mode app of apps (répertoire parcouru récursivement).
// Pourquoi automated avec prune et selfHeal : le dépôt est la source de vérité de l'écosystème.
func configApplication(r ConfigRepo) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{
			"name": ConfigApplication, "namespace": ArgoNamespace,
			"finalizers": []any{"resources-finalizer.argocd.argoproj.io"},
		},
		"spec": map[string]any{
			"project": "default",
			"source": map[string]any{
				"repoURL": r.URL, "targetRevision": r.Branch, "path": r.Path,
				"directory": map[string]any{"recurse": true},
			},
			"destination": map[string]any{"server": "https://kubernetes.default.svc"},
			"syncPolicy": map[string]any{
				"automated":   map[string]any{"prune": true, "selfHeal": true},
				"syncOptions": []any{"CreateNamespace=true"},
			},
		},
	}}
}

// managerApplier : application côté serveur sous un autre gestionnaire de champs (Kube l'implémente).
type managerApplier interface {
	ApplyAs(ctx context.Context, manager string, obj *unstructured.Unstructured) error
}

func (in *Installer) applyConfig(ctx context.Context, obj *unstructured.Unstructured) error {
	if m, ok := in.cluster.(managerApplier); ok {
		return m.ApplyAs(ctx, ConfigFieldManager, obj)
	}
	return in.cluster.Apply(ctx, obj)
}

// followAppNamespaces fait suivre à Argo CD les Applications des namespaces donnés (apps in any namespace) :
// namespaces, réglage du contrôleur, projet default, droits du serveur, puis redémarrage des pods concernés.
func (in *Installer) followAppNamespaces(ctx context.Context, namespaces []string) error {
	if len(namespaces) == 0 {
		return nil
	}
	for _, ns := range namespaces {
		if err := in.cluster.EnsureNamespace(ctx, ns); err != nil {
			return fmt.Errorf("namespace %s: %w", ns, err)
		}
	}
	joined := strings.Join(namespaces, ",")
	objs := []*unstructured.Unstructured{cmdParams(joined), defaultProject(namespaces)}
	for _, ns := range namespaces {
		objs = append(objs, serverRole(ns), serverRoleBinding(ns))
	}
	objs = append(objs,
		restartTemplate("StatefulSet", "argocd-application-controller", joined),
		restartTemplate("Deployment", "argocd-server", joined))
	for _, o := range objs {
		if err := in.applyConfig(ctx, o); err != nil {
			return fmt.Errorf("application namespaces: %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	return nil
}

func cmdParams(joined string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "argocd-cmd-params-cm", "namespace": ArgoNamespace},
		"data":     map[string]any{appNamespacesKey: joined},
	}}
}

// defaultProject : projet default d'Argo CD (spécification par défaut) qui accepte les Applications des namespaces.
func defaultProject(namespaces []string) *unstructured.Unstructured {
	sources := make([]any, 0, len(namespaces))
	for _, ns := range namespaces {
		sources = append(sources, ns)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": map[string]any{"name": "default", "namespace": ArgoNamespace},
		"spec": map[string]any{
			"sourceRepos":              []any{"*"},
			"destinations":             []any{map[string]any{"server": "*", "namespace": "*"}},
			"clusterResourceWhitelist": []any{map[string]any{"group": "*", "kind": "*"}},
			"sourceNamespaces":         sources,
		},
	}}
}

func serverRole(ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": appNamespacesRole, "namespace": ns},
		"rules": []any{map[string]any{
			"apiGroups": []any{"argoproj.io"},
			"resources": []any{"applications"},
			"verbs":     []any{"create", "get", "list", "watch", "update", "patch", "delete"},
		}},
	}}
}

func serverRoleBinding(ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": appNamespacesRole, "namespace": ns},
		"roleRef": map[string]any{
			"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": appNamespacesRole,
		},
		"subjects": []any{map[string]any{
			"kind": "ServiceAccount", "name": "argocd-server", "namespace": ArgoNamespace,
		}},
	}}
}

// restartTemplate : annotation du gabarit de pods ; sa valeur change avec la liste, ce qui relance les pods.
func restartTemplate(kind, name, joined string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ArgoNamespace},
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{appNamespacesAnnotation: joined},
		}}},
	}}
}
