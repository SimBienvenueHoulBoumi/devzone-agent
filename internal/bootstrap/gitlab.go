package bootstrap

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// GitLab : image Omnibus officielle (PostgreSQL externe, Redis et stockage inclus sur un volume), servie par le
// chart générique app-template ; même configuration que le rôle gitlab de la plateforme.
const (
	gitlabImage     = "gitlab/gitlab-ce"
	gitlabImageTag  = "19.6.3-ce.0"
	gitlabNamespace = "gitlab"
	gitlabDBUser    = "gitlab"
	gitlabRootUser  = "root"
)

// gitlabPrepare : secrets (base, compte root, configuration Omnibus) puis base CloudNativePG, avant l'Application.
// Le mot de passe de la base est relu s'il existe : la configuration reste cohérente avec la base.
func gitlabPrepare(ctx context.Context, in *Installer, req Request) error {
	ns := gitlabNamespace
	if err := in.cluster.EnsureNamespace(ctx, ns); err != nil {
		return err
	}
	db, err := in.ensureSecret(ctx, secretSpec{ns, "gitlab-db-app", "kubernetes.io/basic-auth", func() (map[string]string, error) {
		p, err := randomString(32)
		return map[string]string{"username": gitlabDBUser, "password": p}, err
	}})
	if err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{ns, "gitlab-root", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"username": gitlabRootUser, "password": p}, err
	}}); err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{ns, "gitlab-omnibus", "Opaque", fixed(map[string]string{
		"config": gitlabOmnibusConfig(req, db["password"]),
	})}); err != nil {
		return err
	}
	if err := in.waitCRDs(ctx, []string{cnpgClusterCRD}, dependencyWait); err != nil {
		return err
	}
	return in.cluster.Apply(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": "gitlab-db", "namespace": ns},
		"spec": map[string]any{
			"instances": int64(1),
			"storage":   map[string]any{"size": "10Gi"},
			"bootstrap": map[string]any{"initdb": map[string]any{
				"database": "gitlabhq_production",
				"owner":    gitlabDBUser,
				"secret":   map[string]any{"name": "gitlab-db-app"},
				// Extensions exigées par GitLab, créées par le superutilisateur à l'initialisation.
				"postInitApplicationSQL": []any{
					"CREATE EXTENSION IF NOT EXISTS pg_trgm",
					"CREATE EXTENSION IF NOT EXISTS btree_gist",
				},
			}},
		},
	}})
}

// gitlabOmnibusConfig rend gitlab.rb : TLS terminé par Traefik, base externe, services inutiles coupés.
func gitlabOmnibusConfig(req Request, dbPassword string) string {
	lines := []string{
		fmt.Sprintf("external_url 'https://%s'", req.Host("gitlab")),
		"nginx['listen_port'] = 80",
		"nginx['listen_https'] = false",
		"nginx['real_ip_trusted_addresses'] = ['10.0.0.0/8']",
		"nginx['real_ip_header'] = 'X-Forwarded-For'",
		"letsencrypt['enable'] = false",
		"gitlab_rails['trusted_proxies'] = ['10.0.0.0/8']",
		"gitlab_rails['monitoring_whitelist'] = ['127.0.0.0/8', '10.0.0.0/8']",
		"postgresql['enable'] = false",
		"gitlab_rails['db_adapter'] = 'postgresql'",
		"gitlab_rails['db_encoding'] = 'unicode'",
		fmt.Sprintf("gitlab_rails['db_host'] = 'gitlab-db-rw.%s.svc.cluster.local'", gitlabNamespace),
		"gitlab_rails['db_port'] = 5432",
		"gitlab_rails['db_database'] = 'gitlabhq_production'",
		fmt.Sprintf("gitlab_rails['db_username'] = '%s'", gitlabDBUser),
		// Mot de passe tiré par randomString (alphanumérique) : aucun guillemet à échapper.
		fmt.Sprintf("gitlab_rails['db_password'] = '%s'", dbPassword),
		"gitlab_rails['db_sslmode'] = 'require'",
		"gitlab_rails['registry_enabled'] = false",
		"registry['enable'] = false",
		"gitlab_kas['enable'] = false",
		"prometheus_monitoring['enable'] = false",
		"puma['worker_processes'] = 2",
		"sidekiq['concurrency'] = 10",
	}
	return strings.Join(lines, "\n") + "\n"
}

// gitlabValues : StatefulSet Omnibus (config et données sur volumes), service HTTP et ingress gitlab.<domaine>.
func gitlabValues(req Request) map[string]any {
	host := req.Host("gitlab")
	annotations, tls := ingressTLS(req, host, "gitlab-tls")
	probe := func(path string, period, failures int64) map[string]any {
		return map[string]any{"enabled": true, "custom": true, "spec": map[string]any{
			"httpGet":          map[string]any{"path": path, "port": int64(80)},
			"periodSeconds":    period,
			"failureThreshold": failures,
		}}
	}
	secretEnv := func(name, key string) map[string]any {
		return map[string]any{"valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": name, "key": key}}}
	}
	claim := func(name, size, path string) map[string]any {
		return map[string]any{
			"name": name, "accessMode": "ReadWriteOnce", "size": size,
			"globalMounts": []any{map[string]any{"path": path}},
		}
	}
	return map[string]any{
		"controllers": map[string]any{"gitlab": map[string]any{
			"type": "statefulset",
			"statefulset": map[string]any{"volumeClaimTemplates": []any{
				claim("config", "1Gi", "/etc/gitlab"),
				claim("data", "20Gi", "/var/opt/gitlab"),
			}},
			"containers": map[string]any{"gitlab": map[string]any{
				"image": map[string]any{"repository": gitlabImage, "tag": gitlabImageTag},
				"env": map[string]any{
					"GITLAB_OMNIBUS_CONFIG": secretEnv("gitlab-omnibus", "config"),
					"GITLAB_ROOT_PASSWORD":  secretEnv("gitlab-root", "password"),
				},
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "1", "memory": "4Gi"},
					"limits":   map[string]any{"memory": "6Gi"},
				},
				"probes": map[string]any{
					// Premier démarrage : migrations de la base, jusqu'à 20 minutes.
					"startup":   probe("/-/readiness", 10, 120),
					"readiness": probe("/-/readiness", 15, 3),
					"liveness":  probe("/-/liveness", 30, 5),
				},
			}},
		}},
		"service": map[string]any{"gitlab": map[string]any{
			"controller": "gitlab",
			"ports":      map[string]any{"http": map[string]any{"port": int64(80)}},
		}},
		"ingress": map[string]any{"gitlab": map[string]any{
			"className":   "traefik",
			"annotations": annotations,
			"hosts": []any{map[string]any{"host": host, "paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix",
				"service": map[string]any{"identifier": "gitlab", "port": "http"},
			}}}},
			"tls": tls,
		}},
		"persistence": map[string]any{
			"logs": map[string]any{"type": "emptyDir", "globalMounts": []any{map[string]any{"path": "/var/log/gitlab"}}},
			"shm": map[string]any{
				"type": "emptyDir", "medium": "Memory", "sizeLimit": "256Mi",
				"globalMounts": []any{map[string]any{"path": "/dev/shm"}},
			},
		},
	}
}
