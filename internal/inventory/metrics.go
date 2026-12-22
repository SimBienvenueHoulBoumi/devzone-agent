package inventory

import (
	"context"
	"encoding/json"
	"math"

	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	metricsNodesPath = "/apis/metrics.k8s.io/v1beta1/nodes"
	metricsPodsPath  = "/apis/metrics.k8s.io/v1beta1/pods"
)

type rawMetricsList struct {
	Items []struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Usage      map[string]string `json:"usage"`
		Containers []struct {
			Name  string            `json:"name"`
			Usage map[string]string `json:"usage"`
		} `json:"containers"`
	} `json:"items"`
}

// collectMetrics reads node and Pod usage; unavailable endpoints are logged and omitted.
func (c *Collector) collectMetrics(ctx context.Context) []Metric {
	raw := c.metricsRaw
	if raw == nil {
		return []Metric{}
	}
	out := []Metric{}
	nodesBytes, err := raw(ctx, metricsNodesPath)
	if err != nil {
		if ctx.Err() == nil {
			c.logMetricError("node metrics unavailable", err)
		}
	} else {
		out = append(out, parseNodeMetrics(nodesBytes)...)
	}
	podsBytes, err := raw(ctx, metricsPodsPath)
	if err != nil {
		if ctx.Err() == nil {
			c.logMetricError("pod metrics unavailable", err)
		}
	} else {
		out = append(out, parsePodMetrics(podsBytes)...)
	}
	return out
}

func (c *Collector) logMetricError(msg string, err error) {
	if c.log != nil {
		c.log.Warn(msg, "err", err)
	}
}

func parseNodeMetrics(raw []byte) []Metric {
	var list rawMetricsList
	if err := json.Unmarshal(raw, &list); err != nil {
		return []Metric{}
	}
	out := []Metric{}
	for _, item := range list.Items {
		if item.Metadata.Name == "" {
			continue
		}
		subject := clamp(item.Metadata.Name, maxFieldLen)
		if v, ok := parseUsage(item.Usage, "cpu"); ok {
			out = append(out, Metric{Name: "cpu", Scope: "node", Subject: subject, Unit: "cores", Value: v})
		}
		if v, ok := parseUsage(item.Usage, "memory"); ok {
			out = append(out, Metric{Name: "memory", Scope: "node", Subject: subject, Unit: "bytes", Value: v})
		}
	}
	return out
}

func parsePodMetrics(raw []byte) []Metric {
	var list rawMetricsList
	if err := json.Unmarshal(raw, &list); err != nil {
		return []Metric{}
	}
	out := []Metric{}
	for _, item := range list.Items {
		if item.Metadata.Name == "" || item.Metadata.Namespace == "" {
			continue
		}
		var cpu, mem float64
		var hasCPU, hasMem bool
		for _, ctr := range item.Containers {
			if v, ok := parseUsage(ctr.Usage, "cpu"); ok {
				cpu += v
				hasCPU = true
			}
			if v, ok := parseUsage(ctr.Usage, "memory"); ok {
				mem += v
				hasMem = true
			}
		}
		subject := clamp(item.Metadata.Namespace+"/"+item.Metadata.Name, maxFieldLen)
		if hasCPU && !math.IsInf(cpu, 0) && !math.IsNaN(cpu) {
			out = append(out, Metric{Name: "cpu", Scope: "pod", Subject: subject, Unit: "cores", Value: cpu})
		}
		if hasMem && !math.IsInf(mem, 0) && !math.IsNaN(mem) {
			out = append(out, Metric{Name: "memory", Scope: "pod", Subject: subject, Unit: "bytes", Value: mem})
		}
	}
	return out
}

func parseUsage(usage map[string]string, key string) (float64, bool) {
	raw, ok := usage[key]
	if !ok || raw == "" {
		return 0, false
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return 0, false
	}
	v := q.AsApproximateFloat64()
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}
