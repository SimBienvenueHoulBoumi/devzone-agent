// Package inventory collects a cluster's raw inventory for the platform audit.
// The agent does not judge checks: it reports structured, bounded Kubernetes data.
package inventory

import "time"

// Bounds shared with the platform contract: output never exceeds these limits.
const (
	maxNamespaces      = 1000
	maxDeployments     = 5000
	maxPods            = 5000
	maxContainers      = 20000
	maxIngresses       = 2000
	maxMetrics         = 20000
	maxEvents          = 5000
	maxFieldLen        = 1024
	maxImageLen        = 1024
	maxLimitLen        = 64
	maxPhaseLen        = 64
	maxTLSHostLen      = 253
	maxTLSHosts        = 256
	maxEventMessageLen = 1024
	maxEventFieldLen   = 1024
	maxEventKindLen    = 64
)

// Inventory is the raw inventory sent to the platform in the instruction response.
type Inventory struct {
	Namespaces  []string      `json:"namespaces"`
	Deployments []Deployment  `json:"deployments"`
	Pods        []Pod         `json:"pods"`
	Ingresses   []Ingress     `json:"ingresses"`
	Metrics     []Metric      `json:"metrics"`
	Events      []EventRecord `json:"events"`
}

// Deployment describes the health of a deployment.
type Deployment struct {
	Namespace     string `json:"namespace"`
	Name          string `json:"name"`
	Replicas      int32  `json:"replicas"`
	ReadyReplicas int32  `json:"readyReplicas"`
}

// Pod describes a Pod and its containers, including init containers.
type Pod struct {
	Namespace       string          `json:"namespace"`
	Name            string          `json:"name"`
	Phase           string          `json:"phase"`
	SecurityContext SecurityContext `json:"securityContext"`
	Containers      []Container     `json:"containers"`
}

// Container describes a container and the settings relevant to the checks.
type Container struct {
	Name            string          `json:"name"`
	Image           string          `json:"image"`
	SecurityContext SecurityContext `json:"securityContext"`
	Resources       Resources       `json:"resources"`
}

// SecurityContext keeps only the non-root execution fields.
type SecurityContext struct {
	RunAsNonRoot *bool  `json:"runAsNonRoot,omitempty"`
	RunAsUser    *int64 `json:"runAsUser,omitempty"`
}

// Resources carries the container limits in Kubernetes format.
type Resources struct {
	Limits ResourceLimits `json:"limits"`
}

// ResourceLimits carries CPU and memory limits; an empty string means absent.
type ResourceLimits struct {
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

// Ingress describes an Ingress and the hosts of its TLS entries; empty means no TLS.
type Ingress struct {
	Namespace string   `json:"namespace"`
	Name      string   `json:"name"`
	TLSHosts  []string `json:"tlsHosts"`
}

// Metric is an aggregated usage measurement (metrics-server).
type Metric struct {
	Name    string  `json:"name"`
	Scope   string  `json:"scope"`
	Subject string  `json:"subject"`
	Unit    string  `json:"unit"`
	Value   float64 `json:"value"`
}

// EventRecord is a Kubernetes event in sentinel's activity log format.
type EventRecord struct {
	Time     time.Time `json:"time"`
	Source   string    `json:"source"`
	Kind     string    `json:"kind"`
	Severity string    `json:"severity"`
	Subject  string    `json:"subject"`
	Message  string    `json:"message"`
}
