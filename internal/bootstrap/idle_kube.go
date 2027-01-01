package bootstrap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	traefikMetricsPort = "9100"
	requestsMetric     = "traefik_service_requests_total{"
	maxMetrics         = 8 << 20
)

var metricsClient = &http.Client{Timeout: 5 * time.Second}

// Requests additionne les compteurs de chaque pod de Traefik. Sans aucun pod lisible, c'est une erreur : l'activité
// n'est pas connue.
func (k *Kube) Requests(ctx context.Context) (map[string]float64, error) {
	pods, err := k.dyn.Resource(podResource).Namespace(traefikNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=traefik"})
	if err != nil {
		return nil, err
	}
	out, read := map[string]float64{}, 0
	for _, pod := range pods.Items {
		ip, _, _ := unstructured.NestedString(pod.Object, "status", "podIP")
		if phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase"); phase != "Running" || ip == "" {
			continue
		}
		if err := readRequests(ctx, "http://"+net.JoinHostPort(ip, traefikMetricsPort)+"/metrics", out); err != nil {
			return nil, fmt.Errorf("requests of traefik: %w", err)
		}
		read++
	}
	if read == 0 {
		return nil, errors.New("requests of traefik: no running pod")
	}
	return out, nil
}

func readRequests(ctx context.Context, url string, out map[string]float64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := metricsClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return parseRequests(io.LimitReader(resp.Body, maxMetrics), out)
}

// parseRequests lit les lignes traefik_service_requests_total{…,service="gitlab-…"} 42. Les requêtes HEAD ne comptent pas :
// une surveillance vérifie ainsi qu'un service répond, sans s'en servir ; comptées, elles l'empêcheraient de dormir.
func parseRequests(r io.Reader, out map[string]float64) error {
	lines := bufio.NewScanner(r)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		line := lines.Text()
		if !strings.HasPrefix(line, requestsMetric) {
			continue
		}
		labels, value, ok := strings.Cut(line, "} ")
		_, name, named := strings.Cut(labels, `service="`)
		name, _, closed := strings.Cut(name, `"`)
		n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if !ok || !named || !closed || err != nil {
			return fmt.Errorf("unexpected line %.80q", line)
		}
		if !strings.Contains(labels, `method="HEAD"`) {
			out[name] += n
		}
	}
	return lines.Err()
}

// Usages additionne la consommation des conteneurs, par namespace (metrics-server).
func (k *Kube) Usages(ctx context.Context) (map[string]Usage, error) {
	pods, err := k.dyn.Resource(podMetricsResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("resource usage: %w", err)
	}
	out := map[string]Usage{}
	for _, pod := range pods.Items {
		u := out[pod.GetNamespace()]
		containers, _, _ := unstructured.NestedSlice(pod.Object, "containers")
		for _, c := range containers {
			ctr, _ := c.(map[string]any)
			usage, _ := ctr["usage"].(map[string]any)
			cpu, _ := usage["cpu"].(string)
			memory, _ := usage["memory"].(string)
			if q, err := resource.ParseQuantity(cpu); err == nil {
				u.CPUMilli += q.MilliValue()
			}
			if q, err := resource.ParseQuantity(memory); err == nil {
				u.Memory += q.Value()
			}
		}
		out[pod.GetNamespace()] = u
	}
	return out, nil
}

// ClusterMemory additionne la mémoire utilisée (metrics-server) et allouable des nœuds.
func (k *Kube) ClusterMemory(ctx context.Context) (used, total int64, err error) {
	metrics, err := k.dyn.Resource(nodeMetricsResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, 0, fmt.Errorf("memory of the cluster: %w", err)
	}
	nodes, err := k.dyn.Resource(nodeResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, 0, fmt.Errorf("memory of the cluster: %w", err)
	}
	measured := map[string]int64{}
	for _, n := range metrics.Items {
		memory, _, _ := unstructured.NestedString(n.Object, "usage", "memory")
		if q, err := resource.ParseQuantity(memory); err == nil {
			measured[n.GetName()] = q.Value()
		}
	}
	for _, n := range nodes.Items {
		memory, _, _ := unstructured.NestedString(n.Object, "status", "allocatable", "memory")
		// Un nœud sans mesure (arrêté) ne compte pas : sa mémoire n'est pas disponible.
		if q, err := resource.ParseQuantity(memory); err == nil && measured[n.GetName()] > 0 {
			used, total = used+measured[n.GetName()], total+q.Value()
		}
	}
	return used, total, nil
}
