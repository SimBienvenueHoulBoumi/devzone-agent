package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

// kubeletConfig : mêmes protections qu'infra-ansible (images nettoyées, éviction propre avant le manque de mémoire).
var kubeletConfig = []string{
	"kubelet.image-gc-high-threshold=70",
	"kubelet.image-gc-low-threshold=50",
	"kubelet.eviction-hard=memory.available<300Mi,nodefs.available<10%,imagefs.available<15%,nodefs.inodesFree<5%",
}

// nodeWait borne l'attente du cluster après son démarrage.
const nodeWait = 5 * time.Minute

// minikube lance minikube avec un kubeconfig à part : celui de l'utilisateur et son contexte courant ne changent pas.
func (p *Platform) minikube(ctx context.Context, args ...string) error {
	bin, err := p.find("minikube")
	if err != nil {
		return err
	}
	return p.Exec.Run(ctx, []string{"KUBECONFIG=" + p.kubeconfig()}, bin, args...)
}

type status struct{ Host, Kubelet, APIServer string }

// status lit l'état ; un profil absent ou illisible compte comme arrêté.
func (p *Platform) status(ctx context.Context) (status, error) {
	var s status
	bin, err := p.find("minikube")
	if err != nil {
		return s, err
	}
	// Code de sortie non nul dès qu'un composant est arrêté : seule la sortie compte.
	out, _ := p.Exec.Output(ctx, []string{"KUBECONFIG=" + p.kubeconfig()}, bin, "status", "-p", p.Name, "-o", "json")
	_ = json.Unmarshal([]byte(out), &s)
	return s, nil
}

func (p *Platform) startArgs() []string {
	args := []string{"start", "-p", p.Name}
	if p.OS == "darwin" {
		// Réseau interne : pas de permission « Réseau local » à accorder. Certificat de 820 jours : macOS refuse plus de
		// 825 jours, et minikube croirait alors l'API en panne au redémarrage.
		args = append(args, "--driver=qemu", "--network=builtin", "--cert-expiration=19680h")
	} else {
		args = append(args, "--driver=docker")
	}
	args = append(args, "--cni=calico", "--embed-certs", "--container-runtime=docker", "--addons=metrics-server",
		"--cpus="+strconv.Itoa(p.cpus()), "--memory="+strconv.Itoa(p.memoryGB()*1024), "--disk-size="+diskSize,
		"--kubernetes-version="+bootstrap.LocalVersion("kubernetes"))
	for _, c := range kubeletConfig {
		args = append(args, "--extra-config="+c)
	}
	return args
}

// startCluster démarre le cluster s'il est arrêté et attend son nœud. Un cluster en marche mais dégradé n'est jamais
// redémarré d'office : un minikube start sur une machine en marche peut réinitialiser le cluster et ses données.
func (p *Platform) startCluster(ctx context.Context, installed bool) (Cluster, error) {
	s, err := p.status(ctx)
	if err != nil {
		return nil, err
	}
	restore := func() error { return nil }
	switch {
	case s.Host == "Running" && s.Kubelet == "Running" && s.APIServer == "Running":
		if err := p.minikube(ctx, "update-context", "-p", p.Name); err != nil {
			return nil, fmt.Errorf("minikube update-context: %w", err)
		}
	case s.Host == "Running" && installed:
		return nil, fmt.Errorf("the cluster runs but answers badly (kubelet %s, API %s). Wait a minute and try again; otherwise %s, then %s", s.Kubelet, s.APIServer, p.command("stop"), p.command("up"))
	default:
		if installed {
			if restore, err = p.guardDisk(ctx); err != nil {
				return nil, err
			}
		}
		p.say("… starting the cluster")
		// Pas de filtre : minikube ne montre ses téléchargements que sur un vrai terminal, un tube les ferait disparaître.
		p.say("  (minikube may mention the QEMU network or the kubectl version: nothing to do)")
		if err := p.minikube(ctx, p.startArgs()...); err != nil {
			return nil, fmt.Errorf("minikube start: %w", err)
		}
	}
	c, err := p.Open(p.kubeconfig(), p.Name)
	if err != nil {
		return nil, err
	}
	if err := p.wait(ctx, nodeWait, "the cluster", c.NodeReady); err != nil {
		return nil, err
	}
	if installed {
		ok, err := c.NamespaceExists(ctx, ConsoleNamespace)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.Join(errors.New("the cluster came back empty: devzone was not reinstalled over it"), restore())
		}
	}
	p.dropDiskCopy()
	// À chaque démarrage : minikube peut réécrire la configuration du DNS.
	if err := c.EnsureDNS(ctx, p.Domain); err != nil {
		return nil, fmt.Errorf("names inside the cluster: %w", err)
	}
	p.say("✔ cluster ready")
	return c, nil
}

func (p *Platform) disk() string {
	return filepath.Join(p.minikubeHome(), "machines", p.Name, "disk.qcow2")
}
func (p *Platform) diskCopy() string { return p.disk() + ".devzonectl" }

// guardDisk clone le disque avant de redémarrer (instantané et sans place sous APFS) : si le cluster revient vide,
// la copie reprend sa place. Sans disque à cloner (Linux, pilote docker), ne fait rien.
func (p *Platform) guardDisk(ctx context.Context) (func() error, error) {
	if p.OS != "darwin" || !exists(p.disk()) {
		return func() error { return nil }, nil
	}
	p.dropDiskCopy()
	if _, err := p.Exec.Output(ctx, nil, "cp", "-c", p.disk(), p.diskCopy()); err != nil {
		return nil, fmt.Errorf("safety copy of the disk: %w", err)
	}
	return func() error {
		if err := p.minikube(ctx, "stop", "-p", p.Name); err != nil {
			return fmt.Errorf("the data is safe in %s: %w", p.diskCopy(), err)
		}
		if err := os.Rename(p.diskCopy(), p.disk()); err != nil {
			return err
		}
		return errors.New("the disk was put back as it was before the start; report this before trying again")
	}, nil
}

func (p *Platform) dropDiskCopy() { _ = os.Remove(p.diskCopy()) }

// wait relit un état jusqu'à ce qu'il soit vrai ; une erreur de lecture est passagère tant que le délai court.
func (p *Platform) wait(ctx context.Context, limit time.Duration, what string, ready func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last error
	for {
		ok, err := ready(ctx)
		if ok && err == nil {
			return nil
		}
		if err != nil && ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is not ready after %s (last error: %v)", what, limit, last)
		case <-time.After(p.Poll):
		}
	}
}

// Kube : cluster réel.
type Kube struct{ cs kubernetes.Interface }

// RestConfig lit le kubeconfig de la plateforme.
func RestConfig(kubeconfig, name string) (*rest.Config, error) {
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
}

// OpenKube ouvre le cluster de la plateforme.
func OpenKube(kubeconfig, name string) (Cluster, error) {
	cfg, err := RestConfig(kubeconfig, name)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 15 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return Kube{cs: cs}, nil
}

// NodeReady : tous les nœuds sont prêts.
func (k Kube) NodeReady(ctx context.Context) (bool, error) {
	nodes, err := k.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	ready := 0
	for _, n := range nodes.Items {
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready++
			}
		}
	}
	return ready > 0 && ready == len(nodes.Items), nil
}

// NamespaceExists : voir Cluster.
func (k Kube) NamespaceExists(ctx context.Context, name string) (bool, error) {
	_, err := k.cs.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// EnsureDNS : voir Cluster. L'agent et les services joignent la console et la connexion par leur adresse publique,
// que seul le DNS du cluster peut leur donner. Par le nom du Service : son adresse IP peut changer. CoreDNS relit sa
// configuration seul.
func (k Kube) EnsureDNS(ctx context.Context, domain string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := k.cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
		if err != nil {
			return err
		}
		text, err := corefileWith(cm.Data["Corefile"], domain)
		if err != nil || text == cm.Data["Corefile"] {
			return err
		}
		cm.Data["Corefile"] = text
		_, err = k.cs.CoreV1().ConfigMaps("kube-system").Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
}

// Announce : voir Cluster.
func (k Kube) Announce(ctx context.Context, release map[string]string) error {
	maps := k.cs.CoreV1().ConfigMaps(ConsoleNamespace)
	want := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bootstrap.ReleaseConfigMap, Namespace: ConsoleNamespace}, Data: release}
	_, err := maps.Update(ctx, want, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = maps.Create(ctx, want, metav1.CreateOptions{})
	}
	return err
}

var readyLine = regexp.MustCompile(`(?m)^[ \t]*ready[ \t]*\n`)

// corefileWith ajoute la règle de domain à la configuration de CoreDNS, une seule fois. Le nom est ancré à la fin :
// un nom du cluster qui contiendrait le domaine n'est pas détourné.
func corefileWith(text, domain string) (string, error) {
	rule := `    rewrite name regex (.*\.)?` + regexp.QuoteMeta(domain) + `\.?$ ` + traefikService + "." + traefikNamespace + ".svc.cluster.local answer auto\n"
	if strings.Contains(text, rule) {
		return text, nil
	}
	at := readyLine.FindStringIndex(text)
	if at == nil {
		return "", errors.New("unexpected CoreDNS configuration")
	}
	return text[:at[1]] + rule + text[at[1]:], nil
}

// CA : certificat public de l'autorité de la plateforme (sa clé privée n'est jamais lue).
func (k Kube) CA(ctx context.Context) ([]byte, error) {
	cm, err := k.cs.CoreV1().ConfigMaps(ConsoleNamespace).Get(ctx, "devzone-ca", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("certificate authority: %w", err)
	}
	return []byte(cm.Data["devzone-ca.crt"]), nil
}

// Password : mot de passe du premier administrateur.
func (k Kube) Password(ctx context.Context) (string, error) {
	s, err := k.cs.CoreV1().Secrets("zitadel").Get(ctx, "zitadel-admin", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("first account: %w", err)
	}
	return string(s.Data["password"]), nil
}
