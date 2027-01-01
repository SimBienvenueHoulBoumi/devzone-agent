// devzonectl (autonome) installe l'agent devzone dans un cluster depuis n'importe quel poste qui a son
// kubeconfig : c'est la commande que la console affiche à l'onboarding. Il ne porte que les commandes
// « agent » ; l'outil complet de la plateforme reste dans infra-ansible.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bundle"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/install"
)

// version est réglée à la compilation (-X main.version=<tag>) ; c'est aussi la version d'agent installée par défaut.
var version = "dev"

const usage = `usage:
  devzonectl up [--modules <gitlab,nexus,monitoring>] [--memory <GB>] [--yes]
                                                    install devzone on this machine, or start it again
                [--domain <domain>] [--name <name>] [--no-machine-access] [--no-update-check]
  devzonectl stop                                   stop it, nothing is deleted
  devzonectl password                               password of the first account
  devzonectl delete                                 delete it with all its data

on an existing Kubernetes cluster:
  devzonectl agent install --platform <url> --token <token|-> [--context <ctx>] [--kubeconfig <file>]
                           | --from-console [--console-namespace <ns>]   on the cluster of the console: no token to copy
                           [--version <vX.Y.Z>] [--ca-file <pem> | --ca-sha256 <fingerprint>] [--allow-bootstrap] [--wait <duration>]
                           [--registry <host[:port]/path>]   agent and its installations from the offline bundle
                           [--no-update-check]               do not read the tried versions on GitHub once a day
                           [config repository options]
  devzonectl agent upgrade [--version <vX.Y.Z>] [--context <ctx>] [--kubeconfig <file>] [--wait <duration>]
  devzonectl agent allow-bootstrap [--context <ctx>] [--kubeconfig <file>] [config repository options]
  devzonectl agent revoke-bootstrap [--context <ctx>] [--kubeconfig <file>]
  devzonectl console install --domain <domain> [--context <ctx>] [--kubeconfig <file>] [--wait <duration>]
                             [--cluster-issuer <name>] [--sso-namespace <ns>]   adopt an existing issuer or SSO
                             [--sentinel-image <ref>] [--web-image <ref>]       images other than the pinned ones
                             [--zitadel-service <name>]                         Service of a Zitadel installed outside devzone
                             [--registry <host[:port]/path>]                    install from the offline bundle pushed there
                             [--modules <a,b>]                                  catalog modules installed with the base
                             [--no-update-check]                                do not look for new versions on GitHub once a day
                             [--local-cluster <name> [--local-environment <dev|recette|prod>]]
                                                                                the console registers its own cluster
  devzonectl bundle create --output <file.tar> [--modules <a,b>] [--agent-version <vX.Y.Z>] [--plan]
                            [--platform <os/arch,…>]   architectures kept (default: all)
  devzonectl bundle push --bundle <file.tar|dir> --registry <host[:port]/path> [--ca-file <pem>] [--plain-http]
                            load the bundle into the organization registry (credentials: docker login)
                            offline bundle: catalog charts and every image, at their pinned versions
  devzonectl bundle export-image --bundle <file.tar|dir> --image <ref> --output <file.tar> [--platform <os/arch>]
                            one image of the bundle as a docker archive, to load on a node without a registry
  devzonectl registry start --bundle <file.tar|dir> [--context <ctx>] [--kubeconfig <file>] [--node <name>]
                            [--port <port>] [--size <quantity>] [--ca-output <devzone-registry-ca.crt>]
                            a zot registry in a cluster without one (its image already loaded on the node),
                            loaded with the bundle; prints how the nodes trust it
  devzonectl version

config repository options (Argo CD follows this repository; needs the bootstrap opt-in):
  --config-repo <https://…|ssh://…|git@host:path> [--config-branch <main>] [--config-path <.>]
  [--config-repo-username <git> --config-repo-token-file <file> | --config-repo-ssh-key <file>]
  [--config-app-namespaces <ns,…>]   namespaces whose Applications Argo CD also follows
  [--config-repo-creds-prefix <url/>] reuse the credentials for every repository under this prefix (owner, group)`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Avertissements de l'API destinés aux auteurs de manifestes, sans utilité pour qui installe.
	rest.SetDefaultWarningHandler(rest.NoWarnings{})
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, newCluster); err != nil {
		fmt.Fprintln(os.Stderr, "devzonectl:", err)
		stop()
		os.Exit(1)
	}
}

// clusterFactory ouvre le cluster du kubeconfig ; remplacée dans les tests.
type clusterFactory func(kubeconfig, kubeContext string) (install.Cluster, string, error)

func newCluster(kubeconfig, kubeContext string) (install.Cluster, string, error) {
	return install.NewKube(kubeconfig, kubeContext)
}

// argoInstaller installe Argo CD et enregistre le dépôt de configuration (bootstrap.Installer).
type argoInstaller interface {
	InstallArgoCD(ctx context.Context) error
	ConfigureRepo(ctx context.Context, repo bootstrap.ConfigRepo) error
}

// openArgo ouvre l'installateur sous le compte devzone-installer (impersonation avec le kubeconfig de
// l'utilisateur, donc après l'opt-in) ; remplacée dans les tests.
var openArgo = func(kubeconfig, kubeContext string) (argoInstaller, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules,
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	if err != nil {
		return nil, err
	}
	kube, err := bootstrap.NewKube(cfg, install.Namespace)
	if err != nil {
		return nil, err
	}
	return bootstrap.NewInstaller(kube), nil
}

// repoFlags : options du dépôt de configuration, communes à install et allow-bootstrap.
type repoFlags struct {
	url, branch, path, username, tokenFile, sshKeyFile, appNamespaces, credsPrefix *string
}

func addRepoFlags(fs *flag.FlagSet) repoFlags {
	return repoFlags{
		url:        fs.String("config-repo", "", ""),
		branch:     fs.String("config-branch", "", ""),
		path:       fs.String("config-path", "", ""),
		username:   fs.String("config-repo-username", "", ""),
		tokenFile:  fs.String("config-repo-token-file", "", ""),
		sshKeyFile: fs.String("config-repo-ssh-key", "", ""),
		// Namespaces dont Argo CD suit aussi les Applications, séparés par des virgules.
		appNamespaces: fs.String("config-app-namespaces", "", ""),
		// Préfixe d'URL (propriétaire) auquel les mêmes identifiants servent aussi.
		credsPrefix: fs.String("config-repo-creds-prefix", "", ""),
	}
}

// repo lit les identifiants sur le poste et valide le dépôt ; nil sans --config-repo.
// Pourquoi des fichiers : le jeton d'accès n'apparaît ni dans la commande, ni dans l'historique du shell.
func (f repoFlags) repo() (*bootstrap.ConfigRepo, error) {
	if *f.url == "" {
		if *f.branch != "" || *f.path != "" || *f.username != "" || *f.tokenFile != "" || *f.sshKeyFile != "" ||
			*f.appNamespaces != "" || *f.credsPrefix != "" {
			return nil, errors.New("config repository options need --config-repo")
		}
		return nil, nil
	}
	r := bootstrap.ConfigRepo{
		URL: *f.url, Branch: *f.branch, Path: *f.path, Username: *f.username, CredsPrefix: *f.credsPrefix,
	}
	if *f.appNamespaces != "" {
		r.AppNamespaces = strings.Split(*f.appNamespaces, ",")
	}
	if *f.tokenFile != "" {
		b, err := os.ReadFile(*f.tokenFile)
		if err != nil {
			return nil, fmt.Errorf("config repository token: %w", err)
		}
		r.Password = strings.TrimSpace(string(b))
	}
	if *f.sshKeyFile != "" {
		b, err := os.ReadFile(*f.sshKeyFile)
		if err != nil {
			return nil, fmt.Errorf("config repository ssh key: %w", err)
		}
		r.SSHKey = string(b)
	}
	valid, err := bootstrap.ValidateConfigRepo(r)
	if err != nil {
		return nil, err
	}
	return &valid, nil
}

// setupArgo installe Argo CD puis, s'il est donné, enregistre le dépôt de configuration.
func setupArgo(ctx context.Context, kubeconfig, kubeContext string, repo *bootstrap.ConfigRepo, out io.Writer) error {
	argo, err := openArgo(kubeconfig, kubeContext)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	if err := argo.InstallArgoCD(ctx); err != nil {
		return fmt.Errorf("argo cd: %w", err)
	}
	fmt.Fprintln(out, "✔ Argo CD installed")
	if repo == nil {
		return nil
	}
	if err := argo.ConfigureRepo(ctx, *repo); err != nil {
		return err
	}
	fmt.Fprintf(out, "✔ config repository %s (branch %s, path %s) followed by Argo CD\n", repo.URL, repo.Branch, repo.Path)
	return nil
}

func run(ctx context.Context, args []string, stdin io.Reader, out io.Writer, open clusterFactory) error {
	if len(args) == 1 && args[0] == "version" {
		_, err := fmt.Fprintln(out, version)
		return err
	}
	if len(args) > 0 {
		switch args[0] {
		case "up", "stop", "delete", "password":
			return runLocal(ctx, args[0], args[1:], stdin, out, open)
		case "machine":
			return runMachine(ctx, args[1:], out)
		}
	}
	if len(args) >= 2 && args[0] == "bundle" && args[1] == "create" {
		return runBundleCreate(ctx, args[2:], out)
	}
	if len(args) >= 2 && args[0] == "bundle" && args[1] == "push" {
		return runBundlePush(ctx, args[2:], out)
	}
	if len(args) >= 2 && args[0] == "bundle" && args[1] == "export-image" {
		return runBundleExportImage(args[2:], out)
	}
	if len(args) >= 2 && args[0] == "registry" && args[1] == "start" {
		return runRegistryStart(ctx, args[2:], out)
	}
	if len(args) >= 2 && args[0] == "console" && args[1] == "install" {
		return runConsoleInstall(ctx, args[2:], out)
	}
	if len(args) < 2 || args[0] != "agent" {
		return errors.New(usage)
	}
	switch args[1] {
	case "install":
		return runInstall(ctx, args[2:], stdin, out, open)
	case "upgrade":
		return runUpgrade(ctx, args[2:], out, open)
	case "allow-bootstrap", "revoke-bootstrap":
		return runOptIn(ctx, args[1], args[2:], out, open)
	}
	return errors.New(usage)
}

func runInstall(ctx context.Context, args []string, stdin io.Reader, out io.Writer, open clusterFactory) error {
	fs := flag.NewFlagSet("agent install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	platform := fs.String("platform", "", "")
	token := fs.String("token", "", "")
	kubeCtx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	agentVersion := fs.String("version", version, "")
	caFile := fs.String("ca-file", "", "")
	// Empreinte de l'autorité de la plateforme donnée par la console : l'autorité est téléchargée et vérifiée.
	caPin := fs.String("ca-sha256", "", "")
	allow := fs.Bool("allow-bootstrap", false, "")
	registry := fs.String("registry", "", "")
	noUpdateCheck := fs.Bool("no-update-check", false, "")
	wait := fs.Duration("wait", 2*time.Minute, "")
	// Cluster de la console : URL, autorité et jeton sont lus dans la console, l'enregistrement est attendu.
	fromConsole := fs.Bool("from-console", false, "")
	consoleNS := fs.String("console-namespace", console.Namespace, "")
	rf := addRepoFlags(fs)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent install: unexpected argument\n%s", usage)
	}
	repo, err := rf.repo()
	if err != nil {
		return err
	}
	if repo != nil && !*allow {
		return errors.New("--config-repo needs --allow-bootstrap: Argo CD is installed under the bootstrap opt-in")
	}
	if *fromConsole {
		if *platform != "" || *token != "" || *caFile != "" || *caPin != "" {
			return errors.New("--from-console reads the platform, the token and the CA from the console: drop --platform, --token, --ca-file and --ca-sha256")
		}
		if err := install.ValidateVersion(*agentVersion); err != nil {
			return err
		}
		return installFromConsole(ctx, *kubeconfig, *kubeCtx, *consoleNS, install.Options{
			Version: *agentVersion, AllowBootstrap: *allow, Wait: *wait, Registry: *registry, NoUpdateCheck: *noUpdateCheck,
		}, repo, out, open)
	}
	if err := install.ValidatePlatform(*platform); err != nil {
		return err
	}
	if err := install.ValidateVersion(*agentVersion); err != nil {
		return err
	}
	tok, err := install.ReadToken(*token, stdin)
	if err != nil {
		return err
	}
	if *caFile != "" && *caPin != "" {
		return errors.New("--ca-file and --ca-sha256 are exclusive")
	}
	var ca []byte
	if *caFile != "" {
		if ca, err = os.ReadFile(*caFile); err != nil {
			return fmt.Errorf("local certificate authority: %w", err)
		}
	}
	if *caPin != "" {
		if ca, err = fetchCA(ctx, *platform, *caPin); err != nil {
			return err
		}
		fmt.Fprintf(out, "✔ platform certificate authority checked (sha256 %s)\n", shortPin(*caPin))
	}
	cluster, name, err := open(*kubeconfig, *kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	if err := install.Run(ctx, install.Options{
		Context: name, Platform: *platform, Version: *agentVersion, Token: tok, CA: ca,
		AllowBootstrap: *allow, Wait: *wait, Registry: *registry, NoUpdateCheck: *noUpdateCheck,
	}, cluster, out); err != nil {
		return err
	}
	if !*allow {
		return nil
	}
	return setupArgo(ctx, *kubeconfig, *kubeCtx, repo, out)
}

// fetchCA : téléchargement de l'autorité épinglée, remplacé dans les tests.
var fetchCA = install.FetchPinnedCA

// registerWait : attente du jeton tenu par la console, puis de l'enregistrement de l'agent.
var registerWait = 3 * time.Minute

// installFromConsole installe l'agent du cluster de la console avec ce qu'elle lui a préparé (#158). Déjà
// enregistré, l'agent est laissé tel quel (agent upgrade le met à jour).
func installFromConsole(ctx context.Context, kubeconfig, kubeCtx, ns string, opts install.Options, repo *bootstrap.ConfigRepo, out io.Writer, open clusterFactory) error {
	cluster, name, err := open(kubeconfig, kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	registered, err := install.Registered(ctx, cluster)
	if err != nil {
		return err
	}
	if registered {
		fmt.Fprintf(out, "✔ agent already registered on %s\n", name)
	} else {
		c, err := install.FromConsole(ctx, cluster, ns, console.LocalRegistrationSecret, console.LocalRegistrationKey, registerWait)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "✔ registration prepared by the console %s\n", c.Platform)
		opts.Context, opts.Platform, opts.Token, opts.CA = name, c.Platform, c.Token, c.CA
		if err := install.Run(ctx, opts, cluster, out); err != nil {
			return err
		}
		if err := install.WaitRegistered(ctx, cluster, registerWait); err != nil {
			return err
		}
		fmt.Fprintln(out, "✔ agent registered in the console")
	}
	if !opts.AllowBootstrap {
		return nil
	}
	return setupArgo(ctx, kubeconfig, kubeCtx, repo, out)
}

func shortPin(pin string) string {
	p, err := install.NormalizePin(pin)
	if err != nil || len(p) < 12 {
		return pin
	}
	return p[:12] + "…"
}

// runUpgrade passe l'agent installé à une autre version, sans nouveau jeton d'enregistrement.
func runUpgrade(ctx context.Context, args []string, out io.Writer, open clusterFactory) error {
	fs := flag.NewFlagSet("agent upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	kubeCtx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	agentVersion := fs.String("version", version, "")
	wait := fs.Duration("wait", 5*time.Minute, "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent upgrade: unexpected argument\n%s", usage)
	}
	if err := install.ValidateVersion(*agentVersion); err != nil {
		return err
	}
	cluster, name, err := open(*kubeconfig, *kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	return install.Upgrade(ctx, install.UpgradeOptions{Context: name, Version: *agentVersion, Wait: *wait}, cluster, out)
}

func runOptIn(ctx context.Context, command string, args []string, out io.Writer, open clusterFactory) error {
	fs := flag.NewFlagSet("agent "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	kubeCtx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	var rf repoFlags
	if command == "allow-bootstrap" {
		rf = addRepoFlags(fs)
	}
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent %s: unexpected argument\n%s", command, usage)
	}
	var repo *bootstrap.ConfigRepo
	if command == "allow-bootstrap" {
		r, err := rf.repo()
		if err != nil {
			return err
		}
		repo = r
	}
	cluster, name, err := open(*kubeconfig, *kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	if command == "allow-bootstrap" {
		if err := install.Allow(ctx, name, cluster, out); err != nil {
			return err
		}
		return setupArgo(ctx, *kubeconfig, *kubeCtx, repo, out)
	}
	return install.Revoke(ctx, name, cluster, out)
}

// consoleTarget : le cluster où la console est installée, avec les droits du kubeconfig de l'administrateur.
type consoleTarget interface {
	console.Cluster
	console.ModuleLister
	// InstallBase installe Argo CD et les modules du socle ; renvoie ceux laissés tels quels (déjà installés).
	InstallBase(ctx context.Context, req bootstrap.Request) (external []string, err error)
	// EnsureMembers prépare le compte Zitadel de la page Membres et son Secret dans le namespace de la console.
	EnsureMembers(ctx context.Context, domain, namespace string) error
	// SyncAccess applique aux services les rôles de la plateforme.
	SyncAccess(ctx context.Context) error
	// Warnings : modules installés sans tout ce qui était prévu, et pourquoi.
	Warnings() map[string]string
	// Close libère l'accès ouvert vers Zitadel pendant l'installation.
	Close()
}

// ownerTarget : bootstrap.Kube sans impersonation et l'installateur des modules de l'agent.
type ownerTarget struct {
	*bootstrap.Kube
	installer *bootstrap.Installer
}

func (t ownerTarget) Close() { t.installer.Close() }

func (t ownerTarget) EnsureMembers(ctx context.Context, domain, namespace string) error {
	return t.installer.EnsureConsoleMembers(ctx, domain, namespace)
}

func (t ownerTarget) InstallBase(ctx context.Context, req bootstrap.Request) ([]string, error) {
	if err := t.installer.Run(ctx, req); err != nil {
		return nil, err
	}
	return t.installer.External(), nil
}

func (t ownerTarget) SyncAccess(ctx context.Context) error { return t.installer.SyncAccess(ctx) }

func (t ownerTarget) Warnings() map[string]string { return t.installer.Warnings() }

// openConsole ouvre le cluster du kubeconfig avec ses propres droits ; remplacée dans les tests.
var openConsole = func(kubeconfig, kubeContext, zitadelService, registry string) (consoleTarget, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules,
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	if err != nil {
		return nil, err
	}
	kube, err := bootstrap.NewOwnerKube(cfg)
	if err != nil {
		return nil, err
	}
	installer := bootstrap.NewInstaller(kube)
	// Pourquoi : devzonectl tourne sur le poste de l'administrateur, hors du cluster, où le service de
	// Zitadel ne répond pas ; la configuration du SSO passe par une redirection de port.
	installer.UseZitadelForward(cfg, zitadelService)
	if err := installer.SetRegistry(registry); err != nil {
		return nil, err
	}
	return ownerTarget{Kube: kube, installer: installer}, nil
}

// consoleSignIn : première connexion ; le mot de passe reste dans le cluster, seule la commande qui le lit est affichée.
const consoleSignIn = `
open https://%s and sign in as admin@devzone.zitadel.%s, password:
  kubectl -n zitadel get secret zitadel-admin -o jsonpath='{.data.password}' | base64 -d
(certificates come from the devzone-ca authority: kubectl -n cert-manager get secret devzone-ca -o jsonpath='{.data.ca\.crt}' | base64 -d)
`

// runConsoleInstall installe la console d'une organisation : socle (Argo CD, entrée, certificats, base,
// identité) par le code de l'agent, attente de sa santé, puis sentinel et son interface depuis les images
// publiées. Relancée, elle met à jour sans toucher aux secrets déjà générés.
func runConsoleInstall(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("console install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	domain := fs.String("domain", "", "")
	kubeCtx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	wait := fs.Duration("wait", 30*time.Minute, "")
	// Adoption d'une installation existante : son ClusterIssuer, ses middlewares SSO.
	clusterIssuer := fs.String("cluster-issuer", "", "")
	ssoNamespace := fs.String("sso-namespace", "", "")
	// Service d'un Zitadel installé hors devzone (sinon celui de la release devzone-zitadel).
	zitadelService := fs.String("zitadel-service", "", "")
	// Paquet hors ligne : registre de l'organisation où devzonectl bundle push l'a chargé.
	registry := fs.String("registry", "", "")
	// Images autres que celles épinglées : versions d'infra-ansible, registre local du paquet hors ligne.
	sentinelImage := fs.String("sentinel-image", "", "")
	webImage := fs.String("web-image", "", "")
	// Modules du catalogue en plus du socle, et enregistrement du cluster de la console par elle-même.
	modules := fs.String("modules", "", "")
	localCluster := fs.String("local-cluster", "", "")
	localEnv := fs.String("local-environment", "dev", "")
	noUpdateCheck := fs.Bool("no-update-check", false, "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 || *domain == "" {
		return fmt.Errorf("console install: --domain is required\n%s", usage)
	}
	opts := console.Defaults(*domain)
	if *clusterIssuer != "" {
		opts.Issuer = *clusterIssuer
	}
	if *ssoNamespace != "" {
		opts.SSONamespace = *ssoNamespace
	}
	if *zitadelService != "" {
		opts.ZitadelService = *zitadelService
	}
	if *registry != "" {
		if err := bootstrap.ValidateRegistry(*registry); err != nil {
			return err
		}
		opts.SentinelImage = bootstrap.MirrorImage(*registry, opts.SentinelImage)
		opts.WebImage = bootstrap.MirrorImage(*registry, opts.WebImage)
	}
	if *sentinelImage != "" {
		opts.SentinelImage = *sentinelImage
	}
	if *webImage != "" {
		opts.WebImage = *webImage
	}
	for _, m := range strings.Split(*modules, ",") {
		if m = strings.TrimSpace(m); m != "" {
			opts.Extra = append(opts.Extra, m)
		}
	}
	opts.LocalCluster, opts.LocalEnvironment, opts.NoUpdateCheck = *localCluster, *localEnv, *noUpdateCheck
	if err := opts.Validate(); err != nil {
		return err
	}
	if err := installConsole(ctx, *kubeconfig, *kubeCtx, *registry, opts, *wait, out); err != nil {
		return err
	}
	// Une installation adoptée garde ses comptes et son autorité : rien à indiquer.
	if opts.SSONamespace == "sso" {
		fmt.Fprintf(out, consoleSignIn, opts.Domain, opts.Domain)
	}
	return nil
}

// installConsole installe le socle puis la console sur le cluster choisi ; commun à console install et up.
func installConsole(ctx context.Context, kubeconfig, kubeCtx, registry string, opts console.Options, wait time.Duration, out io.Writer) error {
	req, err := opts.Request()
	if err != nil {
		return err
	}
	req.Registry = registry
	target, err := openConsole(kubeconfig, kubeCtx, opts.ZitadelService, registry)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	defer target.Close()
	fmt.Fprintf(out, "… installing Argo CD and the base modules: %s\n", strings.Join(opts.Modules(), ", "))
	external, err := target.InstallBase(ctx, req)
	if err != nil {
		return fmt.Errorf("base modules: %w", err)
	}
	if err := console.WaitModules(ctx, target, opts.Modules(), external, wait); err != nil {
		return err
	}
	fmt.Fprintln(out, "✔ base modules healthy")
	for _, name := range append(opts.Modules(), "argocd") {
		if w := target.Warnings()[name]; w != "" {
			fmt.Fprintf(out, "⚠ %s: %s (run the command again to retry)\n", name, w)
		}
	}
	// Pas bloquant : l'agent reprend cette synchronisation toutes les minutes.
	if err := target.SyncAccess(ctx); err != nil {
		fmt.Fprintf(out, "⚠ service access: %v (the agent keeps retrying)\n", err)
	}
	if err := target.EnsureMembers(ctx, opts.Domain, opts.Namespace); err != nil {
		return fmt.Errorf("members account: %w", err)
	}
	if err := console.Install(ctx, target, opts, wait); err != nil {
		return fmt.Errorf("console: %w", err)
	}
	fmt.Fprintf(out, "✔ console running in namespace %s (%s, %s)\n", opts.Namespace, opts.SentinelImage, opts.WebImage)
	return nil
}

// bundleSources : téléchargement des charts, rendu et copie des images ; remplacées dans les tests.
var bundleSources = func(dir string, platforms []v1.Platform) (bundle.ChartSource, bundle.Renderer, func() (bundle.ImageStore, error)) {
	return bundle.HTTPCharts{}, bundle.HelmRenderer{}, func() (bundle.ImageStore, error) {
		l, err := bundle.NewLayout(filepath.Join(dir, bundle.ImagesDir))
		if err != nil {
			return nil, err
		}
		l.Platforms = platforms
		return l, nil
	}
}

// runBundleCreate construit le paquet hors ligne dans un dossier de travail voisin de --output, puis l'archive.
func runBundleCreate(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("bundle create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	output := fs.String("output", "", "")
	modules := fs.String("modules", "", "")
	agentVersion := fs.String("agent-version", version, "")
	planOnly := fs.Bool("plan", false, "")
	platformList := fs.String("platform", "", "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 || (*output == "" && !*planOnly) {
		return fmt.Errorf("bundle create: --output <file.tar> is required\n%s", usage)
	}
	platforms, err := bundle.ParsePlatforms(*platformList)
	if err != nil {
		return err
	}
	opts := bundle.Options{Version: version, AgentVersion: *agentVersion}
	if *modules != "" {
		opts.Modules = strings.Split(*modules, ",")
	}
	if *planOnly {
		charts, render, _ := bundleSources("", nil)
		m, _, err := bundle.Plan(ctx, opts, charts, render)
		if err != nil {
			return err
		}
		raw, _ := json.MarshalIndent(m, "", "  ")
		_, err = fmt.Fprintln(out, string(raw))
		return err
	}
	if _, err := os.Stat(*output); err == nil {
		return fmt.Errorf("bundle create: %s already exists", *output)
	}
	target, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Dir(target), ".devzone-bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	charts, render, newStore := bundleSources(work, platforms)
	store, err := newStore()
	if err != nil {
		return err
	}
	m, err := bundle.Create(ctx, work, opts, charts, render, store, out)
	if err != nil {
		return err
	}
	if err := bundle.Archive(work, target); err != nil {
		os.Remove(target)
		return err
	}
	_, err = fmt.Fprintf(out, "✔ bundle %s: %d charts, %d images (agent %s)\n", *output, len(m.Charts), len(m.Images), m.AgentVersion)
	return err
}

// newPusher ouvre le registre de l'organisation ; remplacée dans les tests.
var newPusher = func(ca []byte, plainHTTP bool) (bundle.Pusher, error) { return bundle.NewRegistryPusher(ca, plainHTTP) }

// runBundlePush vérifie le paquet (archive ou dossier déjà déballé) et le charge dans le registre.
func runBundlePush(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("bundle push", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	src := fs.String("bundle", "", "")
	reg := fs.String("registry", "", "")
	caFile := fs.String("ca-file", "", "")
	plainHTTP := fs.Bool("plain-http", false, "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 || *src == "" || *reg == "" {
		return fmt.Errorf("bundle push: --bundle and --registry are required\n%s", usage)
	}
	if err := bundle.ValidateRegistry(*reg); err != nil {
		return err
	}
	var ca []byte
	if *caFile != "" {
		var err error
		if ca, err = os.ReadFile(*caFile); err != nil {
			return fmt.Errorf("certificate authority: %w", err)
		}
	}
	dir := *src
	if info, err := os.Stat(*src); err != nil {
		return err
	} else if !info.IsDir() {
		abs, err := filepath.Abs(*src)
		if err != nil {
			return err
		}
		work, err := os.MkdirTemp(filepath.Dir(abs), ".devzone-bundle-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		if err := bundle.Extract(abs, work); err != nil {
			return err
		}
		dir = work
	}
	pusher, err := newPusher(ca, *plainHTTP)
	if err != nil {
		return err
	}
	m, err := bundle.Push(ctx, dir, *reg, pusher, out)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "✔ %d images and %d charts in %s (charts: oci://%s/charts)\n", len(m.Images), len(m.Charts), *reg, *reg)
	return err
}
