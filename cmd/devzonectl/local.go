package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/install"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/local"
)

// installWait borne l'attente des services pendant devzonectl up (téléchargement des images compris).
const installWait = 30 * time.Minute

// localExec : programmes de la machine, remplacé dans les tests.
var localExec local.Exec = local.System{}

// runLocal : commandes de la plateforme locale (up, stop, delete, password).
func runLocal(ctx context.Context, command string, args []string, in io.Reader, out io.Writer, open clusterFactory) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	p := local.Platform{OS: runtime.GOOS, UID: os.Getuid(), Exec: localExec, In: in, Out: out, Open: local.OpenKube, Poll: 3 * time.Second}
	fs.StringVar(&p.Name, "name", local.DefaultName, "")
	var modules string
	noAccess := false
	p.Domain, p.HTTPPort, p.HTTPSPort = local.DefaultDomain, local.DefaultHTTPPort, local.DefaultHTTPSPort
	if command == "up" {
		fs.StringVar(&modules, "modules", "", "")
		fs.StringVar(&p.Domain, "domain", local.DefaultDomain, "")
		fs.IntVar(&p.MemoryGB, "memory", 0, "")
		fs.BoolVar(&p.NoUpdateCheck, "no-update-check", false, "")
	}
	if command == "up" || command == "delete" {
		fs.BoolVar(&p.Yes, "yes", false, "")
		// Sans noms, certificat ni ports 80/443 : essai à côté d'une autre installation, ou accès géré par l'utilisateur.
		fs.BoolVar(&noAccess, "no-machine-access", false, "")
	}
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument %q\n%s", command, fs.Arg(0), usage)
	}
	for _, m := range strings.Split(modules, ",") {
		if m = strings.TrimSpace(m); m != "" {
			p.Modules = append(p.Modules, m)
		}
	}
	p.MachineAccess = !noAccess
	if install.ValidateVersion(version) == nil {
		p.Release = bootstrap.Release(version)
	}
	// Compte réel de l'utilisateur, pas $HOME : les services en arrière-plan ne connaissent que lui.
	u, err := user.Current()
	if err != nil {
		return err
	}
	p.Home = u.HomeDir
	if p.Self, err = selfPath(); err != nil {
		return err
	}
	p.Machine = local.Machine{OS: p.OS, Exec: localExec}
	p.Install = func(ctx context.Context, kubeconfig, name string, modules []string) error {
		if err := install.ValidateVersion(version); err != nil {
			return fmt.Errorf("this devzonectl is a development build (%s): %w", version, err)
		}
		opts := console.Defaults(p.Domain)
		opts.InternalIngress, opts.Extra, opts.LocalCluster, opts.LocalEnvironment = true, modules, "local", "dev"
		opts.NoUpdateCheck = p.NoUpdateCheck
		if err := installConsole(ctx, kubeconfig, name, "", opts, installWait, out); err != nil {
			return err
		}
		return installFromConsole(ctx, kubeconfig, name, console.Namespace,
			install.Options{Version: version, AllowBootstrap: true, Wait: 5 * time.Minute, NoUpdateCheck: p.NoUpdateCheck}, nil, out, open)
	}
	platform := local.New(p)
	switch command {
	case "up":
		return platform.Up(ctx)
	case "stop":
		return platform.Stop(ctx)
	case "delete":
		return platform.Delete(ctx)
	}
	return platform.Password(ctx)
}

// selfPath : chemin réel du programme, liens résolus.
func selfPath() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// runMachine : partie machine de devzonectl up, lancée par sudo (apply, remove) ou par le gestionnaire de services
// (relay, forward). Absente de l'aide : up et delete l'appellent.
func runMachine(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("machine", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	domain, ca := fs.String("domain", "", ""), fs.String("ca", "", "")
	httpPort, httpsPort := fs.Int("http-port", 0, ""), fs.Int("https-port", 0, "")
	kubeconfig, name := fs.String("kubeconfig", "", ""), fs.String("name", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	m := local.Machine{OS: runtime.GOOS, Exec: localExec}
	switch args[0] {
	case "versions":
		// Fichier devzone-release.json de la release (workflow devzonectl).
		if err := install.ValidateVersion(version); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(bootstrap.Release(version))
	case "relay":
		return local.Relay(ctx, *httpPort, *httpsPort)
	case "forward":
		return local.Forward(ctx, *kubeconfig, *name, *domain, *httpPort, *httpsPort, *ca, out)
	case "remove":
		return m.Remove(ctx)
	case "apply":
		pem, err := os.ReadFile(*ca)
		if err != nil {
			return err
		}
		path, err := selfPath()
		if err != nil {
			return err
		}
		self, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return m.Apply(ctx, local.Access{Domain: *domain, HTTPPort: *httpPort, HTTPSPort: *httpsPort, CA: pem}, self)
	}
	return errors.New(usage)
}
