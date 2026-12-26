package bootstrap

import "context"

// nexusPrepare crée le namespace et le mot de passe root de Nexus (lu par le Job de configuration du chart).
func nexusPrepare(ctx context.Context, in *Installer, _ Request) error {
	if err := in.cluster.EnsureNamespace(ctx, "nexus"); err != nil {
		return err
	}
	_, err := in.ensureSecret(ctx, secretSpec{"nexus", "nexus-root", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"password": p}, err
	}})
	return err
}

// nexusValues : stockage persistant, mot de passe root généré, ingress Traefik sous le domaine.
func nexusValues(req Request) map[string]any {
	host := req.Host("nexus")
	annotations, tls := ingressTLS(req, host, "nexus-tls")
	return map[string]any{
		"persistence":  map[string]any{"enabled": true, "size": "20Gi"},
		"rootPassword": map[string]any{"secret": "nexus-root", "key": "password"},
		"config":       map[string]any{"enabled": true},
		"ingress": map[string]any{
			"enabled": true, "ingressClassName": IngressClass, "annotations": annotations,
			"hosts": []any{host}, "tls": tls,
		},
	}
}
