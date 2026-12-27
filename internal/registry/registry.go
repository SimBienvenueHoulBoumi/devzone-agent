// Package registry démarre un registre zot dans un cluster hors ligne qui n'en a pas (devzonectl registry start) :
// le paquet hors ligne y est ensuite poussé, et l'installation s'en sert comme registre de l'organisation.
//
// Le cluster ne peut pas télécharger l'image de zot (aucun registre n'existe encore) : elle doit déjà être chargée
// sur le nœud choisi. Sinon, Start refuse et donne la commande d'import propre à la distribution détectée. Le
// registre écoute en HTTPS sur le port hôte Port de ce nœud, avec un certificat signé par une CA générée une fois
// (Secret TLSSecret) ; les nœuds et Argo CD doivent faire confiance à cette CA.
package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	// Namespace, Name : namespace et nom (Deployment, Service, volume) du registre.
	Namespace = bootstrap.RegistryNamespace
	Name      = "zot"
	// Port : port du registre, dans le conteneur et sur le nœud (hostPort).
	Port = 5000
	// TLSSecret : CA et certificat du registre (ca.crt, ca.key, tls.crt, tls.key), générés une fois.
	TLSSecret = bootstrap.RegistryTLSSecret
	configMap = "zot-config"
	// readyWait : attente du registre après son déploiement.
	readyWait = 3 * time.Minute
)

// ErrImageMissing : l'image de zot n'est pas chargée sur le nœud du registre.
var ErrImageMissing = errors.New("registry image not loaded on the node")

// Options : nœud du registre (vide : premier nœud prêt par ordre de nom) et taille de son volume.
type Options struct {
	Node string
	Size string
}

// Result : adresse du registre pour les nœuds et Argo CD (<IP du nœud>:Port), nœud et CA à leur faire reconnaître.
type Result struct {
	Address string
	Node    string
	CA      []byte
}

// Image : image de zot épinglée, rangée dans chaque paquet hors ligne.
func Image() string { return bootstrap.PinnedImage("zot") }

// Start déploie (ou met à jour) le registre et attend qu'il soit prêt.
func Start(ctx context.Context, cs kubernetes.Interface, opts Options, out io.Writer) (Result, error) {
	return start(ctx, cs, opts, out, time.Sleep)
}

func start(ctx context.Context, cs kubernetes.Interface, opts Options, out io.Writer, sleep func(time.Duration)) (Result, error) {
	size := opts.Size
	if size == "" {
		size = "50Gi"
	}
	quantity, err := resource.ParseQuantity(size)
	if err != nil {
		return Result{}, fmt.Errorf("size %q: %w", size, err)
	}
	node, err := pickNode(ctx, cs, opts.Node)
	if err != nil {
		return Result{}, err
	}
	ip := internalIP(node)
	if ip == "" {
		return Result{}, fmt.Errorf("node %s: no internal IP", node.Name)
	}
	if !hasImage(node, Image()) {
		return Result{}, fmt.Errorf("%w: %s on node %s\n%s", ErrImageMissing, Image(), node.Name, ImportInstructions(node))
	}
	fmt.Fprintf(out, "✔ node %s (%s), %s loaded\n", node.Name, ip, Image())
	if err := ensureNamespace(ctx, cs); err != nil {
		return Result{}, err
	}
	tlsData, err := ensureTLS(ctx, cs, ip)
	if err != nil {
		return Result{}, err
	}
	if err := ensureObjects(ctx, cs, node.Name, quantity); err != nil {
		return Result{}, err
	}
	fmt.Fprintf(out, "… waiting for the registry on %s:%d\n", ip, Port)
	if err := waitReady(ctx, cs, node, sleep); err != nil {
		return Result{}, err
	}
	return Result{Address: ip + ":" + strconv.Itoa(Port), Node: node.Name, CA: tlsData[caCert]}, nil
}

// pickNode : le nœud nommé, sinon le premier nœud prêt par ordre de nom (choix stable d'une fois à l'autre).
func pickNode(ctx context.Context, cs kubernetes.Interface, name string) (*corev1.Node, error) {
	if name != "" {
		n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", name, err)
		}
		return n, nil
	}
	list, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	for i := range list.Items {
		for _, c := range list.Items[i].Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue && !list.Items[i].Spec.Unschedulable {
				return &list.Items[i], nil
			}
		}
	}
	return nil, errors.New("no ready node")
}

func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

// hasImage : l'image figure parmi celles que le nœud déclare (noms comparés sous leur forme complète).
func hasImage(n *corev1.Node, ref string) bool {
	want := bootstrap.Canonical(ref)
	for _, img := range n.Status.Images {
		for _, name := range img.Names {
			if bootstrap.Canonical(name) == want {
				return true
			}
		}
	}
	return false
}

// Distribution : famille du nœud, pour la commande d'import de l'image.
type Distribution string

const (
	Minikube   Distribution = "minikube"
	K3s        Distribution = "k3s"
	RKE2       Distribution = "rke2"
	Kind       Distribution = "kind"
	Containerd Distribution = "containerd"
	Other      Distribution = "other"
)

// Detect devine la distribution d'un nœud d'après ses étiquettes, sa version de kubelet et son runtime.
func Detect(n *corev1.Node) Distribution {
	info := n.Status.NodeInfo
	switch {
	case n.Labels["minikube.k8s.io/name"] != "":
		return Minikube
	case strings.Contains(info.KubeletVersion, "+k3s"):
		return K3s
	case strings.Contains(info.KubeletVersion, "+rke2"):
		return RKE2
	case strings.HasPrefix(n.Spec.ProviderID, "kind://"):
		return Kind
	case strings.HasPrefix(info.ContainerRuntimeVersion, "containerd://"):
		return Containerd
	}
	return Other
}

// ImportInstructions : comment charger l'image de zot sur le nœud, depuis le paquet (devzonectl bundle
// export-image), selon sa distribution.
func ImportInstructions(n *corev1.Node) string {
	arch := n.Status.NodeInfo.Architecture
	if arch == "" {
		arch = "amd64"
	}
	export := "devzonectl bundle export-image --bundle <bundle> --image " + Image() + " --platform linux/" + arch + " --output zot.tar"
	var load string
	switch Detect(n) {
	case Minikube:
		load = "minikube -p " + n.Labels["minikube.k8s.io/name"] + " image load zot.tar"
	case K3s:
		load = "on node " + n.Name + ": sudo k3s ctr -n k8s.io images import zot.tar"
	case RKE2:
		load = "on node " + n.Name + ": sudo /var/lib/rancher/rke2/bin/ctr --address /run/k3s/containerd/containerd.sock -n k8s.io images import zot.tar"
	case Kind:
		cluster := strings.TrimSuffix(strings.TrimPrefix(n.Spec.ProviderID, "kind://docker/"), "/"+n.Name)
		load = "kind load image-archive zot.tar --name " + cluster + " --nodes " + n.Name
	case Containerd:
		load = "on node " + n.Name + ": sudo ctr -n k8s.io images import zot.tar"
	default:
		load = "load zot.tar into the container runtime of node " + n.Name
	}
	return "Load it from the bundle, then run this command again:\n  " + export + "\n  " + load
}

func ensureNamespace(ctx context.Context, cs kubernetes.Interface) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: Namespace, Labels: map[string]string{
		"app.kubernetes.io/managed-by": "devzone",
	}}}
	_, err := cs.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// zotConfig : HTTPS sur Port, stockage sur le volume, lecture et écriture anonymes (le registre ne sert que les
// copies du paquet ; il n'est joignable que par le réseau du cluster et de ses nœuds).
func zotConfig() string {
	return `{
  "distSpecVersion": "1.1.0",
  "storage": {"rootDirectory": "/var/lib/registry", "gc": false},
  "http": {
    "address": "0.0.0.0",
    "port": "` + strconv.Itoa(Port) + `",
    "tls": {"cert": "/etc/zot/tls/tls.crt", "key": "/etc/zot/tls/tls.key"},
    "accessControl": {"repositories": {"**": {"anonymousPolicy": ["read", "create", "update"]}}}
  },
  "log": {"level": "info"}
}
`
}

func labels() map[string]string { return map[string]string{"app.kubernetes.io/name": Name} }

// deployment : un seul pod, sur le nœud choisi, image déjà chargée (jamais téléchargée), port hôte Port.
func deployment(node string) *appsv1.Deployment {
	one := int32(1)
	no, uid := false, int64(1000)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: Name, Namespace: Namespace, Labels: labels()},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: labels()},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels()},
				Spec: corev1.PodSpec{
					NodeSelector:    map[string]string{"kubernetes.io/hostname": node},
					SecurityContext: &corev1.PodSecurityContext{RunAsUser: &uid, RunAsGroup: &uid, FSGroup: &uid, RunAsNonRoot: boolPtr(true)},
					Containers: []corev1.Container{{
						Name:            Name,
						Image:           Image(),
						ImagePullPolicy: corev1.PullNever,
						Args:            []string{"serve", "/etc/zot/config.json"},
						Ports:           []corev1.ContainerPort{{Name: "https", ContainerPort: Port, HostPort: Port}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
							Path: "/v2/", Port: intstr.FromInt(Port), Scheme: corev1.URISchemeHTTPS,
						}}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: &no,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "data", MountPath: "/var/lib/registry"},
							{Name: "config", MountPath: "/etc/zot/config.json", SubPath: "config.json", ReadOnly: true},
							{Name: "tls", MountPath: "/etc/zot/tls", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: Name}}},
						{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: configMap}}}},
						{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: TLSSecret, Items: []corev1.KeyToPath{
							{Key: tlsCert, Path: "tls.crt"}, {Key: tlsKey, Path: "tls.key"},
						}}}},
					},
				},
			},
		},
	}
}

func boolPtr(b bool) *bool { return &b }

// ensureObjects crée ou met à jour la configuration, le Service et le Deployment ; le volume n'est créé qu'une
// fois (ses données survivent à une nouvelle exécution).
func ensureObjects(ctx context.Context, cs kubernetes.Interface, node string, size resource.Quantity) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: configMap, Namespace: Namespace, Labels: labels()},
		Data: map[string]string{"config.json": zotConfig()}}
	if _, err := cs.CoreV1().ConfigMaps(Namespace).Create(ctx, cm, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		_, err = cs.CoreV1().ConfigMaps(Namespace).Update(ctx, cm, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: Name, Namespace: Namespace, Labels: labels()},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
		},
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims(Namespace).Create(ctx, pvc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: Name, Namespace: Namespace, Labels: labels()},
		Spec: corev1.ServiceSpec{Selector: labels(), Ports: []corev1.ServicePort{{
			Name: "https", Port: Port, TargetPort: intstr.FromInt(Port),
		}}},
	}
	if _, err := cs.CoreV1().Services(Namespace).Create(ctx, svc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	dep := deployment(node)
	if _, err := cs.AppsV1().Deployments(Namespace).Create(ctx, dep, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		_, err = cs.AppsV1().Deployments(Namespace).Update(ctx, dep, metav1.UpdateOptions{})
		return err
	} else if err != nil {
		return err
	}
	return nil
}

// waitReady attend un pod prêt ; une image absente (ErrImageNeverPull) est signalée tout de suite.
func waitReady(ctx context.Context, cs kubernetes.Interface, node *corev1.Node, sleep func(time.Duration)) error {
	deadline := time.Now().Add(readyWait)
	for {
		pods, err := cs.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + Name})
		if err != nil {
			return err
		}
		for _, p := range pods.Items {
			for _, st := range p.Status.ContainerStatuses {
				if st.Ready {
					return nil
				}
				if w := st.State.Waiting; w != nil && w.Reason == "ErrImageNeverPull" {
					return fmt.Errorf("%w: %s on node %s\n%s", ErrImageMissing, Image(), node.Name, ImportInstructions(node))
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("registry not ready after %s (kubectl -n %s describe pod -l app.kubernetes.io/name=%s)", readyWait, Namespace, Name)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sleep(2 * time.Second)
	}
}

// TrustInstructions : ce que les nœuds doivent recevoir pour tirer les images du registre (CA écrite dans caFile).
func TrustInstructions(r Result, caFile string) string {
	return fmt.Sprintf(`Every node pulls from https://%[1]s and must trust its CA (%[2]s):
  containerd: /etc/containerd/certs.d/%[1]s/hosts.toml
      server = "https://%[1]s"
      [host."https://%[1]s"]
        capabilities = ["pull", "resolve"]
        ca = "/etc/containerd/certs.d/%[1]s/ca.crt"
    with %[2]s copied as /etc/containerd/certs.d/%[1]s/ca.crt
  k3s / RKE2: /etc/rancher/{k3s,rke2}/registries.yaml
      configs:
        "%[1]s":
          tls:
            ca_file: /etc/rancher/ca/devzone-registry.crt
  minikube: copy %[2]s to ~/.minikube/certs/ and run minikube start --embed-certs`, r.Address, caFile)
}
