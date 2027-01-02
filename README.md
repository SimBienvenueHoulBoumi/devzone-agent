# devzone-agent

Agent devzone, installé dans le cluster du client. Il se connecte à la
plateforme par une **connexion sortante** (TLS) pour remonter l'état du cluster
(version de Kubernetes, nœuds prêts) et répondre aux **instructions signées**
d'audit. Le cluster n'ouvre aucun port vers l'extérieur.

Ce dépôt couvre les **phases 1 et 2** : enregistrement, liaison, vérification
Ed25519 des instructions et collecte de l'inventaire brut pour l'audit, ainsi que
le **bootstrap du socle** sur accord explicite du propriétaire du cluster (voir
[Socle](#socle-opt-in)).

## Fonctionnement

1. **Enregistrement** : au démarrage, si le Secret `devzone-agent` ne contient
   pas encore `agentToken`, l'agent envoie le jeton d'enregistrement (obtenu
   dans la console, valable une heure, à usage unique) à
   `POST /api/agents/register`. La plateforme répond `clusterId`, `agentToken`
   et `signingPublicKey` (clé publique Ed25519, base64url). L'agent range ces
   trois valeurs dans le Secret et efface `registrationToken` dans le même
   `Update`. Une réponse sans clé publique valide est refusée.
2. **Liaison** : l'agent ouvre un WebSocket sortant vers `/api/agents/connect`,
   avec `Authorization: Bearer <agentToken>`, et envoie un battement toutes les
   15 s (`type`, `kubeVersion`, `nodes`, `agentVersion`, `profile`), toutes les 3 s pendant qu'un
   service s'installe, démarre, se met à jour ou se retire, et aussitôt après une instruction. En cas de coupure, il
   se reconnecte avec un délai croissant : 1 s, 2 s, 4 s… plafonné à 60 s. Le
   délai repart de 1 s après une session réussie.
   **Profil du cluster** (dès le premier battement, relu toutes les 10 min au plus) :
   distribution (minikube, Docker Desktop, kind, k3s, rke2, EKS, GKE, AKS ou `unknown`),
   architectures, CPU et mémoire allouables au total, classes de stockage (celle par défaut),
   classes d'ingress, et outils déjà présents (Argo CD, cert-manager, Traefik) d'après les
   groupes d'API. La console s'en sert pour préparer le socle. Un profil illisible n'empêche
   pas le battement : le dernier connu est renvoyé.
3. **Instructions signées** : la plateforme peut envoyer
   `{"type":"instruction", "id", "action":"inventory", "nonce", "issuedAt",
   "expiresAt", "signature"}`. L'agent vérifie la signature Ed25519 sur
   `id\naction\nnonce\nissuedAt\nexpiresAt` (un saut de ligne entre chaque
   champ, dates RFC 3339), refuse une action hors liste fermée, une validité
   supérieure à 60 s, une instruction expirée ou un nonce déjà vu. Aucune
   commande arbitraire n'est exécutée.
4. **Inventaire** : pour `inventory`, l'agent collecte en lecture seule
   namespaces, déploiements, pods (conteneurs et `initContainers` : image,
   `securityContext`, limites CPU et mémoire), Ingress (hôtes TLS), métriques
   `metrics.k8s.io` (nœuds et pods, si metrics-server répond) et événements,
   puis répond
   `{"type":"inventory","nonce":"<celui de l'instruction>","inventory":{…}}`.
   La plateforme valide et calcule elle-même les contrôles ; l'agent ne juge
   rien. Les métriques indisponibles sont omises sans faire échouer l'inventaire.
5. **Journaux** : JSON sur la sortie standard. Aucun jeton ni clé privée n'y figure.

Une erreur transitoire à l'enregistrement (réseau, Secret injoignable) est
réessayée. Un refus de la plateforme (401), un jeton absent ou une clé publique
invalide arrêtent l'agent. Un Secret de phase 1 déjà enregistré sans
`signingPublicKey` continue d'envoyer des battements mais refuse les
instructions avec un avertissement ; il faut le ré-enregistrer pour activer
l'audit.

## Socle (opt-in)

Le propriétaire du cluster peut autoriser la console à installer le socle devzone,
en installant l'agent avec `devzonectl agent install --allow-bootstrap`, qui applique
`deploy/devzone-installer.yaml` : un compte `devzone-installer` (cluster-admin) que
l'agent, et lui seul, peut impersonner. Sans ce manifeste, rien ne peut être écrit.

- **Instruction `bootstrap`** : signée comme les autres, ses paramètres
  (`modules=traefik,harbor`) sont inclus dans la signature (dernière ligne). L'agent
  répond `{"type":"bootstrap","nonce","accepted"}` ou un refus : `not_allowed`
  (pas d'opt-in), `invalid_modules` (hors catalogue), `busy` (installation en cours),
  `domain_locked` (les services en place ont un autre domaine : ils changeraient tous d'adresse).
- **Instruction `upgrade`** : paramètre signé `version=vX.Y.Z` ; l'agent change seulement le tag de sa propre image
  (même registre, paquet hors ligne compris) et redémarre. Droits : `get` et `patch` sur le seul déploiement
  `devzone-agent`. Refus : `invalid_version`, `failed`. Une mise à jour ne se lance que depuis la console.
- **Instruction `remove-module`** : `module=gitlab` supprime l'Application `devzone-gitlab` ; le finalizer d'Argo CD
  retire les ressources du module, et la base de GitLab est arrêtée. Volumes, base et secrets restent : une nouvelle
  installation les reprend. `module=gitlab;data=erase` efface ensuite le namespace du service, définitivement ; possible
  pour GitLab, Nexus et les métriques seulement, et repris après un redémarrage de l'agent. Mêmes refus que
  `bootstrap`, plus `not_erasable` (le namespace contient autre chose) ; une Application déjà absente est acceptée.
- **Réglages des services** : toutes les 10 minutes, l'agent prépare de nouveau GitLab, Nexus et les métriques avec le
  code de leur installation et remet ce qui manque ou a changé (identifiants de connexion, routes, adresse de Traefik).
  Jamais une autre version, jamais un secret dont dépendent les données ; arrêt après trois corrections en une heure.
- **Instruction `update`** : `module=gitlab;to=new` met GitLab, Nexus ou les métriques à la plus récente des versions
  essayées, `to=19.7.0` à l'une d'elles (toute autre est refusée) ;
  `to=previous` revient à celle d'avant. Étapes, reprises après un redémarrage de l'agent : arrêt du service et de sa
  base, copie de ses volumes dans le volume `devzone-copy` du même namespace (place vérifiée avant, une seule copie
  gardée), nouvelle version, attente d'un service sain. Copie en échec : rien n'est mis à jour et le service repart
  comme il était. Le retour remet la copie : ce qui a été écrit depuis la mise à jour est perdu. Une installation du
  socle ne change jamais la version d'un service en place. Refus : `not_allowed`, `invalid_modules`, `not_installed`,
  `asleep`, `no_version`, `busy`, `failed`. Les messages de vie portent `version`, `available`, `choices`, `security`
  (faille publiée corrigée, `fixed` de `versions.yaml`), `update` et `previous`.
- **Versions essayées** : `tried` de `versions.yaml`. À chaque changement sur `main` (augmenter `revision`), le workflow
  `services` signe la liste et la publie ; les agents en place la lisent une fois par jour et proposent ces versions sans
  être mis à jour. Ils n'acceptent que la signature de ce workflow, jamais une liste plus ancienne, et n'y lisent que des
  numéros de version : images et réglages restent dans l'agent. `--no-update-check` coupe cette lecture ; un paquet hors
  ligne ne propose que ses propres versions.
- **Instruction `standby`** : `module=gitlab;state=asleep` arrête GitLab ou Nexus et libère sa mémoire, `state=awake`
  le relance. Rien n'est supprimé. L'agent met son StatefulSet à 0 réplique ; son Application Argo CD porte
  l'annotation `devzone.dev/asleep` et ignore ce nombre : ni Argo CD ni une autre installation ne le relancent. La base de GitLab reste allumée.
  Refus : `not_allowed`, `invalid_modules`, `not_installed`, `busy`, `failed`. Les messages de vie portent `asleep` et
  `canSleep` pour chaque module.
- **Instruction `settings`** : `module=gitlab;idle=7200;economy=on` règle la mémoire d'un service, gardée dans le
  ConfigMap `argocd/devzone-service-settings` : ni un redémarrage ni une mise à jour ne la perdent.
  `idle` endort GitLab ou Nexus après ce nombre de secondes sans visite (900 à 604800, `0` : jamais) ;
  les visites sont celles que compte Traefik, et un service qui calcule (plus de 300m de CPU) ne dort pas. Un compteur
  illisible vaut une visite. `economy=on` fait tourner GitLab avec moins de processus ; il redémarre.
  `idle=auto;economy=auto` rend le service à la gestion automatique.
  Refus : ceux de `standby`. Les messages de vie portent `memory`, `idleSince`, `idleAfter`, `economy`, `canEconomize`, `automatic`.
- **Gestion automatique de la mémoire** : active sans rien régler, pour chaque service que personne n'a réglé. Sans visite
  ni travail, il dort après 30 minutes, ou 15 dès que la mémoire du cluster dépasse la limite (70 % de l'allouable) :
  un service par minute, le plus gourmand d'abord. Quand un service endormi est ouvert et que la limite serait dépassée, un
  autre, inutilisé depuis 5 minutes, lui laisse aussitôt la place. GitLab passe en mode économe pendant sa veille, sans être coupé pour
  cela. L'instruction `settings` avec `memory=off;limit=80` l'arrête ou change la limite (50 à 95). Un réglage choisi pour
  un service, « jamais » compris, passe toujours avant. Les messages de vie portent `memory` : `automatic`, `limit`,
  `used`, `total`.
- **Cache des pods** : il compte comme mémoire utilisée alors que le noyau peut le relire. La gestion automatique le libère
  aux trois quarts quelques minutes après un retrait ou une veille, et dès que la limite est dépassée, avant d'endormir un
  service plus tôt que prévu ; au plus une fois toutes les 10 minutes. Un Job d'une seconde (`agent free-cache`, root sans
  privilège, `/sys/fs/cgroup` seul) écrit dans `memory.reclaim` : cgroup v2 et noyau 5.19 au moins, une seule machine.
  Ailleurs, l'agent le journalise une fois et continue sans. La mémoire des programmes n'est pas touchée, et la machine
  virtuelle ne rend rien à l'ordinateur.
- **Veille demandée par un administrateur** : elle dure jusqu'à son réveil depuis la console ; une visite montre une page
  qui le dit, sans rien relancer. Seule la veille automatique (annotation `devzone.dev/wakes-on-visit`) finit à la visite.
- **Réveil à la visite** : pendant une veille automatique, l'agent répond à la place du service (route `devzone-wake-<module>`, page
  d'attente, statut 503) et le relance dès qu'une page est ouverte ou qu'un client comme git ou npm appelle. Les appels
  d'un onglet resté ouvert ne le réveillent pas, ni une surveillance en `HEAD`, qui ne compte pas comme une visite. La première commande git ou npm échoue : la relancer ensuite.
- **Nouveau service facultatif** : il dit comment sa mémoire est gérée, dans `standbyWorkloads` s'il peut dormir ou dans
  `alwaysOn` avec la raison ; un test le vérifie.
- **Instruction `repair`** : une réparation d'une liste fermée, qui ne supprime rien :
  `kind=restart;namespace=gitlab;workload=StatefulSet/devzone-gitlab` (redémarrage progressif) ou
  `kind=resync;module=gitlab` (retour à la configuration par Argo CD, sans suppression). Cibles : les charges des
  modules installés par devzone et la console. Deux actions attendent l'accord d'un membre, sur une liste fermée :
  `kind=rollback` (console seulement : version précédente gardée par le cluster) et `kind=set-memory` (GitLab jusqu'à
  12 Gio, console jusqu'à 1 Gio : limite relevée de moitié, jamais au-delà des trois quarts de la plus grande machine).
  L'agent calcule lui-même la version et la limite. Refus propres : `no_previous_version`, `no_memory_limit`,
  `limit_reached`. Une mise à jour de la plateforme rétablit la version et la limite déclarées. Le pod en panne d'un
  StatefulSet est supprimé pour que Kubernetes le recrée ; ses volumes restent. Refus : `not_allowed` (pas d'opt-in), `unsupported`, `invalid_target`,
  `protected` (base de données, `kube-system`, `argocd`, annotation `devzone.sentinel/repair=false`), `busy` (déjà en
  cours), `failed`. L'issue vérifiée (`running`, `repaired`, `not_repaired` et sa raison) suit dans les messages de vie
  (`repairs`), gardée une heure ; `repairKinds` y annonce ce que l'agent sait faire.
- **Installation** : namespace `argocd`, CRD d'Argo CD (attente de leur
  établissement), reste d'Argo CD depuis `internal/bootstrap/manifests/argocd.yaml`
  (chart argo-cd épinglé, empreinte vérifiée, rendu par `tools/render-argocd.sh`),
  puis une Application Argo CD par module. Argo CD déploie ensuite les modules en
  GitOps, synchronisation automatique.
- **Catalogue fermé** (`internal/bootstrap/catalog.go`) : traefik, cert-manager,
  cloudnative-pg, kyverno, harbor, zitadel, sso, nexus, monitoring, gitlab, postgresql, mysql, mongodb, rabbitmq, kafka, devzone-org-operator ; charts aux versions
  éprouvées par la plateforme (Nexus CE : chart communautaire `stevehipwell/nexus3`, le
  chart officiel imposant la licence Pro ; monitoring : `kube-prometheus-stack` de la
  communauté Prometheus, sans Alertmanager ni composants du plan de contrôle injoignables
  sur un cluster de développement ; gitlab : image Omnibus officielle `gitlab/gitlab-ce`
  par le chart générique `app-template` (bjw-s), le chart officiel `gitlab/gitlab` exigeant
  depuis sa version 10 Redis et un stockage S3 externes ; devzone-org-operator : manifestes kustomize
  `config/default` du dépôt public au tag épinglé, image `ghcr.io/…/devzone-org-operator/operator`
  du même tag, sans chart ; sso : chart officiel `oauth2-proxy`, connexion par Zitadel). Une instruction ne choisit que parmi ces noms :
  ni dépôt, ni chart, ni valeur ne viennent de la plateforme.
- **Domaine et émetteur** : `modules=…;domain=devzone.example.org;issuer=selfsigned`
  (les deux clés sont facultatives, une seule ligne signée). Zitadel, Nexus,
  monitoring et gitlab exigent un domaine (`zitadel.<domaine>`, `nexus.<domaine>`, Grafana sous
  `grafana.<domaine>`) ; `issuer=selfsigned`
  crée une CA autosignée (`cert-manager/devzone-ca`, 10 ans) et le ClusterIssuer
  `devzone-selfsigned` qui signe avec elle, et active le TLS des ingress (exige
  cert-manager). Dépendances : zitadel ← traefik, cloudnative-pg ; nexus, monitoring ← traefik ;
  gitlab ← traefik, cloudnative-pg ; devzone-org-operator ← zitadel (son hôte sert d'en-tête Host vers l'API interne) ;
  sso ← traefik, cert-manager, zitadel, avec un domaine et `issuer=selfsigned` (oauth2-proxy vérifie Zitadel avec
  la CA de son propre certificat).
  Une dépendance absente de la demande, un domaine invalide ou une clé inconnue
  donnent `invalid_modules`. Les modules s'installent dans l'ordre du catalogue.
- **Supervision (facultative)** : `monitoring` installe Prometheus, Alertmanager et Grafana. Alertmanager n'a ni adresse
  publique ni destinataire : la console lit ses alertes en cours. Avec une connexion de plateforme (sso, ou celle
  adoptée) et un émetteur, Grafana s'ouvre sans autre mot de passe pour les porteurs du rôle `grafana-user`, donné dans
  la console ; un `superadmin` l'administre, les autres lisent.
- **Bases de données et files de messages (facultatives)** : `postgresql` (base CloudNativePG), `mysql`, `mongodb`,
  `rabbitmq` et `kafka` (mode KRaft, page web Kafbat UI), une instance chacun, images officielles. Joints depuis le
  cluster seulement ; la console dit comment (`connection` du catalogue). Compte : Secret `access` du namespace du
  service. Les pages web de RabbitMQ et de Kafka n'ont d'adresse que derrière la connexion de la plateforme (rôles
  `rabbitmq-user` et `kafka-user`). Ils ne s'endorment qu'à la main : leurs connexions ne passent pas par Traefik, rien
  ne dit qu'une application s'en sert.
- **Effacement** : les volumes d'un service sont vidés par un Job avant la suppression de son namespace, le stockage de
  minikube oubliant ses volumes quand la machine redémarre.
- **Secrets générés dans le cluster** : mots de passe des bases, clé maîtresse de
  Zitadel, comptes d'administration, tirés par `crypto/rand` et écrits dans des
  Secrets créés seulement s'ils manquent (jamais réécrits). Ils ne quittent pas le
  cluster : ni journal, ni battement, ni réponse. Le propriétaire lit les accès avec
  `kubectl -n zitadel get secret zitadel-admin`, `kubectl -n nexus get secret nexus-root`
  `kubectl -n monitoring get secret grafana-admin` et `kubectl -n gitlab get secret gitlab-root`
  (GitLab sous `gitlab.<domaine>`, clonage en HTTPS, premier démarrage jusqu'à 20 min).
  Avec Zitadel (demandé ou déjà installé) et un émetteur (`issuer=selfsigned` ou un ClusterIssuer adopté),
  GitLab se connecte par Zitadel : l'agent crée le projet et l'application OIDC « gitlab » (identifiants dans
  `gitlab/gitlab-oidc`), le pod résout `zitadel.<domaine>` vers le Service Traefik (hostAliases) et tient pour
  sûre l'autorité de son propre certificat. Avec un SSO, l'accès exige le rôle `gitlab-user` du projet `devzone` :
  Zitadel refuse la connexion sans lui (projet dédié « gitlab », où l'agent recopie les porteurs du rôle), et
  Traefik le vérifie aussi au retour de connexion (Git, l'API et les runners n'y passent pas) ; les
  superadmins le reçoivent à la création du rôle, et la page de connexion mène droit à Zitadel.
  Pannes : Zitadel injoignable, GitLab s'installe avec sa connexion locale, le module porte un avertissement et
  l'agent réessaie (5 min à 1 h) ; un GitLab déjà relié est laissé tel quel. Secours :
  `https://gitlab.<domaine>/users/sign_in?auto_sign_in=false` (compte root). L'ancienne configuration reste dans
  `gitlab/gitlab-omnibus`, clé `config.previous`.
  Nexus CE n'a pas d'OIDC : son interface passe derrière le SSO (rôles `nexus`, administration, et `nexus-read`,
  lecture seule), qui transmet l'identifiant Zitadel dans un en-tête cru par Nexus (Rut Auth). Cet en-tête est
  effacé sur toutes les routes, Nexus n'est joignable que par Traefik (NetworkPolicy), et rien n'est activé avant
  la version 3.98.0 (CVE-2026-113374). Sans session devzone, `/repository`, `/service/rest` et `/v2` restent sans
  SSO : Maven, npm et Docker gardent les comptes propres à Nexus.
  Les scripts de Nexus sont refusés, l'accès anonyme est fermé, et ses mots de passe sont chiffrés par une clé propre
  à l'installation (`nexus/nexus-secrets`), à conserver avec son volume : sans elle, ils sont illisibles.
  Accès : toutes les minutes, l'agent applique à GitLab et Nexus les rôles donnés ou retirés dans la console
  (comptes Nexus créés, modifiés ou désactivés, jamais supprimés ; `admin` et les comptes de CI ne sont pas
  touchés). Si Zitadel ne répond pas ou répond à moitié, rien ne change. Une session GitLab déjà ouverte dure
  jusqu'à son expiration.
  L'émetteur, le SSO et le Service de Zitadel choisis avec devzonectl sont gardés dans la ConfigMap
  `argocd/devzone-adoption` : un module ajouté plus tard depuis la console les suit.
  Pour l'opérateur d'organisations, l'agent attend le jeton `iam-admin-pat` écrit par le chart Zitadel (12 min au plus),
  crée une fois le compte machine `devzone-org-operator` (rôle d'instance en lecture seule,
  IAM_OWNER_VIEWER) et range son jeton dans `devzone-system/devzone-org-operator-zitadel`.
- **Suivi** : chaque battement porte `base` : opt-in (`allowed`, vérifié par
  SelfSubjectAccessReview, au plus une fois par minute), phase (`installing`,
  `applying`, `done`, `failed` et son erreur) et état de chaque module (`sync`,
  `health`), lu en lecture seule dans les Applications marquées `devzone.io/module`.
- **Révocation** : supprimer les objets de `deploy/devzone-installer.yaml`. Les
  modules déjà installés restent gérés par Argo CD.

## Sur sa propre machine (devzonectl up)

De rien à une console ouverte, sous macOS et Linux, sans cluster ni autre dépôt (`internal/local`) :

```sh
curl -fsSL https://raw.githubusercontent.com/SimBienvenueHoulBoumi/devzone-agent/main/scripts/install.sh | sh
devzonectl up --modules gitlab,nexus
```

| Commande | Effet |
|---|---|
| `devzonectl up` | installe, reprend une installation interrompue, ou redémarre une plateforme arrêtée |
| `devzonectl password` | mot de passe du premier compte |
| `devzonectl stop` | arrête sans rien supprimer |
| `devzonectl delete` | supprime la plateforme, ses données et ce que `up` a ajouté à la machine |

- **Avant tout changement**, `up` vérifie la machine (virtualisation, mémoire, disque, ports 80 et 443), montre ce qu'il va
  faire et demande l'accord (`--yes` le donne d'avance).
- **Outils** : macOS, minikube et QEMU par Homebrew ; Linux, Docker accessible sans sudo et binaire officiel de minikube
  (empreinte vérifiée), pour ne dépendre d'aucune distribution.
- **Cluster** : profil minikube `devzone` avec son propre kubeconfig (`~/.devzone/local/devzone/kubeconfig`) ; celui de
  l'utilisateur ne change pas. Traefik est en `ClusterIP`, réglage gardé pour les services ajoutés plus tard.
- **Une plateforme créée autrement n'est jamais touchée** : `up` laisse une trace dans le profil minikube
  (`devzonectl.json`) ; sans elle, chaque commande refuse (cas du poste installé par infra-ansible).
- **Une console installée n'est pas réinstallée** : relancer `up` ne la fait jamais reculer de version ; elle se met à
  jour depuis Configuration → Mises à jour.
- **Nouvelles versions** : chaque release porte `devzone-release.json`, les versions de l'agent et de la console éprouvées
  ensemble ; la console le lit une fois par jour et affiche un bandeau (`--no-update-check` désactive cette lecture).
  Relancer `up` avec un `devzonectl` plus récent les annonce aussi, pour une console trop ancienne pour les chercher.
- **Accès** : un service de la session transfère `127.0.0.1:28080` et `28443` vers Traefik et se répare seul. Avec
  `sudo`, `machine apply` pose les noms dans un bloc de `/etc/hosts`, fait approuver l'autorité de la plateforme et installe
  un relais des ports 80 et 443, joignable de cette machine seulement. Le relais utilise une copie du programme qui
  appartient à root et ne lit aucun fichier de l'utilisateur. `--no-machine-access` s'en passe.
- **Certificat sous macOS** : `delete` le retire du trousseau. Son réglage de confiance, sans effet une fois le certificat
  absent, reste : macOS ne le retire qu'après une confirmation dans une fenêtre.
- **Noms dans le cluster** : CoreDNS renvoie le domaine et ses sous-domaines vers Traefik (règle remise à chaque `up`) ;
  sans elle, l'agent et les services ne trouveraient pas la console, connue du seul `/etc/hosts` de la machine.
- **« Prêt » veut dire prêt** : `up` ne l'annonce que lorsque la console et la page de connexion répondent sans erreur.
- **Redémarrage** : sous macOS, le disque est cloné avant ; si le cluster revenait vide, la copie reprend sa place.
- Windows n'est pas pris en charge.

## Console autonome (devzonectl console install)

Chaque organisation peut installer sa propre console devzone sur son Kubernetes, isolée chez elle, sans Ansible
ni sources :

```sh
devzonectl console install --domain devzone.example.org [--context <ctx>] [--kubeconfig <fichier>] [--wait 30m]
```

La commande, lancée avec le kubeconfig de l'administrateur du cluster :

1. installe Argo CD et les modules du socle dont la console a besoin (traefik, cert-manager, cloudnative-pg,
   zitadel, sso), par le même code que l'agent ; un module déjà installé hors devzone (release Helm) est laissé tel quel ;
2. configure le SSO dans Zitadel (module `sso`) : projet `devzone`, rôles `portal` et `superadmin` (une base restaurée qui porte encore les anciennes clés `portail` ou `argocd-lecture` voit ses accès passer à `portal` et `argocd-read`, puis ces anciens rôles et leurs middlewares supprimés), action qui
   copie les rôles dans le claim `groups`, application OIDC d'oauth2-proxy (identifiants gardés une fois dans le
   Secret `sso/oauth2-proxy`), rôles donnés au premier administrateur ; puis les middlewares Traefik `sso-<rôle>`.
   devzonectl joint l'API de Zitadel par une redirection de port, ouverte à la demande ;
3. attend que ces modules soient sains, puis prépare le compte machine Zitadel `devzone-sentinel` de la page
   Membres (rôles d'organisation ORG_USER_MANAGER et ORG_OWNER_VIEWER) ; son jeton et l'identifiant du projet
   sont rangés une seule fois dans `devzone-sentinel/sentinel-zitadel` ;
4. déploie la sentinelle et son interface dans le namespace `devzone-sentinel` depuis les images publiées sur
   ghcr.io, aux versions épinglées dans `internal/bootstrap/versions.yaml` (section `console`) ;
5. expose la console sur `https://<domaine>` derrière le SSO (rôle `portal`) ; `/healthz`, le point d'entrée des
   agents et les événements des sondes restent hors SSO, avec leur propre authentification ; les en-têtes
   d'identité venus du client sont toujours effacés ;
6. génère une seule fois le jeton des sondes et la clé qui signe les instructions envoyées aux agents : une
   relance met la console à jour sans les changer.

Argo CD s'ouvre sur `https://argocd.<domaine>` avec la même session (`internal/bootstrap/argocd_access.go`), en dernière
étape de chaque installation, s'il y a un domaine, un SSO et un émetteur de certificats ; sinon il reste fermé. Le rôle
`argocd-read` donne la lecture, `argocd-admin` l'administration ; sans l'un d'eux, rien n'est visible. Le compte admin
local est fermé avant que l'adresse s'ouvre ; secours : `argocd admin dashboard -n argocd` avec le kubeconfig.

Adoption d'une installation existante (cluster déjà équipé de son autorité et de son SSO, comme le poste de
développement installé par infra-ansible) : `--cluster-issuer <nom>` utilise ce ClusterIssuer pour les certificats au
lieu de créer l'autorité autosignée ; `--sso-namespace <ns>` réutilise les middlewares `sso-<rôle>` déjà présents dans
`<ns>` et n'installe pas le module `sso`. Les modules déjà installés par Helm sont laissés tels quels, et un
administrateur Zitadel qui ne s'appelle pas `admin` garde ses propres rôles. `--sentinel-image` et `--web-image`
déploient d'autres images que celles épinglées (versions choisies par infra-ansible, registre local). `--zitadel-service`
désigne le Service d'un Zitadel installé hors devzone (par défaut `devzone-zitadel`, celui de la release Argo CD).

En fin d'installation, la commande indique l'adresse, le compte du premier administrateur et la commande qui lit
son mot de passe dans le cluster (il n'est jamais affiché). Le paquet hors ligne arrive dans une étape suivante.

### Connecter le cluster de la console sans onboarding

Sur une installation autogérée, le cluster qui héberge la console peut être enregistré sans passer par
l'onboarding ni copier de jeton :

```sh
devzonectl console install --domain devzone.example.org --local-cluster devzone [--local-environment dev] \
  [--modules gitlab,nexus]
devzonectl agent install --from-console [--context <ctx>] [--allow-bootstrap] [options du dépôt de configuration]
```

- `--local-cluster <nom>` : la console garde un enregistrement valable de son propre cluster tant qu'aucun cluster
  de ce nom n'est enregistré, et range son jeton dans le Secret `devzone-sentinel/sentinel-local-registration`
  (lisible par l'administrateur du cluster seulement, renouvelé avant expiration, vidé une fois l'agent enregistré).
  Sans cette option, rien ne change : l'enregistrement passe par l'onboarding.
- `--modules <a,b>` : modules du catalogue installés avec le socle et attendus sains (GitLab, Nexus…).
- `agent install --from-console` lit dans la console son URL, son autorité (ConfigMap `devzone-ca`) et ce jeton,
  installe l'agent puis attend son enregistrement (3 min au plus). Un agent déjà enregistré est laissé tel quel
  (`agent upgrade` le met à jour). Le jeton n'est jamais affiché.
- Une réinstallation avec un autre jeton ou une autre autorité redémarre l'agent (annotation
  `devzone.internal/install-digest`, empreinte qui ne contient pas le jeton).

## Paquet hors ligne (devzonectl bundle create)

Première étape de l'installation sans réseau : sur une machine en ligne, `bundle create`
rassemble tout ce que la console et le catalogue installent, aux versions épinglées de
`internal/bootstrap/versions.yaml`.

```sh
devzonectl bundle create --output devzone-v0.19.0.tar --platform linux/amd64,linux/arm64
```

- Charts : téléchargés depuis l'index de leur dépôt, refusés si leur sha256 diffère de l'index.
- Images : trouvées en rendant chaque chart avec les valeurs de son module (pods de test exclus),
  plus celles que les modules lancent eux-mêmes (PostgreSQL des bases CloudNativePG), Argo CD,
  la console, l'agent et le registre local (zot). Copiées dans un dossier OCI (`images/`).
- `bundle.json` liste charts et images ; `SHA256SUMS` couvre bundle.json, les charts et l'index
  OCI (les blobs sont nommés par leur propre sha256).
- `--modules a,b` : une partie du catalogue, dépendances comprises ; `--plan` affiche la liste
  sans rien copier ; `--platform` garde seulement ces architectures (les images référencées par
  digest restent entières) ; `--agent-version` : agent embarqué (défaut : version de devzonectl).
- L'opérateur d'organisations (source git) est embarqué par le chart Helm joint à sa release
  (`devzone-org-operator-X.Y.Z.tgz`, empreinte vérifiée contre son `.sha256`), rendu pour en lister l'image.

Chargement dans le registre interne de l'organisation (Harbor, Nexus, GitLab…), depuis une
machine qui le joint :

```sh
docker login registre.interne:5000
devzonectl bundle push --bundle devzone-v0.19.0.tar --registry registre.interne:5000/devzone
```

- `SHA256SUMS` est vérifié avant tout envoi ; l'archive est déballée sans chemin absolu, `..`
  ni lien. Une image annoncée par `bundle.json` mais absente du dossier OCI arrête l'envoi.
- Images : `<registre>/<hôte d'origine>/<chemin>`, tags et digests gardés (par exemple
  `registre.interne:5000/devzone/quay.io/argoproj/argocd:v3.6.6`).
- Charts : artefacts OCI Helm `oci://<registre>/charts/<nom>:<version>`.
- Identifiants : ceux de `docker login` (aides de connexion comprises) ; devzonectl ne lit
  aucun mot de passe. `--ca-file` ajoute l'autorité du registre, `--plain-http` pour un
  registre sans TLS.

Installation depuis ce registre, sans accès à internet :

```sh
devzonectl console install --domain devzone.corp --registry registre.interne:5000/devzone
devzonectl agent install --platform https://devzone.corp --token - --registry registre.interne:5000/devzone
```

- Argo CD, la console, l'agent et les bases PostgreSQL tirent leurs images de leur copie
  dans le registre ; les Applications des modules suivent les charts OCI
  `<registre>/charts` (Secret de dépôt `argocd/devzone-registry-charts`).
- Les images de chaque chart sont réécrites par `internal/bootstrap/mirror.yaml`, généré par
  `go run ./tools/mirror-values` à chaque changement de version (`-check` le vérifie). L'outil
  rend chaque chart deux fois : les images obtenues depuis le registre doivent être exactement
  les copies de celles du chart, sinon il échoue ; `bundle create` refait cette vérification.
- Le registre est un réglage du propriétaire du cluster (option de devzonectl, variable
  `DEVZONE_REGISTRY` de l'agent, gardée par `agent upgrade`), jamais un paramètre d'une
  instruction signée.
- Limites actuelles : le registre doit être lisible sans identifiants par les nœuds et par
  Argo CD, en HTTPS reconnu par eux. L'opérateur d'organisations s'installe depuis ce chart
  poussé dans le registre (image copiée, adresses de Zitadel en valeurs).

### Cluster sans registre (devzonectl registry start)

Un cluster hors ligne sans registre ne peut pas télécharger l'image du registre lui-même : elle est d'abord
chargée sur un nœud, depuis le paquet, puis `registry start` démarre zot dessus et y pousse le paquet.

```sh
devzonectl registry start --bundle devzone.tar            # refuse et donne les deux commandes ci-dessous si besoin
devzonectl bundle export-image --bundle devzone.tar --image ghcr.io/project-zot/zot:<version> \
  --platform linux/<arch> --output zot.tar
minikube -p <profil> image load zot.tar                   # ou k3s ctr / ctr -n k8s.io images import, kind load …
```

- zot tourne dans `devzone-registry`, sur le nœud choisi (`--node`, sinon le premier nœud prêt), en HTTPS sur le
  port hôte de `internal/registry/registry.yaml` (`<IP du nœud>:<port>`, `--port`), image jamais téléchargée
  (`imagePullPolicy: Never`), données sur un volume (`--size`) gardé d'une exécution à l'autre. Ce fichier règle
  aussi l'attente du registre et la durée de vie de sa CA et de son certificat.
- Sa CA est générée une fois (Secret `devzone-registry/zot-tls`) et écrite dans `--ca-output` ; le certificat est
  refait si l'adresse du nœud change. Le paquet est poussé par une redirection de port, CA vérifiée.
- Les nœuds doivent reconnaître cette CA avant l'installation : la commande affiche la configuration containerd
  (`certs.d/<registre>/hosts.toml`), k3s/RKE2 (`registries.yaml`) et minikube (`~/.minikube/certs`).
  Argo CD la reconnaît seul : `console install --registry <IP>:<port>` l'ajoute à `argocd-tls-certs-cm` quand le
  certificat du registre couvre cette adresse.

## Format d'inventaire

L'inventaire brut est un objet JSON dont toutes les clés de premier niveau sont
toujours présentes, avec `[]` plutôt que `null` pour les listes vides. Les
éléments sont triés de façon déterministe (namespaces par nom ; déploiements,
pods et Ingress par namespace puis nom ; conteneurs d'un pod par nom puis
image ; événements par heure, sujet, message puis source ; métriques par
scope, nom, sujet, unité puis valeur).

```json
{
  "namespaces": ["default", "prod"],
  "deployments": [
    {"namespace": "default", "name": "web", "replicas": 2, "readyReplicas": 1}
  ],
  "pods": [
    {
      "namespace": "default",
      "name": "web-1",
      "phase": "Running",
      "securityContext": {"runAsNonRoot": true, "runAsUser": 1000},
      "containers": [
        {
          "name": "app",
          "image": "harbor.devzone.internal/app/web:1.2.3",
          "securityContext": {"runAsNonRoot": false, "runAsUser": 0},
          "resources": {"limits": {"cpu": "500m", "memory": "256Mi"}}
        },
        {
          "name": "init",
          "image": "harbor.devzone.internal/app/init:1.0.0",
          "securityContext": {},
          "resources": {"limits": {"cpu": "", "memory": ""}}
        }
      ]
    }
  ],
  "ingresses": [
    {"namespace": "default", "name": "web", "tlsHosts": ["web.devzone.internal"]}
  ],
  "metrics": [
    {"name": "cpu", "scope": "node", "subject": "n1", "unit": "cores", "value": 0.25},
    {"name": "memory", "scope": "pod", "subject": "default/web-1", "unit": "bytes", "value": 201326592}
  ],
  "events": [
    {
      "time": "2026-12-20T11:00:00Z",
      "source": "kubelet",
      "kind": "Warning",
      "severity": "warning",
      "subject": "default/web-1",
      "message": "Back-off pulling image"
    }
  ]
}
```

- `securityContext` ne porte que `runAsNonRoot` et `runAsUser` (absents s'ils
  ne sont pas définis ou si l'UID est négatif) ; un conteneur sans contexte
  hérite de celui du pod, et sans aucun réglage Kubernetes l'exécute en root.
- `containers` réunit les `initContainers` puis les conteneurs applicatifs,
  triés par nom puis image. `resources.limits.cpu` et `memory` sont les chaînes
  Kubernetes (`500m`, `256Mi`) ou `""` si absentes.
- `ingresses[].tlsHosts` liste les hôtes des entrées TLS ; une entrée TLS sans
  hôte produit `""`, et un Ingress sans TLS produit `[]`.
- `metrics[].scope` vaut `node` ou `pod` ; les valeurs CPU sont en `cores` et
  la mémoire en `bytes`. Les métriques absentes ou illisibles sont omises.
- `events[].severity` vaut `warning` pour un événement Kubernetes `Warning`,
  `info` sinon ; les champs texte sont tronqués sans couper un caractère UTF-8.
- **Bornes** : au plus 1000 namespaces, 5000 déploiements, 5000 pods, 20000
  conteneurs au total, 2000 Ingress (256 hôtes TLS et 253 octets par hôte au
  plus), 20000 métriques et 5000 événements. Les noms et sujets sont bornés à
  1024 octets, les images à 1024, les limites et phases à 64, les types et
  gravités d'événement à 64, les sources, sujets et messages d'événement à
  1024. Au-delà, les collections sont tronquées après tri ; la plateforme refuse
  tout inventaire hors bornes.

## Installation

### Avec devzonectl (recommandé)

`devzonectl` autonome (`cmd/devzonectl`) ne porte que les commandes `agent` et
applique les manifestes de `deploy/` avec client-go : il suffit du kubeconfig du
cluster, sans kubectl. Installation en une ligne, somme SHA-256 vérifiée :

```sh
# macOS, Linux (installé dans ~/.local/bin)
curl -fsSL https://raw.githubusercontent.com/SimBienvenueHoulBoumi/devzone-agent/main/scripts/install.sh | sh
```

```powershell
# Windows (installé dans %LOCALAPPDATA%\devzone\bin, ajouté au PATH utilisateur)
irm https://raw.githubusercontent.com/SimBienvenueHoulBoumi/devzone-agent/main/scripts/install.ps1 | iex
```

Puis la commande affichée par la console (jeton à usage unique) :

```sh
devzonectl agent install --platform https://devzone.example --token <jeton>
```

- `--token -` lit le jeton sur l'entrée standard (il n'apparaît alors dans
  aucun argument de processus) ; il est écrit directement dans le Secret.
- `--context`, `--kubeconfig` : cluster cible (défaut : contexte courant).
- `--version` : version de l'agent, par défaut celle de devzonectl.
- `--ca-sha256 <empreinte>` : autorité privée de la plateforme, ajoutée par la console à la
  commande quand son certificat n'est pas public. devzonectl télécharge l'autorité
  (`<plateforme>/api/agents/ca.crt`), refuse d'installer si son empreinte SHA-256 diffère,
  vérifie que la plateforme répond bien avec elle, puis la donne à l'agent.
- `--ca-file` : la même autorité, depuis un fichier (exclusif avec `--ca-sha256`).
- `--allow-bootstrap` : opt-in au socle ; plus tard `devzonectl agent
  allow-bootstrap` ou `revoke-bootstrap`. Avec l'opt-in, **Argo CD est installé
  tout de suite** : c'est lui qui installe ensuite chaque service.
- `--wait 2m` : attend le démarrage de l'agent (`0s` n'attend pas).

Mise à jour d'un agent installé, sans nouveau jeton :

```sh
devzonectl agent upgrade --version v0.18.0
```

L'URL de la plateforme est relue dans le déploiement en place ; le jeton et l'autorité
locale ne sont pas touchés, l'opt-in au socle est gardé s'il est donné. La commande
attend le déploiement de la nouvelle version (`--wait 5m`, `0s` n'attend pas) ;
l'agent se reconnecte seul à la plateforme.

Dépôt de configuration (demandé par l'onboarding, exige l'opt-in) : Argo CD le suit
par une Application racine `devzone-config` (app of apps, répertoire parcouru
récursivement, synchronisation automatique avec `prune` et `selfHeal`).

- `--config-repo` : `https://…`, `ssh://…` ou `git@hôte:chemin`.
- `--config-branch` (défaut `main`), `--config-path` (défaut `.`, relatif au dépôt).
- Dépôt privé : `--config-repo-token-file <fichier>` (avec `--config-repo-username`,
  défaut `git`) ou `--config-repo-ssh-key <fichier>`. Les identifiants sont lus sur
  le poste et rangés seulement dans le Secret `argocd/devzone-config-repo` ; ils ne
  passent jamais par la console.

- `--config-repo-creds-prefix <préfixe/>` : réutilise le jeton ou la clé pour tous les
  dépôts sous ce préfixe (propriétaire ou groupe, par exemple `https://github.com/equipe/`),
  quand les Applications tirent leurs charts d'autres dépôts privés. Le préfixe doit
  précéder l'URL du dépôt de configuration ; sans cette option, rien n'est élargi.
- `--config-app-namespaces <ns,…>` : namespaces dont Argo CD suit aussi les
  Applications, pour un dépôt qui les déclare hors d'`argocd` (par exemple
  `devzone-argocd`). Le réglage `application.namespaces`, le projet `default` et
  les droits du serveur Argo CD sont posés, puis le contrôleur et le serveur redémarrent.

Pour un agent déjà installé : `devzonectl agent allow-bootstrap --config-repo …`.

Chaque étape est affichée : contexte, jeton rangé, manifeste appliqué, agent
démarré. `DEVZONECTL_VERSION=vX.Y.Z` épingle la version installée par les scripts.

### À la main

1. Créer le jeton d'enregistrement dans la console (superadmin, « Nouveau
   cluster »).
2. Appliquer le manifeste, en remplaçant d'abord `<version>` par le tag publié
   et `PLATFORM_URL` par l'adresse de la plateforme :

   ```sh
   kubectl apply -f deploy/devzone-agent.yaml
   ```

   Le Secret doit exister **avant** le Deployment, sinon le pod attend. Le
   manifeste ne le crée pas, car un `apply` ultérieur effacerait l'identité
   rangée par l'agent :

   ```sh
   kubectl -n devzone-agent create secret generic devzone-agent \
     --from-literal=registrationToken=<jeton>
   ```

3. Vérifier dans la console : le cluster passe à « Connecté ».

Si la plateforme utilise une autorité de certification locale, la ConfigMap
`devzone-ca` (clé `devzone-ca.crt`, créée par `devzonectl agent install`) est montée
en lecture seule sous `/etc/devzone-ca` et `CA_FILE` pointe vers ce fichier ; il
s'ajoute aux racines système, et son absence n'est pas une erreur.

### Variables d'environnement

| Variable | Obligatoire | Rôle |
| --- | --- | --- |
| `PLATFORM_URL` | oui | URL http(s) de la plateforme |
| `POD_NAMESPACE` | oui | Namespace du pod (downward API) |
| `REGISTRATION_TOKEN` | non | Jeton d'enregistrement, utile avant le premier enregistrement |
| `SECRET_NAME` | non | Secret de l'agent, `devzone-agent` par défaut |
| `CA_FILE` | non | Autorité locale supplémentaire, PEM |

## Sécurité

- **Lecture seule** sur le cluster : `get` et `list` sur `nodes`, `namespaces`, `pods`, `events`, `deployments`
  (`apps`), `ingresses` et `ingressclasses` (`networking.k8s.io`), `storageclasses` (`storage.k8s.io`),
  `applications` (`argoproj.io`, état du socle),
  et `metrics.k8s.io` (`nodes`, `pods`), plus `get` sur `/version`.
  Aucun droit d'écriture sur les ressources du cluster.
- **Écriture limitée** : `get` et `update` sur le seul Secret `devzone-agent`
  (`resourceNames`), dans le namespace de l'agent.
- **Jetons** : `agentToken` et `registrationToken` ne sont jamais journalisés,
  ni affichés. Ils ne figurent que dans le Secret et, pour `agentToken`, dans
  l'en-tête `Authorization` de la liaison. `signingPublicKey` est une clé
  publique rangée dans le Secret pour vérifier les instructions.
- **Instructions** : liste fermée d'actions (`inventory`, `bootstrap`), signature Ed25519,
  validité 60 s au plus et nonce à usage unique ; toute instruction invalide
  est refusée et journalisée sans exécution.
- **Conteneur** : image distroless `nonroot` (UID 65532), système de fichiers
  en lecture seule, aucune capacité Linux, `seccomp: RuntimeDefault`.
- **Réseau** : aucun port exposé. Seule la sortie vers la plateforme est
  nécessaire.
- **Écart connu** : l'identité par certificat client (mTLS) est reportée. La
  phase 1 utilise un jeton d'agent haché côté plateforme et transporté en TLS.

## Développement

```sh
make test   # tests, puis tests avec -race
make lint   # gofmt -l doit être vide, puis go vet
```

Le nouveau code est en Go ; ses identifiants, commentaires et messages sont en
anglais. La documentation (ce README) reste en français. Avant chaque push,
`.repowarden/pre-push` (lancé par le hook de repowarden) vérifie le formatage,
`vet`, les tests et la course sur le commit poussé.

## Image et releases

- L'image est construite avec **ko** (`.ko.yaml`, base distroless `nonroot`) et
  publiée en `linux/amd64` et `linux/arm64` sur
  `ghcr.io/simbienvenuehoulboumi/devzone-agent/agent:<tag>` à chaque tag `vX.Y.Z`,
  par le seul workflow GitHub du dépôt (`.github/workflows/image.yml`). Une
  attestation de provenance est produite. Ce paquet est créé par le workflow,
  donc relié au dépôt (droit d'écriture du `GITHUB_TOKEN`) ; l'ancien paquet
  `ghcr.io/simbienvenuehoulboumi/devzone-agent`, poussé à la main et relié à
  aucun dépôt, garde seulement `v0.1.0`. Les clusters distants tirent cette
  image publique.
- Republier l'image d'un tag existant (par exemple un tag posé avant ce
  workflow) : `gh workflow run image.yml -f tag=vX.Y.Z`.
- La visibilité publique du paquet se règle une fois, dans les réglages du
  paquet sur GitHub.
- `devzonectl` autonome : `.github/workflows/devzonectl.yml` attache à la
  release de chaque tag les archives `devzonectl_<os>_<arch>` (darwin, linux,
  windows ; amd64, arm64), `SHA256SUMS` et une attestation de provenance
  (`scripts/build-devzonectl.sh`, reproductible en local).
- Les releases suivent le flux develop vers main ; infra-ansible épingle la
  version installée (`agent_version`).

## Licence

devzone est publié sous la [Business Source License 1.1](LICENSE). Vous pouvez l’utiliser librement, y compris en
production et en entreprise ; vous ne pouvez pas le vendre ni le proposer à des tiers comme service. Chaque version passe
sous licence Apache 2.0 quatre ans après sa publication.
