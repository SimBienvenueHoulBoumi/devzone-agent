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
	// ConfigApplication : Application racine (app of apps) qui suit le dépôt de configuration.
	ConfigApplication   = "devzone-config"
	repoSecretTypeLabel = "argocd.argoproj.io/secret-type"
	defaultConfigBranch = "main"
	defaultConfigPath   = "."
	defaultRepoUsername = "git"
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
}

var (
	scpLikeRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._/~-]+$`)
	branchRe  = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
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
	return r, nil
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
