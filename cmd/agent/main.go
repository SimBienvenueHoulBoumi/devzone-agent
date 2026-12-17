// Command agent est l'agent devzone : installé dans le cluster du client, il
// s'enregistre auprès de la plateforme puis maintient une liaison sortante.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/config"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/link"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/platform"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/register"
)

// version est renseignée à la compilation (ko : -X main.version=<tag>).
var version = "dev"

const (
	retryInitial = time.Second
	retryMax     = 60 * time.Second
)

func main() {
	os.Exit(runMain())
}

// runMain sépare la sortie du processus (os.Exit ignore les defers).
func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(ctx, logger); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("arrêt de l'agent", "err", err)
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
		return fmt.Errorf("configuration in-cluster : %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("client Kubernetes : %w", err)
	}
	collector := cluster.NewCollector(clientset)

	reg := &register.Registrar{
		Secrets:      clientset.CoreV1().Secrets(cfg.PodNamespace),
		SecretName:   cfg.SecretName,
		PlatformURL:  cfg.PlatformURL,
		HTTP:         httpClient,
		Collector:    collector,
		AgentVersion: version,
		Logger:       logger,
	}
	agentToken, err := ensureRegistered(ctx, reg, cfg.RegistrationToken, logger)
	if err != nil {
		return err
	}

	l, err := link.New(link.Config{
		PlatformURL:  cfg.PlatformURL,
		Token:        agentToken,
		AgentVersion: version,
		HTTP:         httpClient,
		Collector:    collector,
		Logger:       logger,
	})
	if err != nil {
		return err
	}
	return l.Run(ctx)
}

// ensureRegistered réessaie l'enregistrement en cas d'erreur transitoire (réseau,
// Secret injoignable). Un refus (401) ou l'absence de jeton est définitif.
func ensureRegistered(ctx context.Context, reg *register.Registrar, token string, logger *slog.Logger) (string, error) {
	delay := retryInitial
	for {
		agentToken, err := reg.Ensure(ctx, token)
		if err == nil {
			return agentToken, nil
		}
		if errors.Is(err, register.ErrRejected) || errors.Is(err, register.ErrNoRegistrationToken) {
			return "", err
		}
		logger.Warn("enregistrement en échec, nouvel essai", "delai", delay.String(), "err", err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, retryMax)
	}
}
