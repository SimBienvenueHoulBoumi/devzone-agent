package inventory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Collector reads the Kubernetes API in read-only mode.
type Collector struct {
	client kubernetes.Interface
	log    *slog.Logger
	// metricsRaw is injectable for tests; by default it queries the metrics.k8s.io API through the discovery client.
	metricsRaw func(ctx context.Context, path string) ([]byte, error)
}

// NewCollector builds a collector for the given Kubernetes client.
func NewCollector(client kubernetes.Interface) *Collector {
	return &Collector{client: client, metricsRaw: defaultMetricsRaw(client)}
}

// WithLogger attaches the logger used for non-blocking metrics errors.
func (c *Collector) WithLogger(log *slog.Logger) *Collector {
	c.log = log
	return c
}

func defaultMetricsRaw(client kubernetes.Interface) func(ctx context.Context, path string) ([]byte, error) {
	return func(ctx context.Context, path string) ([]byte, error) {
		if client == nil || client.Discovery() == nil || client.Discovery().RESTClient() == nil {
			return nil, errMetricsUnavailable
		}
		return client.Discovery().RESTClient().Get().AbsPath(path).DoRaw(ctx)
	}
}

var errMetricsUnavailable = errors.New("metrics client unavailable")

// Inventory collects namespaces, deployments, Pods, Ingresses, metrics and events.
// Metrics are optional: a missing or failing metrics-server does not fail the inventory.
func (c *Collector) Inventory(ctx context.Context) (Inventory, error) {
	inv := Inventory{
		Namespaces:  []string{},
		Deployments: []Deployment{},
		Pods:        []Pod{},
		Ingresses:   []Ingress{},
		Metrics:     []Metric{},
		Events:      []EventRecord{},
	}
	if c == nil || c.client == nil {
		return inv, errors.New("Kubernetes client not configured")
	}

	nsList, err := c.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return Inventory{}, fmt.Errorf("list namespaces: %w", err)
	}
	for _, ns := range nsList.Items {
		if ns.Name != "" {
			inv.Namespaces = append(inv.Namespaces, clamp(ns.Name, maxFieldLen))
		}
	}
	sort.Strings(inv.Namespaces)

	depList, err := c.client.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Inventory{}, fmt.Errorf("list deployments: %w", err)
	}
	for _, d := range depList.Items {
		if d.Namespace == "" || d.Name == "" {
			continue
		}
		replicas := int32(1)
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		inv.Deployments = append(inv.Deployments, Deployment{
			Namespace:     clamp(d.Namespace, maxFieldLen),
			Name:          clamp(d.Name, maxFieldLen),
			Replicas:      nonNegative(replicas),
			ReadyReplicas: nonNegative(d.Status.ReadyReplicas),
		})
	}
	sort.Slice(inv.Deployments, func(i, j int) bool {
		return lessNamespaced(inv.Deployments[i].Namespace, inv.Deployments[i].Name,
			inv.Deployments[j].Namespace, inv.Deployments[j].Name)
	})

	podList, err := c.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Inventory{}, fmt.Errorf("list pods: %w", err)
	}
	for _, p := range podList.Items {
		if p.Namespace == "" || p.Name == "" {
			continue
		}
		pod := Pod{
			Namespace:       clamp(p.Namespace, maxFieldLen),
			Name:            clamp(p.Name, maxFieldLen),
			Phase:           clamp(string(p.Status.Phase), maxPhaseLen),
			SecurityContext: securityContextFromPod(p.Spec.SecurityContext),
			Containers:      make([]Container, 0, len(p.Spec.InitContainers)+len(p.Spec.Containers)),
		}
		for _, ctr := range p.Spec.InitContainers {
			pod.Containers = append(pod.Containers, mapContainer(ctr))
		}
		for _, ctr := range p.Spec.Containers {
			pod.Containers = append(pod.Containers, mapContainer(ctr))
		}
		sort.Slice(pod.Containers, func(i, j int) bool {
			if pod.Containers[i].Name != pod.Containers[j].Name {
				return pod.Containers[i].Name < pod.Containers[j].Name
			}
			return pod.Containers[i].Image < pod.Containers[j].Image
		})
		inv.Pods = append(inv.Pods, pod)
	}
	sort.Slice(inv.Pods, func(i, j int) bool {
		return lessNamespaced(inv.Pods[i].Namespace, inv.Pods[i].Name, inv.Pods[j].Namespace, inv.Pods[j].Name)
	})

	ingList, err := c.client.NetworkingV1().Ingresses(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Inventory{}, fmt.Errorf("list ingresses: %w", err)
	}
	for _, ing := range ingList.Items {
		if ing.Namespace == "" || ing.Name == "" {
			continue
		}
		hosts := []string{}
		for _, tls := range ing.Spec.TLS {
			if len(hosts) >= maxTLSHosts {
				break
			}
			if len(tls.Hosts) == 0 {
				hosts = append(hosts, "")
				continue
			}
			for _, host := range tls.Hosts {
				if len(hosts) >= maxTLSHosts {
					break
				}
				hosts = append(hosts, clamp(host, maxTLSHostLen))
			}
		}
		inv.Ingresses = append(inv.Ingresses, Ingress{
			Namespace: clamp(ing.Namespace, maxFieldLen),
			Name:      clamp(ing.Name, maxFieldLen),
			TLSHosts:  hosts,
		})
	}
	sort.Slice(inv.Ingresses, func(i, j int) bool {
		return lessNamespaced(inv.Ingresses[i].Namespace, inv.Ingresses[i].Name,
			inv.Ingresses[j].Namespace, inv.Ingresses[j].Name)
	})

	eventList, err := c.client.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Inventory{}, fmt.Errorf("list events: %w", err)
	}
	for _, ev := range eventList.Items {
		inv.Events = append(inv.Events, mapEvent(ev))
	}
	sort.Slice(inv.Events, func(i, j int) bool {
		a, b := inv.Events[i], inv.Events[j]
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		if a.Subject != b.Subject {
			return a.Subject < b.Subject
		}
		if a.Message != b.Message {
			return a.Message < b.Message
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Severity < b.Severity
	})

	inv.Metrics = append(inv.Metrics, c.collectMetrics(ctx)...)
	sort.Slice(inv.Metrics, func(i, j int) bool {
		a, b := inv.Metrics[i], inv.Metrics[j]
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Subject != b.Subject {
			return a.Subject < b.Subject
		}
		if a.Unit != b.Unit {
			return a.Unit < b.Unit
		}
		return a.Value < b.Value
	})
	boundInventory(&inv)
	return inv, nil
}
