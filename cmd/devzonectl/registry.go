package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bundle"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/registry"
)

// openBundle déballe une archive du paquet dans un dossier voisin (supprimé par cleanup) ou prend le dossier tel
// quel, et lit son bundle.json ; les empreintes sont vérifiées par bundle.Verify (une fois : coûteux).
func openBundle(src string) (dir string, m bundle.Manifest, cleanup func(), err error) {
	cleanup = func() {}
	info, err := os.Stat(src)
	if err != nil {
		return "", m, cleanup, err
	}
	dir = src
	if !info.IsDir() {
		abs, err := filepath.Abs(src)
		if err != nil {
			return "", m, cleanup, err
		}
		work, err := os.MkdirTemp(filepath.Dir(abs), ".devzone-bundle-")
		if err != nil {
			return "", m, cleanup, err
		}
		cleanup = func() { os.RemoveAll(work) }
		if err := bundle.Extract(abs, work); err != nil {
			cleanup()
			return "", m, func() {}, err
		}
		dir = work
	}
	raw, err := os.ReadFile(filepath.Join(dir, bundle.ManifestFile))
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	if err != nil {
		cleanup()
		return "", m, func() {}, fmt.Errorf("%w: %v", bundle.ErrInvalidBundle, err)
	}
	return dir, m, cleanup, nil
}

// runBundleExportImage écrit une image du paquet en archive « docker save », à charger sur un nœud hors ligne.
func runBundleExportImage(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("bundle export-image", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	src := fs.String("bundle", "", "")
	image := fs.String("image", "", "")
	platform := fs.String("platform", "linux/amd64", "")
	output := fs.String("output", "", "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 || *src == "" || *image == "" || *output == "" {
		return fmt.Errorf("bundle export-image: --bundle, --image and --output are required\n%s", usage)
	}
	p, err := v1.ParsePlatform(*platform)
	if err != nil || p.OS == "" || p.Architecture == "" {
		return fmt.Errorf("platform %q: want os/arch", *platform)
	}
	dir, _, cleanup, err := openBundle(*src)
	if err != nil {
		return err
	}
	defer cleanup()
	if _, err := bundle.Verify(dir); err != nil {
		return err
	}
	if err := bundle.ExportImage(dir, *image, *p, *output); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "✔ %s (%s) written to %s\n", *image, p.String(), *output)
	return err
}

// registryCluster ouvre le cluster du kubeconfig avec les droits de l'utilisateur ; remplacée dans les tests.
var registryCluster = func(kubeconfig, kubeContext string) (kubernetes.Interface, *rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules,
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	return cs, cfg, err
}

// startRegistry et forwardRegistry : démarrage du registre et redirection vers lui ; remplacées dans les tests.
var (
	startRegistry   = registry.Start
	forwardRegistry = func(ctx context.Context, cfg *rest.Config, port int) (string, func(), error) {
		return bootstrap.ForwardService(ctx, cfg, registry.Namespace, registry.Name, port)
	}
)

// runRegistryStart démarre le registre zot dans le cluster, y pousse le paquet et indique la suite.
func runRegistryStart(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("registry start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	src := fs.String("bundle", "", "")
	kubeCtx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	node := fs.String("node", "", "")
	settings := registry.Defaults
	fs.IntVar(&settings.Port, "port", settings.Port, "")
	fs.StringVar(&settings.Size, "size", settings.Size, "")
	caOutput := fs.String("ca-output", "devzone-registry-ca.crt", "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 || *src == "" {
		return fmt.Errorf("registry start: --bundle is required\n%s", usage)
	}
	if err := settings.Check(); err != nil {
		return err
	}
	dir, m, cleanup, err := openBundle(*src)
	if err != nil {
		return err
	}
	defer cleanup()
	if !slices.Contains(m.Images, bootstrap.Canonical(registry.Image())) {
		return fmt.Errorf("%w: %s (bundle built by another devzonectl version?)", bundle.ErrImageNotInBundle, registry.Image())
	}
	cs, cfg, err := registryCluster(*kubeconfig, *kubeCtx)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	res, err := startRegistry(ctx, cs, registry.Options{Node: *node, Settings: settings}, out)
	if err != nil {
		if errors.Is(err, registry.ErrImageMissing) {
			return fmt.Errorf("%w\n(the bundle given here is %s)", err, *src)
		}
		return err
	}
	if err := os.WriteFile(*caOutput, res.CA, 0o644); err != nil {
		return fmt.Errorf("registry CA: %w", err)
	}
	fmt.Fprintf(out, "✔ registry running on node %s at %s, CA written to %s\n", res.Node, res.Address, *caOutput)
	local, stop, err := forwardRegistry(ctx, cfg, res.Port)
	if err != nil {
		return fmt.Errorf("forward to the registry: %w", err)
	}
	defer stop()
	pusher, err := newPusher(res.CA, false)
	if err != nil {
		return err
	}
	// Pourquoi l'adresse locale : les chemins des copies ne dépendent pas de l'hôte, seulement de leur nom complet.
	pushed, err := bundle.Push(ctx, dir, local, pusher, out)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "✔ %d images and %d charts in %s\n\n%s\n\nThen install from it:\n"+
		"  devzonectl console install --domain <domain> --registry %s\n"+
		"  (Argo CD trusts the registry CA by itself; the agent: devzonectl agent install … --registry %s)\n",
		len(pushed.Images), len(pushed.Charts), res.Address, registry.TrustInstructions(res, *caOutput), res.Address, res.Address)
	return err
}
