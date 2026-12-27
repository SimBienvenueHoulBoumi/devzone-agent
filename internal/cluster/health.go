package cluster

import (
	_ "embed"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

//go:embed health.yaml
var healthFile []byte

// healthSettings : contenu de health.yaml, lu et vérifié au chargement du paquet.
type healthSettings struct {
	Lookback   time.Duration
	MaxItems   int
	MaxMessage int
}

var healthDefaults = mustHealthSettings(healthFile)

func mustHealthSettings(raw []byte) healthSettings {
	s, err := parseHealthSettings(raw)
	if err != nil {
		panic(fmt.Sprintf("health.yaml: %v", err))
	}
	return s
}

func parseHealthSettings(raw []byte) (healthSettings, error) {
	var r struct {
		Lookback   string `json:"lookback"`
		MaxItems   int    `json:"maxItems"`
		MaxMessage int    `json:"maxMessage"`
	}
	if err := yaml.UnmarshalStrict(raw, &r); err != nil {
		return healthSettings{}, err
	}
	lookback, err := time.ParseDuration(r.Lookback)
	if err != nil || lookback <= 0 {
		return healthSettings{}, fmt.Errorf("lookback %q: want a positive duration", r.Lookback)
	}
	if r.MaxItems < 1 || r.MaxMessage < 1 {
		return healthSettings{}, fmt.Errorf("maxItems %d, maxMessage %d: want positive values", r.MaxItems, r.MaxMessage)
	}
	return healthSettings{Lookback: lookback, MaxItems: r.MaxItems, MaxMessage: r.MaxMessage}, nil
}

// Health : signaux de santé que les sondes du poste ne voient pas en mode console. Lecture seule.
type Health struct {
	// Pressure : nœuds dont une condition de pression (mémoire, disque, PID) vaut True.
	Pressure []NodePressure `json:"pressure"`
	// OOMKills : conteneurs tués par manque de mémoire depuis moins de lookback.
	OOMKills []OOMKill `json:"oomKills"`
	// Evictions : pods évincés par le kubelet depuis moins de lookback.
	Evictions []Eviction `json:"evictions"`
}

// NodePressure : un nœud et sa condition de pression (MemoryPressure, DiskPressure ou PIDPressure).
type NodePressure struct {
	Node      string `json:"node"`
	Condition string `json:"condition"`
}

// OOMKill : dernier arrêt d'un conteneur pour manque de mémoire ; At identifie l'arrêt (un nouvel arrêt, une
// nouvelle date).
type OOMKill struct {
	Namespace string    `json:"namespace"`
	Pod       string    `json:"pod"`
	Container string    `json:"container"`
	At        time.Time `json:"at"`
}

// Eviction : pod évincé, avec la raison donnée par le kubelet.
type Eviction struct {
	Namespace string    `json:"namespace"`
	Pod       string    `json:"pod"`
	At        time.Time `json:"at"`
	Message   string    `json:"message,omitempty"`
}

var pressureConditions = map[corev1.NodeConditionType]bool{
	corev1.NodeMemoryPressure: true, corev1.NodeDiskPressure: true, corev1.NodePIDPressure: true,
}

// health tire les signaux des nœuds et des pods déjà lus ; listes triées et bornées pour un message stable.
func health(nodes []corev1.Node, pods []corev1.Pod, now time.Time, s healthSettings) *Health {
	h := &Health{Pressure: []NodePressure{}, OOMKills: []OOMKill{}, Evictions: []Eviction{}}
	since := now.Add(-s.Lookback)
	for _, n := range nodes {
		for _, c := range n.Status.Conditions {
			if pressureConditions[c.Type] && c.Status == corev1.ConditionTrue {
				h.Pressure = append(h.Pressure, NodePressure{Node: n.Name, Condition: string(c.Type)})
			}
		}
	}
	for _, p := range pods {
		if p.Status.Phase == corev1.PodFailed && p.Status.Reason == "Evicted" {
			at := evictedAt(p)
			if !at.Before(since) {
				msg := p.Status.Message
				if r := []rune(msg); len(r) > s.MaxMessage {
					msg = string(r[:s.MaxMessage])
				}
				h.Evictions = append(h.Evictions, Eviction{Namespace: p.Namespace, Pod: p.Name, At: at, Message: msg})
			}
		}
		for _, cs := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			for _, st := range []corev1.ContainerState{cs.State, cs.LastTerminationState} {
				t := st.Terminated
				if t == nil || t.Reason != "OOMKilled" || t.FinishedAt.Time.Before(since) {
					continue
				}
				h.OOMKills = append(h.OOMKills, OOMKill{Namespace: p.Namespace, Pod: p.Name, Container: cs.Name,
					At: t.FinishedAt.UTC()})
			}
		}
	}
	sort.Slice(h.Pressure, func(i, j int) bool {
		return h.Pressure[i].Node+h.Pressure[i].Condition < h.Pressure[j].Node+h.Pressure[j].Condition
	})
	// Les plus récents d'abord : la borne garde les derniers faits.
	sort.Slice(h.OOMKills, func(i, j int) bool { return h.OOMKills[i].At.After(h.OOMKills[j].At) })
	sort.Slice(h.Evictions, func(i, j int) bool { return h.Evictions[i].At.After(h.Evictions[j].At) })
	h.Pressure = h.Pressure[:min(len(h.Pressure), s.MaxItems)]
	h.OOMKills = h.OOMKills[:min(len(h.OOMKills), s.MaxItems)]
	h.Evictions = h.Evictions[:min(len(h.Evictions), s.MaxItems)]
	return h
}

// evictedAt : date de l'éviction ; à défaut (le kubelet ne la pose pas toujours), le démarrage du pod.
func evictedAt(p corev1.Pod) time.Time {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.UTC()
		}
	}
	if p.Status.StartTime != nil {
		return p.Status.StartTime.UTC()
	}
	return p.CreationTimestamp.UTC()
}
