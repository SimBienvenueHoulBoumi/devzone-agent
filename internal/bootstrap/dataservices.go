package bootstrap

import (
	"context"
	"fmt"
	"maps"
)

// Bases de données et files de messages des applications : image officielle, une instance, un volume, un mot de passe
// généré dans le cluster. Jointes depuis le cluster seulement ; les pages web passent par la connexion de la plateforme.

const (
	// accessSecret : compte de chaque service (clés username et password), dans son namespace.
	accessSecret = "access"
	// dataServiceRepo et dataServiceChart : chart générique, le même que celui de GitLab.
	dataServiceRepo, dataServiceChart = "https://bjw-s-labs.github.io/helm-charts", "app-template"
	// dataVolume : place demandée pour les données d'un service.
	dataVolume = "8Gi"

	// postgresqlCluster : base CloudNativePG du service, dans le namespace du même nom.
	postgresqlCluster = "devzone-postgresql"

	// kafkaLocalPort : accès à Kafka depuis la machine de l'utilisateur. Pourquoi un port à part : Kafka donne à ses
	// clients l'adresse à rappeler, et celle du cluster n'existe pas hors de lui.
	kafkaLocalPort = 9095
	// kafkaClusterID : identifiant KRaft, écrit dans le volume au premier démarrage ; il ne doit plus changer.
	kafkaClusterID = "MkU3OEVBNTcwNTJENDM2Qk"
	// kafkaJAAS : clé du Secret qui porte les comptes de Kafka dans son propre format.
	kafkaJAAS = "jaas"
)

// dataServiceUsers : compte d'administration de chaque service, tel que son image le crée.
var dataServiceUsers = map[string]string{
	"postgresql": "app", "mysql": "root", "mongodb": "root", "rabbitmq": "admin", "kafka": "admin",
}

// Rôles qui ouvrent les pages web ; donnés et retirés dans la console.
var dataServiceRoles = map[string]serviceRole{
	"rabbitmq": {"rabbitmq-user", "RabbitMQ"},
	"kafka":    {"kafka-user", "Kafka"},
}

// dataServicePrepare crée le namespace et le compte du service, puis relance sa base si un retrait l'avait arrêtée.
func dataServicePrepare(name string) func(context.Context, *Installer, Request) error {
	return func(ctx context.Context, in *Installer, req Request) error {
		if err := in.cluster.EnsureNamespace(ctx, name); err != nil {
			return err
		}
		typ := "Opaque"
		if name == "postgresql" {
			// Type attendu par CloudNativePG.
			typ = "kubernetes.io/basic-auth"
		}
		if _, err := in.ensureSecret(ctx, secretSpec{name, accessSecret, typ, func() (map[string]string, error) {
			p, err := strongPassword()
			out := map[string]string{"username": dataServiceUsers[name], "password": p}
			if name == "kafka" {
				out[kafkaJAAS] = fmt.Sprintf("org.apache.kafka.common.security.plain.PlainLoginModule required user_%s=%q;", dataServiceUsers[name], p)
			}
			return out, err
		}}); err != nil {
			return err
		}
		if db, ok := serviceDatabases[name]; ok {
			return in.cluster.HibernateDatabase(ctx, name, db, false)
		}
		if role, ok := dataServiceRoles[name]; ok {
			return in.publishPage(ctx, req, name, role)
		}
		return nil
	}
}

// publishPage publie la page web d'un service derrière la connexion de la plateforme. Sans elle, la page n'a pas
// d'adresse : celle de Kafka n'a pas de mot de passe.
func (in *Installer) publishPage(ctx context.Context, req Request, name string, role serviceRole) error {
	if !req.hasSSO() || req.TLSIssuer() == "" {
		return nil
	}
	if err := in.ensureServiceRoles(ctx, req, role); err != nil {
		if ctx.Err() != nil {
			return err
		}
		source, found, readErr := in.cluster.ApplicationSource(ctx, ApplicationName(Module{Name: name}))
		if readErr != nil {
			return readErr
		}
		if found && signsIn(source, req) {
			return fmt.Errorf("%w: %v", errKeepInstalled, err)
		}
		in.warn(name, "single sign-on not set up, its web page is not published: "+err.Error())
		return nil
	}
	in.override(name, func(r Request) map[string]any { return dataServiceValues(name, r, true) })
	return nil
}

// dataService : ce qui distingue un service des autres dans le chart générique.
type dataService struct {
	// port des clients ; page : port de la page web, 0 sans page. local : port de plus, pour la machine de l'utilisateur.
	port, page, local int64
	// uid : utilisateur de l'image, propriétaire des données.
	uid             int64
	path            string
	request, limit  string
	args            []any
	env             map[string]any
	title, describe string
}

// dataServices : mémoire demandée mesurée au repos, données comprises ; la limite laisse travailler une application.
func dataServices(name string) dataService {
	user, password := map[string]any{"valueFrom": secretKey(accessSecret, "username")}, map[string]any{"valueFrom": secretKey(accessSecret, "password")}
	switch name {
	case "mysql":
		return dataService{port: 3306, uid: 999, path: "/var/lib/mysql", request: "256Mi", limit: "1Gi",
			// Statistiques internes : 200 Mo pour des mesures que personne ne lit ici.
			args: []any{"--performance-schema=OFF"},
			env:  map[string]any{"MYSQL_ROOT_PASSWORD": password, "MYSQL_DATABASE": "app"}}
	case "mongodb":
		return dataService{port: 27017, uid: 999, path: "/data/db", request: "256Mi", limit: "1Gi",
			// Par défaut, le cache prend la moitié de la mémoire permise.
			args: []any{"--wiredTigerCacheSizeGB", "0.25"},
			env:  map[string]any{"MONGO_INITDB_ROOT_USERNAME": user, "MONGO_INITDB_ROOT_PASSWORD": password}}
	case "rabbitmq":
		return dataService{port: 5672, page: 15672, uid: 999, path: "/var/lib/rabbitmq", request: "192Mi", limit: "768Mi",
			title: "RabbitMQ", describe: "Message queues",
			env: map[string]any{"RABBITMQ_DEFAULT_USER": user, "RABBITMQ_DEFAULT_PASS": password,
				// Les données sont rangées sous le nom du nœud : il ne doit pas suivre celui du pod.
				"RABBITMQ_NODENAME": "rabbit@localhost"}}
	case "kafka":
		return dataService{port: 9092, page: 8080, local: kafkaLocalPort, uid: 1000, path: "/var/lib/kafka/data", request: "448Mi", limit: "1Gi",
			title: "Kafka", describe: "Topics and messages",
			env: kafkaEnv()}
	}
	panic("no data service " + name)
}

// kafkaEnv : un seul nœud en mode KRaft (sans ZooKeeper), à la fois contrôleur et courtier. CLIENT et LOCAL demandent
// le mot de passe ; PAGE, sans mot de passe, n'écoute que dans le pod, pour la page web.
func kafkaEnv() map[string]any {
	return map[string]any{
		"CLUSTER_ID":                      kafkaClusterID,
		"KAFKA_NODE_ID":                   "1",
		"KAFKA_PROCESS_ROLES":             "broker,controller",
		"KAFKA_CONTROLLER_QUORUM_VOTERS":  "1@localhost:9093",
		"KAFKA_CONTROLLER_LISTENER_NAMES": "CONTROLLER",
		"KAFKA_LISTENERS":                 fmt.Sprintf("CLIENT://:9092,LOCAL://:%d,PAGE://127.0.0.1:9094,CONTROLLER://127.0.0.1:9093", kafkaLocalPort),
		"KAFKA_ADVERTISED_LISTENERS": fmt.Sprintf("CLIENT://%s:9092,LOCAL://localhost:%d,PAGE://localhost:9094",
			dataServiceHost("kafka"), kafkaLocalPort),
		"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":              "CLIENT:SASL_PLAINTEXT,LOCAL:SASL_PLAINTEXT,PAGE:PLAINTEXT,CONTROLLER:PLAINTEXT",
		"KAFKA_INTER_BROKER_LISTENER_NAME":                  "PAGE",
		"KAFKA_SASL_ENABLED_MECHANISMS":                     "PLAIN",
		"KAFKA_LISTENER_NAME_CLIENT_PLAIN_SASL_JAAS_CONFIG": map[string]any{"valueFrom": secretKey(accessSecret, kafkaJAAS)},
		"KAFKA_LISTENER_NAME_LOCAL_PLAIN_SASL_JAAS_CONFIG":  map[string]any{"valueFrom": secretKey(accessSecret, kafkaJAAS)},
		// Une seule copie de chaque message : il n'y a qu'un nœud.
		"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":         "1",
		"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR": "1",
		"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":            "1",
		"KAFKA_LOG_DIRS":                                 "/var/lib/kafka/data",
		"KAFKA_HEAP_OPTS":                                "-Xms256m -Xmx512m",
	}
}

// dataServiceHost : adresse interne d'un service.
func dataServiceHost(name string) string {
	return fmt.Sprintf("devzone-%s.%s.svc.cluster.local", name, name)
}

// dataServiceValuesOf : valeurs du catalogue, sans page publiée.
func dataServiceValuesOf(name string) func(Request) map[string]any {
	return func(req Request) map[string]any { return dataServiceValues(name, req, false) }
}

// dataServiceValues : valeurs du chart générique ; published : la page web a une adresse, derrière la connexion.
func dataServiceValues(name string, req Request, published bool) map[string]any {
	s := dataServices(name)
	locked := map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []any{"ALL"}}}
	probe := func(action map[string]any, period, failures int64) map[string]any {
		spec := maps.Clone(action)
		spec["periodSeconds"], spec["failureThreshold"] = period, failures
		return map[string]any{"enabled": true, "custom": true, "spec": spec}
	}
	open := map[string]any{"tcpSocket": map[string]any{"port": s.port}}
	main := map[string]any{
		"image":           map[string]any{"repository": appImage(name), "tag": req.tag(name)},
		"env":             s.env,
		"resources":       memoryBounds(s.request, s.limit),
		"securityContext": locked,
		"probes": map[string]any{
			// Premier démarrage : création des fichiers, jusqu'à 10 minutes sur un disque lent.
			"startup": probe(open, 5, 120), "readiness": probe(open, 10, 3), "liveness": probe(open, 30, 5),
		},
	}
	if s.args != nil {
		main["args"] = s.args
	}
	containers := map[string]any{name: main}
	if name == "kafka" {
		containers["page"] = kafkaPage(req, locked, probe)
	}
	ports := map[string]any{"client": map[string]any{"port": s.port, "primary": true, "protocol": "TCP"}}
	clients := []any{map[string]any{"port": s.port, "protocol": "TCP"}}
	if s.local != 0 {
		// Joint par « kubectl port-forward », que la règle réseau ne concerne pas.
		ports["local"] = map[string]any{"port": s.local, "protocol": "TCP"}
	}
	rules := []any{map[string]any{"from": []any{map[string]any{"namespaceSelector": map[string]any{}}}, "ports": clients}}
	if s.page != 0 {
		ports["page"] = map[string]any{"port": s.page, "protocol": "HTTP"}
		rules = append(rules, map[string]any{
			"from": []any{map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{
				"kubernetes.io/metadata.name": traefikNamespace,
			}}}},
			"ports": []any{map[string]any{"port": s.page, "protocol": "TCP"}},
		})
	}
	values := map[string]any{
		"defaultPodOptions": map[string]any{
			"automountServiceAccountToken": false,
			// Kafka prendrait pour des réglages les variables KAFKA_… que Kubernetes tire du nom du Service.
			"enableServiceLinks": false,
			"securityContext": map[string]any{
				"runAsNonRoot": true, "runAsUser": s.uid, "runAsGroup": s.uid, "fsGroup": s.uid,
				"fsGroupChangePolicy": "OnRootMismatch",
				"seccompProfile":      map[string]any{"type": "RuntimeDefault"},
			},
		},
		"controllers": map[string]any{name: map[string]any{
			"type": "statefulset",
			"statefulset": map[string]any{"volumeClaimTemplates": []any{map[string]any{
				"name": "data", "accessMode": "ReadWriteOnce", "size": dataVolume,
				// Dans le conteneur du service seulement : la page de Kafka n'a pas à lire ses données.
				"advancedMounts": map[string]any{name: []any{map[string]any{"path": s.path}}},
			}}},
			"containers": containers,
		}},
		"service": map[string]any{name: map[string]any{"controller": name, "ports": ports}},
		"networkpolicies": map[string]any{name: map[string]any{
			"controller": name, "policyTypes": []any{"Ingress"}, "rules": map[string]any{"ingress": rules},
		}},
	}
	if published {
		host := req.Host(name)
		annotations, tls := ingressTLS(req, host, name+"-tls")
		portalLink(annotations, s.title, s.describe, dataServiceRoles[name].Key)
		annotations["traefik.ingress.kubernetes.io/router.middlewares"] = req.roleMiddlewareRef(dataServiceRoles[name])
		values["ingress"] = map[string]any{name: map[string]any{
			"className": IngressClass, "annotations": annotations, "tls": tls,
			"hosts": []any{map[string]any{"host": host, "paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix", "service": map[string]any{"identifier": name, "port": "page"},
			}}}},
		}}
	}
	return values
}

// kafkaPage : Kafbat UI, dans le pod de Kafka pour dormir avec lui. Sans sonde de disponibilité : une page en panne ne
// doit pas couper les applications de Kafka.
func kafkaPage(req Request, locked map[string]any, probe func(map[string]any, int64, int64) map[string]any) map[string]any {
	health := map[string]any{"httpGet": map[string]any{"path": "/actuator/health", "port": int64(8080)}}
	repository, tag := splitImage(PinnedImage("kafka-ui"))
	return map[string]any{
		"image": map[string]any{"repository": repository, "tag": tag},
		"env": map[string]any{
			"KAFKA_CLUSTERS_0_NAME": "devzone", "KAFKA_CLUSTERS_0_BOOTSTRAPSERVERS": "localhost:9094", "JAVA_OPTS": "-Xmx256m",
		},
		"resources": memoryBounds("320Mi", "640Mi"), "securityContext": locked,
		"probes": map[string]any{
			"startup": probe(health, 5, 120), "liveness": probe(health, 30, 5), "readiness": map[string]any{"enabled": false},
		},
	}
}

// postgresqlValues : une base CloudNativePG, l'opérateur de la plateforme, posée par le même chart que les autres.
func postgresqlValues(req Request) map[string]any {
	return map[string]any{"rawResources": map[string]any{"postgresql": map[string]any{
		"forceRename": postgresqlCluster,
		"manifest": map[string]any{
			"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
			"metadata": map[string]any{"annotations": map[string]any{
				// Delete et Prune : l'opérateur efface les volumes avec la base, qu'un retrait doit garder.
				"argocd.argoproj.io/sync-options": "Delete=false,Prune=false,SkipDryRunOnMissingResource=true",
			}},
			"spec": map[string]any{
				"imageName":  req.Image(appImage("postgresql") + ":" + req.tag("postgresql")),
				"instances":  int64(1),
				"storage":    map[string]any{"size": dataVolume},
				"resources":  memoryBounds("128Mi", "1Gi"),
				"postgresql": singleInstance(),
				"bootstrap": map[string]any{"initdb": map[string]any{
					"database": "app", "owner": dataServiceUsers["postgresql"],
					"secret": map[string]any{"name": accessSecret},
					// Une application de plus demande une base de plus.
					"postInitSQL": []any{"ALTER ROLE " + dataServiceUsers["postgresql"] + " CREATEDB"},
				}},
			},
		},
	}}}
}

// Connection : comment une application joint un service. Aucun mot de passe : {password} tient sa place.
type Connection struct {
	Host string `json:"host"`
	Port int64  `json:"port"`
	// Service et LocalPort : Service à joindre par « kubectl port-forward », et port à transférer.
	Service   string `json:"service"`
	LocalPort int64  `json:"localPort"`
	Username  string `json:"username"`
	// PasswordKey : clé du mot de passe dans le Secret du module.
	PasswordKey string `json:"passwordKey"`
	Database    string `json:"database,omitempty"`
	// Variables d'environnement d'une application ; {host}, {port} et {password} y sont remplacés par la console.
	Env []EnvVar `json:"env"`
}

// EnvVar : variable d'environnement proposée.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// connectionOf décrit l'accès à un service ; nil s'il ne se joint pas par un protocole à lui.
func connectionOf(name string) *Connection {
	user, ok := dataServiceUsers[name]
	if !ok {
		return nil
	}
	c := &Connection{Host: dataServiceHost(name), Service: "devzone-" + name, Username: user, PasswordKey: "password"}
	switch name {
	case "postgresql":
		// Service que l'opérateur tient sur l'instance qui accepte les écritures.
		c.Service, c.Port, c.Database = postgresqlCluster+"-rw", 5432, "app"
		c.Host = c.Service + ".postgresql.svc.cluster.local"
		c.Env = []EnvVar{{"DATABASE_URL", "postgresql://" + user + ":{password}@{host}:{port}/app"}}
	case "mysql":
		c.Port, c.Database = 3306, "app"
		c.Env = []EnvVar{{"DATABASE_URL", "mysql://" + user + ":{password}@{host}:{port}/app"}}
	case "mongodb":
		c.Port = 27017
		c.Env = []EnvVar{{"MONGODB_URI", "mongodb://" + user + ":{password}@{host}:{port}/?authSource=admin&directConnection=true"}}
	case "rabbitmq":
		c.Port = 5672
		c.Env = []EnvVar{{"AMQP_URL", "amqp://" + user + ":{password}@{host}:{port}/"}}
	case "kafka":
		c.Port = 9092
		c.Env = []EnvVar{
			{"KAFKA_BOOTSTRAP_SERVERS", "{host}:{port}"}, {"KAFKA_SECURITY_PROTOCOL", "SASL_PLAINTEXT"},
			{"KAFKA_SASL_MECHANISM", "PLAIN"}, {"KAFKA_SASL_USERNAME", user}, {"KAFKA_SASL_PASSWORD", "{password}"},
		}
	}
	c.LocalPort = c.Port
	if name == "kafka" {
		c.LocalPort = kafkaLocalPort
	}
	return c
}
