package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

// ZitadelService : service HTTP du Zitadel installé par devzone, nommé d'après la release Helm (nom de
// l'Application Argo CD) ; zitadelPort : son port.
const (
	ZitadelService = "devzone-zitadel"
	zitadelPort    = 8080
)

// UseZitadelForward fait passer les appels à Zitadel par une redirection de port ouverte avec cfg : pour
// devzonectl, lancé hors du cluster, qui ne joint pas le service interne. La redirection s'ouvre au premier
// appel (Zitadel n'existe pas encore au début de l'installation) et se rouvre après une coupure. service : nom
// du Service de Zitadel (ZitadelService, ou celui d'un Zitadel installé hors devzone).
func (in *Installer) UseZitadelForward(cfg *rest.Config, service string) {
	f := &serviceForward{cfg: cfg, namespace: "zitadel", service: service, port: zitadelPort}
	in.zitadel = newZitadelHTTPVia(f.url, f.close)
	n := &serviceForward{cfg: cfg, namespace: nexusNamespace, service: nexusService, port: nexusPort}
	in.nexus = newNexusHTTP(n.url, n.close)
	in.closeForward = func() { f.close(); n.close() }
}

// Close ferme la redirection de port vers Zitadel, s'il y en a une.
func (in *Installer) Close() {
	if in.closeForward != nil {
		in.closeForward()
	}
}

// serviceForward : redirection locale vers un pod prêt d'un Service, rouverte à la demande.
type serviceForward struct {
	cfg                *rest.Config
	namespace, service string
	port               int

	mu   sync.Mutex
	base string
	stop chan struct{}
}

func (f *serviceForward) url(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.base != "" {
		return f.base, nil
	}
	base, stop, err := forwardService(ctx, f.cfg, f.namespace, f.service, f.port)
	if err != nil {
		return "", fmt.Errorf("%w: forward %s/%s: %v", errServiceNotReady(f.namespace), f.namespace, f.service, err)
	}
	f.base, f.stop = base, stop
	return base, nil
}

func (f *serviceForward) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stop != nil {
		close(f.stop)
	}
	f.base, f.stop = "", nil
}

// forwardService ouvre 127.0.0.1:<libre> vers le port cible d'un pod prêt du Service ; stop la ferme.
func forwardService(ctx context.Context, cfg *rest.Config, namespace, service string, port int) (string, chan struct{}, error) {
	ports, stop, _, err := forwardPorts(ctx, cfg, namespace, service, map[int]int{0: port})
	if err != nil {
		return "", nil, err
	}
	return "http://127.0.0.1:" + strconv.Itoa(int(ports[0].Local)), stop, nil
}

// ForwardPorts ouvre des ports choisis de 127.0.0.1 (clé) vers des ports du Service (valeur) ; stop les ferme, lost
// se remplit quand la redirection s'arrête (pod remplacé, cluster arrêté).
func ForwardPorts(ctx context.Context, cfg *rest.Config, namespace, service string, ports map[int]int) (stop func(), lost <-chan error, err error) {
	_, ch, lost, err := forwardPorts(ctx, cfg, namespace, service, ports)
	if err != nil {
		return nil, nil, err
	}
	return func() { close(ch) }, lost, nil
}

// forwardPorts : un seul pod prêt porte tous les ports ; une clé 0 laisse le système choisir le port local.
func forwardPorts(ctx context.Context, cfg *rest.Config, namespace, service string, ports map[int]int) ([]portforward.ForwardedPort, chan struct{}, <-chan error, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	svc, err := cs.CoreV1().Services(namespace).Get(ctx, service, metav1.GetOptions{})
	if err != nil {
		return nil, nil, nil, err
	}
	pods, err := cs.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String()})
	if err != nil {
		return nil, nil, nil, err
	}
	pod, err := readyPod(pods.Items)
	if err != nil {
		return nil, nil, nil, err
	}
	var pairs []string
	for local, port := range ports {
		target, err := targetPort(svc, pod, port)
		if err != nil {
			return nil, nil, nil, err
		}
		pairs = append(pairs, strconv.Itoa(local)+":"+strconv.Itoa(target))
	}
	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	url := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	stop, ready := make(chan struct{}), make(chan struct{})
	fw, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, pairs, stop, ready, io.Discard, io.Discard)
	if err != nil {
		return nil, nil, nil, err
	}
	failed := make(chan error, 1)
	go func() { failed <- fw.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-failed:
		return nil, nil, nil, err
	case <-ctx.Done():
		close(stop)
		return nil, nil, nil, ctx.Err()
	}
	open, err := fw.GetPorts()
	if err != nil || len(open) == 0 {
		close(stop)
		return nil, nil, nil, errors.New("no local port")
	}
	return open, stop, failed, nil
}

// errServiceNotReady : erreur d'attente du service visé.
func errServiceNotReady(namespace string) error {
	if namespace == nexusNamespace {
		return errNexusNotReady
	}
	return errZitadelNotReady
}

var errNexusNotReady = errors.New("nexus not ready")

// readyPod : premier pod en marche dont la condition Ready est vraie.
func readyPod(pods []corev1.Pod) (*corev1.Pod, error) {
	for i := range pods {
		if pods[i].Status.Phase != corev1.PodRunning || pods[i].DeletionTimestamp != nil {
			continue
		}
		for _, c := range pods[i].Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return &pods[i], nil
			}
		}
	}
	return nil, errors.New("no ready pod")
}

// targetPort : port du conteneur derrière le port du Service (numérique ou nommé).
func targetPort(svc *corev1.Service, pod *corev1.Pod, port int) (int, error) {
	for _, p := range svc.Spec.Ports {
		if int(p.Port) != port {
			continue
		}
		if p.TargetPort.IntValue() > 0 {
			return p.TargetPort.IntValue(), nil
		}
		if p.TargetPort.String() == "" || p.TargetPort.String() == "0" {
			return port, nil
		}
		for _, c := range pod.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.Name == p.TargetPort.String() {
					return int(cp.ContainerPort), nil
				}
			}
		}
		return 0, fmt.Errorf("named port %s not found", p.TargetPort.String())
	}
	return 0, fmt.Errorf("service %s has no port %d", svc.Name, port)
}

// ForwardService ouvre 127.0.0.1:<libre> vers le port d'un pod prêt du Service (devzonectl, hors du cluster) ;
// addr est host:port, stop ferme la redirection.
func ForwardService(ctx context.Context, cfg *rest.Config, namespace, service string, port int) (addr string, stop func(), err error) {
	base, ch, err := forwardService(ctx, cfg, namespace, service, port)
	if err != nil {
		return "", nil, err
	}
	return strings.TrimPrefix(base, "http://"), func() { close(ch) }, nil
}
