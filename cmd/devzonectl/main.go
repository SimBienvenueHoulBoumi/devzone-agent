// devzonectl (autonome) installe l'agent devzone dans un cluster depuis n'importe quel poste qui a son
// kubeconfig : c'est la commande que la console affiche à l'onboarding. Il ne porte que les commandes
// « agent » ; l'outil complet de la plateforme reste dans infra-ansible.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/install"
)

// version est réglée à la compilation (-X main.version=<tag>) ; c'est aussi la version d'agent installée par défaut.
var version = "dev"

const usage = `usage:
  devzonectl agent install --platform <url> --token <token|-> [--context <ctx>] [--kubeconfig <file>]
                           [--version <vX.Y.Z>] [--ca-file <pem>] [--allow-bootstrap] [--wait <duration>]
  devzonectl agent allow-bootstrap|revoke-bootstrap [--context <ctx>] [--kubeconfig <file>]
  devzonectl version`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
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

func run(ctx context.Context, args []string, stdin io.Reader, out io.Writer, open clusterFactory) error {
	if len(args) == 1 && args[0] == "version" {
		_, err := fmt.Fprintln(out, version)
		return err
	}
	if len(args) < 2 || args[0] != "agent" {
		return errors.New(usage)
	}
	switch args[1] {
	case "install":
		return runInstall(ctx, args[2:], stdin, out, open)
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
	allow := fs.Bool("allow-bootstrap", false, "")
	wait := fs.Duration("wait", 2*time.Minute, "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent install: unexpected argument\n%s", usage)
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
	var ca []byte
	if *caFile != "" {
		if ca, err = os.ReadFile(*caFile); err != nil {
			return fmt.Errorf("local certificate authority: %w", err)
		}
	}
	cluster, name, err := open(*kubeconfig, *kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	return install.Run(ctx, install.Options{
		Context: name, Platform: *platform, Version: *agentVersion, Token: tok, CA: ca,
		AllowBootstrap: *allow, Wait: *wait,
	}, cluster, out)
}

func runOptIn(ctx context.Context, command string, args []string, out io.Writer, open clusterFactory) error {
	fs := flag.NewFlagSet("agent "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	kubeCtx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent %s: unexpected argument\n%s", command, usage)
	}
	cluster, name, err := open(*kubeconfig, *kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	if command == "allow-bootstrap" {
		return install.Allow(ctx, name, cluster, out)
	}
	return install.Revoke(ctx, name, cluster, out)
}
