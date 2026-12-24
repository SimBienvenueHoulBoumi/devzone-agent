#!/usr/bin/env bash
# Rend le manifeste Argo CD embarqué par l'agent (#29) depuis le chart officiel épinglé.
# Le chart est vérifié par son empreinte SHA-256 publiée dans l'index du dépôt argo-helm
# avant tout rendu ; relancer ce script après un changement de version, puis relire le diff.
set -euo pipefail
cd "$(dirname "$0")/.."

# Version et empreinte lues dans le fichier des versions épinglées (seul endroit à modifier).
VERSIONS="internal/bootstrap/versions.yaml"
pin() { awk -v key="$1" '/^argocd:/{sec=1;next} /^[^ #]/{sec=0} sec && $1==key":"{gsub(/"/,"",$2);print $2}' "$VERSIONS"; }
CHART_VERSION="$(pin chart)"
CHART_DIGEST="$(pin digest)"
[ -n "$CHART_VERSION" ] && [ -n "$CHART_DIGEST" ] || { echo "argocd chart or digest missing in $VERSIONS" >&2; exit 1; }
CHART_URL="https://github.com/argoproj/argo-helm/releases/download/argo-cd-${CHART_VERSION}/argo-cd-${CHART_VERSION}.tgz"
OUT="internal/bootstrap/manifests/argocd.yaml"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
curl -fsSL "$CHART_URL" -o "$work/chart.tgz"
echo "${CHART_DIGEST}  $work/chart.tgz" | shasum -a 256 -c - >/dev/null

# Valeurs minimales : pas de Dex (le SSO viendra de Zitadel), notifications coupées, CRD incluses.
helm template argocd "$work/chart.tgz" \
  --namespace argocd \
  --include-crds \
  --set dex.enabled=false \
  --set notifications.enabled=false \
  --set configs.params."server\.insecure"=true \
  >"$work/argocd.yaml"

{
  echo "# Généré par tools/render-argocd.sh : chart argo-cd ${CHART_VERSION} (sha256 ${CHART_DIGEST}). Ne pas modifier à la main."
  cat "$work/argocd.yaml"
} >"$OUT"
echo "écrit : $OUT ($(wc -c <"$OUT") octets)"
