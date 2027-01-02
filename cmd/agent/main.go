// Command agent is the devzone agent: installed in the customer's cluster, it
// registers with the platform then maintains an outgoing link.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/config"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/inventory"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/link"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/online"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/pagecache"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/platform"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/register"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/repair"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/selfupdate"
)

// version is set at build time (ko: -X main.version=<tag>).
var version = "dev"

const (
	retryInitial = time.Second
	retryMax     = 60 * time.Second
	// Déploiement et conteneur de l'agent, tels que deploy/devzone-agent.yaml les nomme.
	agentDeployment = "devzone-agent"
	agentContainer  = "agent"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == bootstrap.FreeCacheCommand {
		os.Exit(freeCache())
	}
	os.Exit(runMain())
}

// freeCache frees the cache of the pods of this machine, then ends: the agent starts it in a Job.
func freeCache() int {
	freed, err := pagecache.Free(pagecache.Root, "/proc/swaps")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Printf("%d MiB of cache freed\n", freed>>20)
	return 0
}

// runMain separates process exit from defers (os.Exit ignores defers).
func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(ctx, logger); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("agent stopped", "err", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	httpClient, err := platform.NewHTTPClient(cfg.CAFile)
	if err != nil {
		return err
	}
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("in-cluster configuration: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("Kubernetes client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("dynamic client: %w", err)
	}
	// Socle (#29) : l'installeur agit par impersonation de devzone-installer, qui n'existe qu'avec l'opt-in.
	installerCluster, err := bootstrap.NewKube(restCfg, cfg.PodNamespace)
	if err != nil {
		return fmt.Errorf("bootstrap client: %w", err)
	}
	installer := bootstrap.NewInstaller(installerCluster)
	// Paquet hors ligne : le registre vient du déploiement (devzonectl agent install --registry).
	if err := installer.SetRegistry(cfg.Registry); err != nil {
		return fmt.Errorf("DEVZONE_REGISTRY: %w", err)
	}
	installerDyn, err := dynamic.NewForConfig(bootstrap.InstallerConfig(restCfg, cfg.PodNamespace))
	if err != nil {
		return fmt.Errorf("repair client: %w", err)
	}
	repairer := repair.New(installerDyn, func() bool {
		phase, _, _ := installer.State()
		return phase == bootstrap.PhaseInstalling || phase == bootstrap.PhaseApplying
	})
	base := bootstrap.NewReporter(clientset, dyn, cfg.PodNamespace, installer)
	collector := cluster.NewCollector(clientset)
	inventoryCollector := inventory.NewCollector(clientset).WithLogger(logger)

	reg := &register.Registrar{
		Secrets:      clientset.CoreV1().Secrets(cfg.PodNamespace),
		SecretName:   cfg.SecretName,
		PlatformURL:  cfg.PlatformURL,
		HTTP:         httpClient,
		Collector:    collector,
		AgentVersion: version,
		Logger:       logger,
	}
	identity, err := ensureRegistered(ctx, reg, cfg.RegistrationToken, logger)
	if err != nil {
		return err
	}
	if identity.SigningPublicKey == "" {
		logger.Warn("signing public key missing from Secret: instructions will be refused")
	}

	l, err := link.New(link.Config{
		PlatformURL:        cfg.PlatformURL,
		Token:              identity.AgentToken,
		AgentVersion:       version,
		HTTP:               httpClient,
		Collector:          collector,
		InventoryCollector: inventoryCollector,
		Base:               base,
		Updater:            selfupdate.New(clientset, cfg.PodNamespace, agentDeployment, agentContainer),
		Repairer:           repairer,
		SigningPublicKey:   identity.SigningPublicKey,
		Logger:             logger,
	})
	if err != nil {
		return err
	}
	// Accès aux services : rôles donnés ou retirés dans la console, appliqués même quand la console est coupée.
	go installer.KeepAccess(ctx, base.Allowed, logger)
	// Services : effacements demandés, et réglages remis en place.
	go installer.KeepServices(ctx, base.Allowed, logger)
	// Veille : les services inutiles s'endorment, une visite les réveille.
	go installer.KeepStandby(ctx, base.Allowed, logger)
	door := &http.Server{Addr: fmt.Sprintf(":%d", bootstrap.DoorPort), Handler: installer.Door(ctx, base.Allowed, logger),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		// Sans cette page, la veille fonctionne encore : le réveil se demande dans la console.
		if err := door.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("waiting page not served", "err", err)
		}
	}()
	defer door.Close()
	if cfg.UpdateCheck {
		go online.Keep(ctx, online.URL, installer.SetTried, logger)
	}
	return l.Run(ctx)
}

// ensureRegistered retries registration on transient errors (network,
// unreachable Secret). A refusal (401), a missing token or an invalid signing
// key is permanent.
func ensureRegistered(ctx context.Context, reg *register.Registrar, token string, logger *slog.Logger) (register.Identity, error) {
	delay := retryInitial
	for {
		identity, err := reg.EnsureIdentity(ctx, token)
		if err == nil {
			return identity, nil
		}
		if errors.Is(err, register.ErrRejected) || errors.Is(err, register.ErrNoRegistrationToken) || errors.Is(err, register.ErrInvalidSigningKey) {
			return register.Identity{}, err
		}
		logger.Warn("registration failed, retrying", "delay", delay.String(), "err", err)
		select {
		case <-ctx.Done():
			return register.Identity{}, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, retryMax)
	}
}
