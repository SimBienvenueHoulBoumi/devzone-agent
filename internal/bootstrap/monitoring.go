package bootstrap

import "context"

// Compte d'administration de Grafana : nom fixe, mot de passe généré dans le cluster.
const grafanaAdminUser = "admin"

// monitoringPrepare crée le namespace et le compte d'administration de Grafana (lu par le chart via existingSecret).
func monitoringPrepare(ctx context.Context, in *Installer, _ Request) error {
	if err := in.cluster.EnsureNamespace(ctx, "monitoring"); err != nil {
		return err
	}
	_, err := in.ensureSecret(ctx, secretSpec{"monitoring", "grafana-admin", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"admin-user": grafanaAdminUser, "admin-password": p}, err
	}})
	return err
}

// monitoringValues : Prometheus et Grafana légers pour un cluster de développement ; Grafana publié sous
// grafana.<domaine>. Pourquoi sans etcd, scheduler, controller-manager ni kube-proxy : leurs métriques ne
// sont pas joignables sur les distributions visées (minikube, Docker Desktop, clusters managés) et
// produiraient des alertes permanentes. Pourquoi sans Alertmanager : aucun canal de notification à ce stade.
func monitoringValues(req Request) map[string]any {
	host := req.Host("grafana")
	annotations, tls := ingressTLS(req, host, "grafana-tls")
	off := map[string]any{"enabled": false}
	return map[string]any{
		"alertmanager":          off,
		"kubeEtcd":              off,
		"kubeScheduler":         off,
		"kubeControllerManager": off,
		"kubeProxy":             off,
		"prometheus": map[string]any{"prometheusSpec": map[string]any{
			"retention": "7d",
			"resources": map[string]any{"requests": map[string]any{"memory": "512Mi"}},
		}},
		"grafana": map[string]any{
			"admin": map[string]any{
				"existingSecret": "grafana-admin", "userKey": "admin-user", "passwordKey": "admin-password",
			},
			"ingress": map[string]any{
				"enabled": true, "ingressClassName": IngressClass, "annotations": annotations,
				"hosts": []any{host}, "tls": tls,
			},
		},
	}
}
