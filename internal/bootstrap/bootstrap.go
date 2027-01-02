package bootstrap

import (
	"bytes"
	"context"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

//go:embed manifests/argocd.yaml
var argocdManifest []byte

const (
	// ArgoNamespace : namespace d'Argo CD et de ses Applications.
	ArgoNamespace = "argocd"
	// ModuleLabel marque les Applications créées par l'agent, pour les suivre.
	ModuleLabel = "devzone.io/module"
	// FieldManager : gestionnaire des champs posés par l'agent (application côté serveur).
	FieldManager = "devzone-agent"
	// ManagedLabel marque les Secrets générés par l'agent.
	ManagedLabel = "devzone.io/generated"
	// SelfSignedIssuer : ClusterIssuer cert-manager créé quand la demande choisit issuer=selfsigned.
	SelfSignedIssuer = "devzone-selfsigned"
	// SelfSignedCASecret : Secret (namespace cert-manager) de l'autorité de devzone-selfsigned.
	SelfSignedCASecret = "devzone-ca"
	crdWait            = 2 * time.Minute
	// dependencyWait borne l'attente d'une CRD qu'Argo CD installe avec un module dépendance (cnpg, cert-manager).
	dependencyWait = 8 * time.Minute
	// runTimeout borne une installation complète ; elle ne dépend pas de la session du lien.
	runTimeout = 20 * time.Minute
	// clusterIssuerCRD : CRD de cert-manager attendue avant l'émetteur autosigné.
	clusterIssuerCRD = "clusterissuers.cert-manager.io"
	// certificateCRD : CRD des certificats, attendue avant la CA de l'émetteur autosigné.
	certificateCRD = "certificates.cert-manager.io"
	// selfSignedRootIssuer et selfSignedCA : racine autosignée et CA (Secret dans cert-manager) de devzone-selfsigned.
	selfSignedRootIssuer = "devzone-selfsigned-root"
	selfSignedCA         = SelfSignedCASecret
)

// Phases du socle, rapportées dans chaque message de vie.
const (
	PhaseIdle       = ""
	PhaseInstalling = "installing"
	PhaseApplying   = "applying"
	PhaseDone       = "done"
	PhaseFailed     = "failed"
)

// ErrBusy : une installation est déjà en cours.
var ErrBusy = errors.New("bootstrap already running")

// ErrDomainLocked : les services en place ont un autre domaine.
var ErrDomainLocked = errors.New("the installed services have another domain")

// Cluster est ce dont l'installation a besoin, sous le compte devzone-installer.
type Cluster interface {
	// EnsureNamespace crée le namespace s'il manque.
	EnsureNamespace(ctx context.Context, name string) error
	// Apply applique l'objet côté serveur (gestionnaire FieldManager).
	Apply(ctx context.Context, obj *unstructured.Unstructured) error
	// CRDEstablished indique si la CRD nommée est établie.
	CRDEstablished(ctx context.Context, name string) (bool, error)
	// GetSecret lit un Secret ; found est faux s'il est absent.
	GetSecret(ctx context.Context, namespace, name string) (data map[string]string, found bool, err error)
	// CreateSecret crée un Secret ; il n'en remplace jamais un existant.
	CreateSecret(ctx context.Context, obj *unstructured.Unstructured) error
	// DeleteSecret supprime un Secret ; absent, ce n'est pas une erreur.
	DeleteSecret(ctx context.Context, namespace, name string) error
	// DeleteNamespace demande la suppression du namespace et de tout son contenu ; gone est vrai une fois qu'il a disparu.
	DeleteNamespace(ctx context.Context, name string) (gone bool, err error)
	// HibernateDatabase arrête une base CloudNativePG (volumes gardés) ou la relance ; absente ou déjà réglée, sans effet.
	HibernateDatabase(ctx context.Context, namespace, name string, on bool) error
	// ApplicationSource lit la source d'une Application ; found est faux si elle est absente ou en suppression.
	ApplicationSource(ctx context.Context, name string) (source map[string]any, found bool, err error)
	// ApplicationsIn nomme les Applications qui déploient dans le namespace, celles en suppression comprises.
	ApplicationsIn(ctx context.Context, namespace string) ([]string, error)
	// DeleteApplication supprime l'Application Argo CD nommée ; absente, ce n'est pas une erreur.
	DeleteApplication(ctx context.Context, name string) error
	// ApplicationAsleep indique si l'Application est en veille ; found est faux si elle est absente ou en suppression.
	ApplicationAsleep(ctx context.Context, name string) (asleep, found bool, err error)
	// WakesOnVisit indique si une visite réveille cette Application en veille.
	WakesOnVisit(ctx context.Context, name string) (bool, error)
	// EnsureSyncOption ajoute une option de synchronisation à l'Application si elle manque.
	EnsureSyncOption(ctx context.Context, name, option string) error
	// ScaleStatefulSet règle le nombre de répliques ; sans effet si la charge est absente ou déjà réglée.
	ScaleStatefulSet(ctx context.Context, namespace, name string, replicas int64) error
	// DeleteMiddleware supprime un Middleware Traefik ; absent, ce n'est pas une erreur.
	DeleteMiddleware(ctx context.Context, namespace, name string) error
	// ServiceIP renvoie l'adresse ClusterIP d'un Service ; vide s'il est absent ou sans adresse.
	ServiceIP(ctx context.Context, namespace, name string) (string, error)
	// DeleteIngressRoute supprime une IngressRoute Traefik ; absente, ce n'est pas une erreur.
	DeleteIngressRoute(ctx context.Context, namespace, name string) error
	// IngressMiddlewares renvoie les middlewares Traefik d'un Ingress ; vide s'il est absent ou n'en a pas.
	IngressMiddlewares(ctx context.Context, namespace, name string) (string, error)
	// Volumes liste les volumes demandés dans le namespace, celui des copies compris.
	Volumes(ctx context.Context, namespace string) ([]Volume, error)
	// JobState lit l'état d'un Job ; found est faux s'il est absent, message dit pourquoi il a échoué.
	JobState(ctx context.Context, namespace, name string) (state JobState, found bool, err error)
	// Database lit une base CloudNativePG : son image, et si elle tourne avec elle ; absente, ce n'est pas une erreur.
	Database(ctx context.Context, namespace, name string) (image string, ready bool, err error)
	// WorkloadImages liste les images des conteneurs d'un StatefulSet.
	WorkloadImages(ctx context.Context, namespace, name string) ([]string, error)
	// WorkloadReady indique si un StatefulSet tourne dans sa dernière version.
	WorkloadReady(ctx context.Context, namespace, name string) (bool, error)
	// ApplicationReady indique si Argo CD a déployé la source actuelle de l'Application, et qu'elle est saine.
	ApplicationReady(ctx context.Context, name string) (bool, error)
	// GetConfigMap lit une ConfigMap ; found est faux si elle est absente.
	GetConfigMap(ctx context.Context, namespace, name string) (data map[string]string, found bool, err error)
	// HelmReleasePresent indique si le namespace porte une release Helm déployée de ce chart (vide : de n'importe lequel).
	HelmReleasePresent(ctx context.Context, namespace, chart string) (bool, error)
}

// Installer installe le socle, une fois à la fois, et garde la phase courante pour les messages de vie.
type Installer struct {
	cluster Cluster
	sleep   func(time.Duration)
	now     func() time.Time
	// zitadel : appels à l'API de Zitadel dans le cluster (modules devzone-org-operator, gitlab) ; remplacé dans les tests.
	zitadel zitadelAPI
	// nexus : appels à l'API de Nexus dans le cluster ; remplacé dans les tests.
	nexus nexusAPI
	// closeForward : ferme la redirection de port vers Zitadel (devzonectl), nil dans le cluster.
	closeForward func()
	// overrides : valeurs d'un module calculées par sa préparation (lectures du cluster), pour une installation.
	overrides map[string]func(Request) map[string]any
	// registry : registre de l'organisation choisi par le propriétaire du cluster (paquet hors ligne) ; vide,
	// sources publiques. Recopié dans chaque demande, jamais lu dans une instruction.
	registry string

	// upkeep : passage de KeepServices, qui remet des réglages en place sans rien installer de neuf.
	upkeep bool
	// emptied : services dont les volumes sont vidés, avant la suppression de leur namespace (KeepServices seul).
	emptied map[string]bool
	// newVersion : cet Installer applique la mise à jour demandée d'un service.
	newVersion bool
	// tried : versions essayées publiées en ligne ; sans révision, celles de cet agent.
	tried Tried
	// work : une seule opération à la fois sur les services (installation, retrait, veille, entretien).
	work sync.Mutex
	// wake réveille KeepServices après une demande d'effacement.
	wake chan struct{}
	// visited réveille KeepStandby quand une visite relance un service.
	visited chan struct{}

	mu sync.Mutex
	// cancelUpkeep interrompt le passage d'entretien en cours : une demande de l'administrateur passe avant.
	cancelUpkeep context.CancelFunc
	// notices : services que l'entretien ne peut pas remettre en état, et pourquoi. erasing : effacements en cours.
	notices map[string]string
	erasing []string
	// updates : mises à jour de service, en cours ou passées, par module.
	updates map[string]serviceUpdate
	// settings : réglages des services ; usages : mesures par namespace ; activities : dernière activité par module.
	settings   map[string]ServiceSettings
	usages     map[string]Usage
	activities map[string]activity
	// policy : gestion automatique de la mémoire, lue dans le cluster (policyRead) ; memoryUsed et memoryTotal : mémoire
	// du cluster ; economized : services passés en mode économe pendant leur
	// veille en cours, pour ne pas recommencer à chaque mesure.
	policy                  MemoryPolicy
	policyRead              bool
	memoryUsed, memoryTotal int64
	economized              map[string]bool
	cache                   cacheState
	// savedActivity : ce que le cluster garde des activités ; KeepStandby seul y touche.
	savedActivity map[string]string
	// domain : domaine en place, pour les messages de vie.
	domain string
	// doors : services dont les visites arrivent à l'agent ; waking : réveils demandés par une visite.
	// held : services qu'un administrateur a mis en veille, que les visites ne réveillent pas.
	doors, waking, held map[string]bool
	// zitadelService : Service de Zitadel (adopté ou, vide, celui de devzone).
	zitadelService string

	phase   string
	failure string
	// runs compte les installations lancées par Start.
	runs    int
	modules []string
	// warnings : modules installés sans tout ce qui était prévu (connexion unique), et pourquoi.
	warnings map[string]string
	// external : modules demandés mais déjà installés hors devzone (release Helm), laissés tels quels.
	external []string
}

// NewInstaller retourne un Installer qui agit sur cluster.
func NewInstaller(cluster Cluster) *Installer {
	in := &Installer{cluster: cluster, sleep: time.Sleep, now: time.Now, wake: make(chan struct{}, 1), visited: make(chan struct{}, 1)}
	in.zitadel = newZitadelHTTPVia(func(context.Context) (string, error) {
		in.mu.Lock()
		defer in.mu.Unlock()
		return zitadelServiceURL(in.zitadelService), nil
	}, func() {})
	in.nexus = newNexusHTTP(func(context.Context) (string, error) {
		return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", nexusService, nexusNamespace, nexusPort), nil
	}, func() {})
	return in
}

// setZitadelService choisit le Service de Zitadel appelé depuis le cluster ; vide, celui de devzone.
func (in *Installer) setZitadelService(service string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.zitadelService = service
}

// SetRegistry fait installer Argo CD et les modules depuis le registre de l'organisation (paquet hors ligne).
func (in *Installer) SetRegistry(registry string) error {
	if registry != "" {
		if err := ValidateRegistry(registry); err != nil {
			return err
		}
	}
	in.registry = registry
	return nil
}

// Registry renvoie le registre de l'organisation, vide sans paquet hors ligne.
func (in *Installer) Registry() string { return in.registry }

// Start lance l'installation en arrière-plan ; ErrBusy si une installation est en cours.
func (in *Installer) Start(ctx context.Context, req Request) error {
	// Un service dont les données s'effacent ne peut pas être réinstallé avant la fin : il serait effacé avec elles.
	pending, err := in.pendingErasures(ctx)
	if err != nil {
		return err
	}
	for _, m := range req.Modules {
		if _, erasing := pending[m.Name]; erasing {
			return ErrBusy
		}
	}
	if updating, err := in.updating(ctx); err != nil || updating {
		return errors.Join(err, busyIf(updating))
	}
	// Pourquoi refuser : tous les services changeraient d'adresse, et leur connexion ne marcherait plus.
	if domain, err := in.installedDomain(ctx); err != nil {
		return err
	} else if domain != "" && req.Domain != "" && req.Domain != domain {
		return ErrDomainLocked
	}
	in.mu.Lock()
	if in.phase == PhaseInstalling || in.phase == PhaseApplying {
		in.mu.Unlock()
		return ErrBusy
	}
	in.phase, in.failure = PhaseInstalling, ""
	in.modules = names(req.Modules)
	in.external, in.warnings = nil, nil
	in.runs++
	run := in.runs
	in.mu.Unlock()
	// Pourquoi WithoutCancel : une coupure du lien ne doit pas laisser Argo CD à moitié installé.
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runTimeout)
	go func() {
		defer cancel()
		release := in.exclusive()
		err := in.Run(runCtx, req)
		in.finish(err)
		release()
		if err == nil {
			in.retryWarned(context.WithoutCancel(ctx), req, run)
		}
	}()
	return nil
}

// finish enregistre l'issue d'une installation.
func (in *Installer) finish(err error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if err != nil {
		in.phase, in.failure = PhaseFailed, err.Error()
		return
	}
	in.phase, in.failure = PhaseDone, ""
}

// retryDelays : attentes entre deux reprises d'un module installé avec un avertissement (Zitadel en panne).
var retryDelays = []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour}

// retryWarned reprend seulement les modules avertis de l'installation run, jusqu'à ce qu'ils soient complets.
// S'arrête dès qu'une autre installation commence : elle seule compte alors.
func (in *Installer) retryWarned(ctx context.Context, req Request, run int) {
	req.Registry = in.registry
	for _, delay := range retryDelays {
		if len(in.Warnings()) == 0 {
			return
		}
		in.sleep(delay)
		in.mu.Lock()
		if in.runs != run || in.phase != PhaseDone {
			in.mu.Unlock()
			return
		}
		in.phase = PhaseApplying
		in.mu.Unlock()
		release := in.exclusive()
		in.finish(in.reinstallWarned(ctx, req))
		release()
		if phase, _, _ := in.State(); phase != PhaseDone {
			return
		}
	}
}

func (in *Installer) reinstallWarned(ctx context.Context, req Request) error {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	req, err := in.resolveAdoption(ctx, req)
	if err != nil {
		return err
	}
	settings, err := in.loadSettings(ctx)
	if err != nil {
		return fmt.Errorf("service settings: %w", err)
	}
	// Sans lui, GitLab repris après un avertissement perdait son mode économe.
	req.economy = settings["gitlab"].Economy
	warned := in.Warnings()
	for _, m := range req.Modules {
		if _, ok := warned[m.Name]; !ok {
			continue
		}
		if err := in.installModule(ctx, m, req); err != nil {
			return err
		}
	}
	if _, ok := warned[argocdAccess]; ok {
		in.openArgoCD(ctx, req)
	}
	return nil
}

// ApplicationName : nom de l'Application Argo CD d'un module.
func ApplicationName(m Module) string {
	return "devzone-" + m.Name
}

// Run installe Argo CD puis les Applications des modules ; appelée par Start, exposée pour les tests.
// Ordre : namespace, CRD, attente de leur établissement, reste d'Argo CD, classes de priorité, puis par module
// (ordre du catalogue) : namespace et valeurs par défaut, préparation (secrets générés, base) et Application ;
// l'émetteur autosigné suit cert-manager ; avec Kyverno, les politiques de priorité suivent les modules. L'adresse
// d'Argo CD vient en dernier : elle a besoin de Traefik, de cert-manager et de Zitadel.
func (in *Installer) Run(ctx context.Context, req Request) error {
	req.Registry = in.registry
	if req.Registry != "" {
		for _, m := range req.Modules {
			if m.Path != "" {
				if _, _, _, ok := m.ReleaseChart(); !ok {
					return fmt.Errorf("module %s: git source, not available from the registry yet", m.Name)
				}
				continue
			}
			if _, err := MirrorValues(m, req.Registry); err != nil {
				return err
			}
		}
	}
	if err := in.InstallArgoCD(ctx); err != nil {
		return err
	}
	req, err := in.resolveAdoption(ctx, req)
	if err != nil {
		return err
	}
	settings, err := in.loadSettings(ctx)
	if err != nil {
		return fmt.Errorf("service settings: %w", err)
	}
	req.economy = settings["gitlab"].Economy
	in.setZitadelService(req.ZitadelService)
	in.setPhase(PhaseApplying)
	in.overrides = map[string]func(Request) map[string]any{}
	if err := in.saveServices(ctx, req); err != nil {
		return err
	}
	for _, m := range req.Modules {
		if err := in.installModule(ctx, m, req); err != nil {
			return err
		}
	}
	if err := in.applyPriorityPolicies(ctx, req); err != nil {
		return err
	}
	in.openArgoCD(ctx, req)
	return nil
}

// InstallArgoCD installe Argo CD (namespace, CRD attendues, reste du manifeste) et les classes de priorité.
// Idempotent : appelée à l'installation de l'agent (devzonectl) puis à chaque bootstrap.
func (in *Installer) InstallArgoCD(ctx context.Context) error {
	objs, err := decode(argocdManifest)
	if err != nil {
		return fmt.Errorf("argo cd manifest: %w", err)
	}
	dropAccessKeys(objs)
	if in.registry != "" {
		for _, o := range objs {
			mirrorPodImages(o.Object, in.registry)
		}
		objs = append(objs, chartRepositorySecret(in.registry))
		if err := in.trustRegistryCA(ctx, objs); err != nil {
			return err
		}
	}
	if err := in.cluster.EnsureNamespace(ctx, ArgoNamespace); err != nil {
		return fmt.Errorf("namespace %s: %w", ArgoNamespace, err)
	}
	var crds []string
	for _, o := range objs {
		if o.GetKind() == "CustomResourceDefinition" {
			if err := in.cluster.Apply(ctx, o); err != nil {
				return fmt.Errorf("apply %s: %w", o.GetName(), err)
			}
			crds = append(crds, o.GetName())
		}
	}
	if err := in.waitCRDs(ctx, crds, crdWait); err != nil {
		return err
	}
	for _, o := range objs {
		if o.GetKind() == "CustomResourceDefinition" {
			continue
		}
		if err := in.cluster.Apply(ctx, o); err != nil {
			return fmt.Errorf("apply %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	return in.applyPriorityClasses(ctx)
}

// installModule installe un module : laissé tel quel s'il est déjà installé hors devzone, sinon namespace et
// valeurs par défaut, préparation et Application ; l'émetteur autosigné suit cert-manager.
func (in *Installer) installModule(ctx context.Context, m Module, req Request) error {
	if m.Name == "sso" && req.ssoAdopted() {
		in.addExternal(m.Name)
		return nil
	}
	// Pourquoi : sur le cluster qui héberge la console, traefik, cert-manager, cloudnative-pg et zitadel sont
	// déjà installés par Helm ; une Application Argo CD dans le même namespace se battrait avec eux.
	external, err := in.cluster.HelmReleasePresent(ctx, m.Namespace, m.helmChart())
	if err != nil {
		return fmt.Errorf("detect %s: %w", m.Name, err)
	}
	if !external {
		// Une installation ne change pas la version d'un service en place : c'est une décision à part (Update).
		if keep, err := in.keepsVersion(ctx, m); err != nil || keep {
			return err
		}
	}
	if external {
		in.addExternal(m.Name)
		if m.Name == "cert-manager" && req.Issuer == IssuerSelfSigned {
			if err := in.applySelfSignedIssuer(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	if err := in.prepareNamespace(ctx, m); err != nil {
		return err
	}
	if m.prepare != nil {
		in.clearWarning(m.Name)
		err := m.prepare(ctx, in, req)
		if errors.Is(err, errKeepInstalled) {
			in.warn(m.Name, err.Error())
			return nil
		}
		if err != nil {
			return fmt.Errorf("prepare %s: %w", m.Name, err)
		}
	}
	if f, ok := in.overrides[m.Name]; ok {
		m.values = f
	}
	if err := in.cluster.Apply(ctx, Application(m, req)); err != nil {
		return fmt.Errorf("application %s: %w", m.Name, err)
	}
	if m.Name == "cert-manager" && req.Issuer == IssuerSelfSigned {
		if err := in.applySelfSignedIssuer(ctx); err != nil {
			return err
		}
	}
	return nil
}

// applySelfSignedIssuer attend les CRD de cert-manager puis applique une autorité autosignée : racine
// (selfSigned), certificat de CA devzone-ca (10 ans) et émetteur devzone-selfsigned qui signe avec elle.
// Les certificats des modules partagent ainsi une CA stable, que GitLab peut tenir pour sûre (Zitadel).
func (in *Installer) applySelfSignedIssuer(ctx context.Context) error {
	if err := in.waitCRDs(ctx, []string{clusterIssuerCRD, certificateCRD}, dependencyWait); err != nil {
		return err
	}
	issuer := func(name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "cert-manager.io/v1", "kind": "ClusterIssuer",
			"metadata": map[string]any{"name": name}, "spec": spec,
		}}
	}
	objs := []*unstructured.Unstructured{
		issuer(selfSignedRootIssuer, map[string]any{"selfSigned": map[string]any{}}),
		{Object: map[string]any{
			"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
			"metadata": map[string]any{"name": selfSignedCA, "namespace": "cert-manager"},
			"spec": map[string]any{
				"isCA": true, "commonName": "devzone CA", "secretName": selfSignedCA, "duration": "87600h",
				"privateKey": map[string]any{"algorithm": "ECDSA", "size": int64(256)},
				"issuerRef":  map[string]any{"name": selfSignedRootIssuer, "kind": "ClusterIssuer", "group": "cert-manager.io"},
			},
		}},
		issuer(SelfSignedIssuer, map[string]any{"ca": map[string]any{"secretName": selfSignedCA}}),
	}
	for _, o := range objs {
		if err := in.applyCR(ctx, o); err != nil {
			return fmt.Errorf("cluster issuer %s %s: %w", o.GetKind(), o.GetName(), err)
		}
	}
	return nil
}

// addExternal retient un module laissé tel quel car installé hors devzone.
func (in *Installer) addExternal(name string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.external = append(in.external, name)
}

// findExternal relit les modules installés hors devzone. Pourquoi : l'agent les oublie en redémarrant, et la console
// annonçait alors Traefik comme à installer, avec sa mémoire, sur un cluster qui l'a déjà.
func (in *Installer) findExternal(ctx context.Context) error {
	in.mu.Lock()
	run := in.runs
	in.mu.Unlock()
	adopted, err := in.resolveAdoption(ctx, Request{})
	if err != nil {
		return err
	}
	var found []string
	for _, m := range catalog {
		external := adopted.ssoAdopted()
		if m.Name != "sso" {
			if external, err = in.cluster.HelmReleasePresent(ctx, m.Namespace, m.helmChart()); err != nil {
				return fmt.Errorf("detect %s: %w", m.Name, err)
			}
		}
		if external {
			found = append(found, m.Name)
		}
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	// Une installation commencée entre-temps tient sa propre liste.
	if in.runs == run && in.phase != PhaseInstalling && in.phase != PhaseApplying {
		in.external = found
	}
	return nil
}

// External renvoie les modules demandés mais déjà installés hors devzone, laissés tels quels.
func (in *Installer) External() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]string(nil), in.external...)
}

// State renvoie la phase, l'erreur éventuelle et les modules demandés.
func (in *Installer) State() (phase, failure string, modules []string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.phase, in.failure, append([]string(nil), in.modules...)
}

func (in *Installer) setPhase(p string) {
	in.mu.Lock()
	in.phase = p
	in.mu.Unlock()
}

func (in *Installer) waitCRDs(ctx context.Context, crds []string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for _, name := range crds {
		for {
			ok, err := in.cluster.CRDEstablished(ctx, name)
			if err == nil && ok {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("crd %s not established", name)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			in.sleep(time.Second)
		}
	}
	return nil
}

// Application construit l'Application Argo CD d'un module : chart épinglé, synchronisation automatique avec
// reprises (un chart lancé avant sa base se rétablit). Les valeurs fixes et celles de la demande sont fusionnées.
func Application(m Module, req Request) *unstructured.Unstructured {
	source := map[string]any{
		"repoURL":        m.RepoURL,
		"chart":          m.Chart,
		"targetRevision": m.Version,
	}
	// Paquet hors ligne : chart OCI du registre de l'organisation (secret chartRepositorySecret).
	if req.Registry != "" {
		source["repoURL"] = ChartRepository(req.Registry)
	}
	// Module publié en manifestes kustomize dans un dépôt git (pas de chart) : chemin et réglages kustomize.
	if m.Path != "" {
		source = map[string]any{"repoURL": m.RepoURL, "path": m.Path, "targetRevision": m.Version}
		if m.kustomize != nil {
			source["kustomize"] = m.kustomize(req)
		}
	}
	// Module publié par Path mais installé depuis le registre : son chart de release, poussé par le paquet.
	if name, version, _, ok := m.ReleaseChart(); ok && req.Registry != "" {
		source = map[string]any{"repoURL": ChartRepository(req.Registry), "chart": name, "targetRevision": version}
	}
	values := ModuleValues(m, req)
	if _, _, _, ok := m.ReleaseChart(); ok && req.Registry != "" {
		values = MergeValues(values, m.ReleaseValues(req))
	}
	if req.Registry != "" && m.Path == "" {
		// Pourquoi : Run a déjà vérifié que mirror.yaml couvre ce module à cette version.
		if mirror, err := MirrorValues(m, req.Registry); err == nil {
			values = MergeValues(values, mirror)
		}
	}
	if len(values) > 0 {
		source["helm"] = map[string]any{"valuesObject": values}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":       ApplicationName(m),
			"namespace":  ArgoNamespace,
			"labels":     map[string]any{ModuleLabel: m.Name},
			"finalizers": []any{"resources-finalizer.argocd.argoproj.io"},
		},
		"spec": map[string]any{
			"project": "default",
			"source":  source,
			"destination": map[string]any{
				"server":    "https://kubernetes.default.svc",
				"namespace": m.Namespace,
			},
			"syncPolicy": map[string]any{
				"automated":   map[string]any{"prune": true, "selfHeal": true},
				"syncOptions": []any{"CreateNamespace=true", "ServerSideApply=true", respectIgnored},
				"retry": map[string]any{
					"limit":   int64(10),
					"backoff": map[string]any{"duration": "30s", "factor": int64(2), "maxDuration": "5m"},
				},
			},
		},
	}}
}

// decode lit un flux YAML multi-documents en objets ; les documents vides sont ignorés.
func decode(data []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []*unstructured.Unstructured
	for {
		obj := map[string]any{}
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		if len(obj) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: obj})
	}
}

func names(modules []Module) []string {
	out := make([]string, 0, len(modules))
	for _, m := range modules {
		out = append(out, m.Name)
	}
	return out
}

// ModuleValues fusionne les valeurs fixes du module et celles de la demande (valeurs Helm de son Application).
func ModuleValues(m Module, req Request) map[string]any {
	values := map[string]any{}
	for k, v := range m.Values {
		values[k] = v
	}
	if m.values != nil {
		for k, v := range m.values(req) {
			values[k] = v
		}
	}
	return values
}

// ArgoCDManifest renvoie le manifeste d'Argo CD embarqué (rendu du chart épinglé).
func ArgoCDManifest() []byte { return argocdManifest }

// Operands renvoie les images que le module lance lui-même, hors de son chart (bases CloudNativePG).
func (m Module) Operands() []string { return m.operands }

// mirrorPodImages réécrit vers registry les images des conteneurs d'un objet (Deployment, StatefulSet…).
func mirrorPodImages(obj map[string]any, registry string) {
	spec, ok, _ := unstructured.NestedMap(obj, "spec", "template", "spec")
	if !ok {
		return
	}
	for _, key := range []string{"initContainers", "containers"} {
		list, _ := spec[key].([]any)
		for _, c := range list {
			if ctr, ok := c.(map[string]any); ok {
				if img, ok := ctr["image"].(string); ok && img != "" {
					ctr["image"] = MirrorImage(registry, img)
				}
			}
		}
	}
	_ = unstructured.SetNestedMap(obj, spec, "spec", "template", "spec")
}

// Registre démarré dans le cluster (devzonectl registry start) : Secret de sa CA et de son certificat.
const (
	RegistryNamespace = "devzone-registry"
	RegistryTLSSecret = "zot-tls"
)

// trustRegistryCA fait reconnaître à Argo CD (argocd-tls-certs-cm, clé = hôte) la CA du registre démarré dans le
// cluster, quand le registre de l'installation est le sien : son certificat couvre l'hôte. Sans ce registre,
// rien ne change (registre de l'organisation, déjà reconnu).
func (in *Installer) trustRegistryCA(ctx context.Context, objs []*unstructured.Unstructured) error {
	data, found, err := in.cluster.GetSecret(ctx, RegistryNamespace, RegistryTLSSecret)
	if err != nil || !found {
		return err
	}
	host := registryHost(in.registry)
	if !certCovers(data["tls.crt"], host) || data["ca.crt"] == "" {
		return nil
	}
	for _, o := range objs {
		if o.GetKind() == "ConfigMap" && o.GetName() == "argocd-tls-certs-cm" {
			return unstructured.SetNestedField(o.Object, data["ca.crt"], "data", host)
		}
	}
	return errors.New("argo cd manifest: no argocd-tls-certs-cm")
}

// registryHost : hôte du registre, sans port ni chemin.
func registryHost(registry string) string {
	host, _, _ := strings.Cut(registry, "/")
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// certCovers : le certificat PEM est valable pour host.
func certCovers(certPEM, host string) bool {
	b, _ := pem.Decode([]byte(certPEM))
	if b == nil {
		return false
	}
	c, err := x509.ParseCertificate(b.Bytes)
	return err == nil && c.VerifyHostname(host) == nil
}

// chartRepositorySecret déclare à Argo CD le dépôt OCI des charts du paquet (lecture anonyme du registre).
func chartRepositorySecret(registry string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "devzone-registry-charts",
			"namespace": ArgoNamespace,
			"labels":    map[string]any{"argocd.argoproj.io/secret-type": "repository"},
		},
		"stringData": map[string]any{
			"type":      "helm",
			"name":      "devzone-registry-charts",
			"url":       ChartRepository(registry),
			"enableOCI": "true",
		},
	}}
}
