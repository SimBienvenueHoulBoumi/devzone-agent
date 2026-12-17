# devzone-agent

Agent devzone, installé dans le cluster du client. Il se connecte à la
plateforme par une **connexion sortante** (TLS) pour remonter l'état du cluster
(version de Kubernetes, nœuds prêts). Le cluster n'ouvre aucun port vers
l'extérieur.

Ce dépôt couvre la **phase 1** : enregistrement et liaison. L'audit et les
déploiements GitOps viendront dans les phases suivantes.

## Fonctionnement

1. **Enregistrement** : au démarrage, si le Secret `devzone-agent` ne contient
   pas encore `agentToken`, l'agent envoie le jeton d'enregistrement (obtenu
   dans la console, valable une heure, à usage unique) à
   `POST /api/agents/register`. La plateforme répond `clusterId` et
   `agentToken`. L'agent range ces deux valeurs dans le Secret et efface
   `registrationToken` dans le même `Update`.
2. **Liaison** : l'agent ouvre un WebSocket sortant vers `/api/agents/connect`,
   avec `Authorization: Bearer <agentToken>`, et envoie un battement toutes les
   15 s (`type`, `kubeVersion`, `nodes`, `agentVersion`). En cas de coupure, il
   se reconnecte avec un délai croissant : 1 s, 2 s, 4 s… plafonné à 60 s. Le
   délai repart de 1 s après une session réussie.
3. **Journaux** : JSON sur la sortie standard. Aucun jeton n'y figure.

Une erreur transitoire à l'enregistrement (réseau, Secret injoignable) est
réessayée. Un refus de la plateforme (401) arrête l'agent, car un nouvel essai
avec le même jeton échouerait aussi.

## Installation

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

- **Lecture seule** sur le cluster : `get` et `list` sur `nodes`, `get` sur `/version`. Aucun droit d'écriture sur les ressources
  du cluster.
- **Écriture limitée** : `get` et `update` sur le seul Secret `devzone-agent`
  (`resourceNames`), dans le namespace de l'agent.
- **Jetons** : `agentToken` et `registrationToken` ne sont jamais journalisés,
  ni affichés. Ils ne figurent que dans le Secret et, pour `agentToken`, dans
  l'en-tête `Authorization` de la liaison.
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

Le code est en Go. Les identifiants sont en anglais et les commentaires en
français. La CI (`.github/workflows/ci.yml`) vérifie le formatage, `vet`, les
tests et la course, puis construit l'image avec ko.

## Image et releases

- L'image est construite avec **ko** (`.ko.yaml`, base distroless `nonroot`) et
  publiée en `linux/amd64` et `linux/arm64` sur
  `ghcr.io/simbienvenuehoulboumi/devzone-agent:<tag>` lors d'un tag `vX.Y.Z`.
  Une attestation de provenance est produite.
- La visibilité publique du paquet se règle une fois, dans les réglages du
  paquet sur GitHub.
- Les releases suivent le flux develop vers main, géré par repowarden
  (`.github/workflows/release.yml`).
