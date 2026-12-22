package inventory

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

func lessNamespaced(ns1, name1, ns2, name2 string) bool {
	if ns1 != ns2 {
		return ns1 < ns2
	}
	return name1 < name2
}

func securityContext(sc *corev1.SecurityContext) SecurityContext {
	if sc == nil {
		return SecurityContext{}
	}
	var out SecurityContext
	if sc.RunAsNonRoot != nil {
		v := *sc.RunAsNonRoot
		out.RunAsNonRoot = &v
	}
	if sc.RunAsUser != nil && *sc.RunAsUser >= 0 {
		v := *sc.RunAsUser
		out.RunAsUser = &v
	}
	return out
}

func securityContextFromPod(sc *corev1.PodSecurityContext) SecurityContext {
	if sc == nil {
		return SecurityContext{}
	}
	var out SecurityContext
	if sc.RunAsNonRoot != nil {
		v := *sc.RunAsNonRoot
		out.RunAsNonRoot = &v
	}
	if sc.RunAsUser != nil && *sc.RunAsUser >= 0 {
		v := *sc.RunAsUser
		out.RunAsUser = &v
	}
	return out
}

func limitValue(limits corev1.ResourceList, name corev1.ResourceName) string {
	q, ok := limits[name]
	if !ok {
		return ""
	}
	return q.String()
}

func mapContainer(ctr corev1.Container) Container {
	return Container{
		Name:            clamp(ctr.Name, maxFieldLen),
		Image:           clamp(ctr.Image, maxImageLen),
		SecurityContext: securityContext(ctr.SecurityContext),
		Resources: Resources{Limits: ResourceLimits{
			CPU:    clamp(limitValue(ctr.Resources.Limits, corev1.ResourceCPU), maxLimitLen),
			Memory: clamp(limitValue(ctr.Resources.Limits, corev1.ResourceMemory), maxLimitLen),
		}},
	}
}

// boundInventory enforces the collection and container bounds of the platform contract.
func boundInventory(inv *Inventory) {
	if len(inv.Namespaces) > maxNamespaces {
		inv.Namespaces = inv.Namespaces[:maxNamespaces]
	}
	if len(inv.Deployments) > maxDeployments {
		inv.Deployments = inv.Deployments[:maxDeployments]
	}
	if len(inv.Ingresses) > maxIngresses {
		inv.Ingresses = inv.Ingresses[:maxIngresses]
	}
	for i := range inv.Ingresses {
		if len(inv.Ingresses[i].TLSHosts) > maxTLSHosts {
			inv.Ingresses[i].TLSHosts = inv.Ingresses[i].TLSHosts[:maxTLSHosts]
		}
	}
	if len(inv.Events) > maxEvents {
		inv.Events = inv.Events[:maxEvents]
	}
	if len(inv.Metrics) > maxMetrics {
		inv.Metrics = inv.Metrics[:maxMetrics]
	}
	if len(inv.Pods) > maxPods {
		inv.Pods = inv.Pods[:maxPods]
	}
	remaining := maxContainers
	for i := range inv.Pods {
		containers := inv.Pods[i].Containers
		if containers == nil {
			containers = []Container{}
		}
		if remaining <= 0 {
			inv.Pods[i].Containers = []Container{}
			continue
		}
		if len(containers) > remaining {
			containers = containers[:remaining]
		}
		inv.Pods[i].Containers = containers
		remaining -= len(containers)
	}
}

func nonNegative(v int32) int32 {
	if v < 0 {
		return 0
	}
	return v
}

// mapEvent converts a Kubernetes event to sentinel's activity format, applying field bounds.
func mapEvent(ev corev1.Event) EventRecord {
	when := ev.LastTimestamp.Time
	if when.IsZero() {
		when = ev.EventTime.Time
	}
	if when.IsZero() {
		when = ev.FirstTimestamp.Time
	}
	if when.IsZero() {
		when = ev.CreationTimestamp.Time
	}
	source := ev.Source.Component
	if source == "" {
		source = ev.ReportingController
	}
	if source == "" {
		source = "kubernetes"
	}
	severity := "info"
	if strings.EqualFold(ev.Type, corev1.EventTypeWarning) {
		severity = "warning"
	}
	subject := ""
	if ev.InvolvedObject.Name != "" {
		ns := ev.InvolvedObject.Namespace
		if ns == "" {
			ns = ev.Namespace
		}
		subject = ns + "/" + ev.InvolvedObject.Name
	} else if ev.Name != "" {
		subject = ev.Namespace + "/" + ev.Name
	}
	message := ev.Message
	if message == "" {
		message = ev.Reason
	}
	return EventRecord{
		Time:     when.UTC(),
		Source:   clamp(source, maxEventFieldLen),
		Kind:     clamp(ev.Type, maxEventKindLen),
		Severity: clamp(severity, maxEventKindLen),
		Subject:  clamp(subject, maxEventFieldLen),
		Message:  clamp(message, maxEventMessageLen),
	}
}

// clamp truncates text to max bytes without splitting a UTF-8 character.
func clamp(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}
