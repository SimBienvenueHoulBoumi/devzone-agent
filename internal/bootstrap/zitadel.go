package bootstrap

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// Comptes de Zitadel : noms fixes, mots de passe générés dans le cluster.
const (
	zitadelDBUser    = "zitadel"
	zitadelDBAdmin   = "postgres"
	zitadelAdminUser = "admin"
	zitadelFirstOrg  = "devzone"
	// cnpgClusterCRD : CRD installée par le module cloudnative-pg, attendue avant la base de Zitadel.
	cnpgClusterCRD = "clusters.postgresql.cnpg.io"
)

// zitadelPrepare applique namespace, secrets et base CloudNativePG avant l'Application de Zitadel.
// Les mots de passe sont relus s'ils existent : config.yaml est toujours cohérent avec la base.
func zitadelPrepare(ctx context.Context, in *Installer, req Request) error {
	ns := "zitadel"
	if err := in.cluster.EnsureNamespace(ctx, ns); err != nil {
		return err
	}
	app, err := in.ensureSecret(ctx, secretSpec{ns, "zitadel-db-app", "kubernetes.io/basic-auth", func() (map[string]string, error) {
		p, err := randomString(32)
		return map[string]string{"username": zitadelDBUser, "password": p}, err
	}})
	if err != nil {
		return err
	}
	super, err := in.ensureSecret(ctx, secretSpec{ns, "zitadel-db-superuser", "kubernetes.io/basic-auth", func() (map[string]string, error) {
		p, err := randomString(32)
		return map[string]string{"username": zitadelDBAdmin, "password": p}, err
	}})
	if err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{ns, "zitadel-masterkey", "Opaque", func() (map[string]string, error) {
		// Zitadel exige une clé maîtresse de 32 caractères exactement.
		k, err := randomString(32)
		return map[string]string{"masterkey": k}, err
	}}); err != nil {
		return err
	}
	admin, err := in.ensureSecret(ctx, secretSpec{ns, "zitadel-admin", "Opaque", func() (map[string]string, error) {
		p, err := strongPassword()
		return map[string]string{"username": zitadelAdminUser, "password": p}, err
	}})
	if err != nil {
		return err
	}
	config, err := zitadelConfig(req, app, super, admin)
	if err != nil {
		return err
	}
	if _, err := in.ensureSecret(ctx, secretSpec{ns, "zitadel-config", "Opaque", fixed(map[string]string{"config.yaml": config})}); err != nil {
		return err
	}
	if err := in.waitCRDs(ctx, []string{cnpgClusterCRD}, dependencyWait); err != nil {
		return err
	}
	return in.applyCR(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": "zitadel-db", "namespace": ns},
		"spec": map[string]any{
			// Image épinglée (versions.yaml) : connue du paquet hors ligne, réécrite vers son registre local.
			"imageName":             req.Image(PinnedImage("postgresql")),
			"instances":             int64(1),
			"storage":               map[string]any{"size": "5Gi"},
			"resources":             memoryBounds("256Mi", "1Gi"),
			"postgresql":            singleInstance(),
			"priorityClassName":     PriorityPlatform,
			"enableSuperuserAccess": true,
			"superuserSecret":       map[string]any{"name": "zitadel-db-superuser"},
			"bootstrap": map[string]any{"initdb": map[string]any{
				"database": "zitadel",
				"owner":    zitadelDBUser,
				"secret":   map[string]any{"name": "zitadel-db-app"},
			}},
		},
	}})
}

// zitadelConfig rend config.yaml (connexion à la base et premier compte), comme le rôle identity.
func zitadelConfig(req Request, app, super, admin map[string]string) (string, error) {
	cfg := map[string]any{
		"Database": map[string]any{"Postgres": map[string]any{
			"Host":         "zitadel-db-rw.zitadel.svc.cluster.local",
			"Port":         5432,
			"Database":     "zitadel",
			"MaxOpenConns": 20,
			"MaxIdleConns": 10,
			"User": map[string]any{
				"Username": app["username"], "Password": app["password"], "SSL": map[string]any{"Mode": "require"},
			},
			"Admin": map[string]any{
				"Username": super["username"], "Password": super["password"], "SSL": map[string]any{"Mode": "require"},
			},
		}},
		// Pourquoi : ouverte par défaut, l'inscription laisserait quiconque atteint la page créer un compte. Lu à la seule
		// création : un administrateur qui la rouvre dans Zitadel garde son choix.
		"DefaultInstance": map[string]any{"LoginPolicy": map[string]any{"AllowRegister": false}},
		"FirstInstance": map[string]any{"Org": map[string]any{
			"Name": zitadelFirstOrg,
			"Human": map[string]any{
				"UserName":               admin["username"],
				"FirstName":              "Admin",
				"LastName":               "devzone",
				"Email":                  map[string]any{"Address": "admin@" + req.Domain, "Verified": true},
				"Password":               admin["password"],
				"PasswordChangeRequired": false,
			},
		}},
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("zitadel config: %w", err)
	}
	return string(out), nil
}

// zitadelValues : domaine externe, TLS terminé par Traefik, ingress de l'API/console et de la page de connexion.
func zitadelValues(req Request) map[string]any {
	host := req.Host("zitadel")
	annotations, tls := ingressTLS(req, host, "zitadel-tls")
	login, loginTLS := ingressTLS(req, host, "zitadel-tls")
	return map[string]any{
		// Mémoire mesurée au repos : 160 et 130 Mio. Sous pression, le kubelet chasse d'abord les pods au-dessus de leur
		// demande : sans elle, la connexion tombait la première. Le chart n'a pas de réglage pour la priorité.
		"resources": memoryBounds("256Mi", "1Gi"),
		"zitadel": map[string]any{
			"masterkeySecretName": "zitadel-masterkey",
			"configSecretName":    "zitadel-config",
			"configSecretKey":     "config.yaml",
			"configmapConfig": map[string]any{
				"ExternalDomain": host,
				"ExternalPort":   int64(443),
				"ExternalSecure": true,
				"TLS":            map[string]any{"Enabled": false},
			},
		},
		"ingress": map[string]any{
			"enabled": true, "className": IngressClass, "annotations": annotations, "tls": tls,
			"hosts": []any{map[string]any{"host": host, "paths": []any{map[string]any{"path": "/", "pathType": "Prefix"}}}},
		},
		"login": map[string]any{"resources": memoryBounds("192Mi", "512Mi"), "ingress": map[string]any{
			"enabled": true, "className": IngressClass, "annotations": login, "tls": loginTLS,
			"hosts": []any{map[string]any{"host": host, "paths": []any{map[string]any{"path": "/ui/v2/login", "pathType": "Prefix"}}}},
		}},
	}
}

// ingressTLS : annotation de l'émetteur et bloc TLS quand la demande en choisit un ; vides sinon
// (Traefik sert alors son certificat par défaut).
func ingressTLS(req Request, host, secret string) (map[string]any, []any) {
	issuer := req.TLSIssuer()
	if issuer == "" {
		return map[string]any{}, []any{}
	}
	return map[string]any{"cert-manager.io/cluster-issuer": issuer},
		[]any{map[string]any{"hosts": []any{host}, "secretName": secret}}
}
