// mirror-values régénère internal/bootstrap/mirror.yaml : pour chaque module du catalogue à chart, les valeurs
// qui font tirer toutes ses images du registre de l'organisation (paquet hors ligne). Chaque chart épinglé est
// téléchargé (empreinte vérifiée), ses valeurs sont calculées puis vérifiées par un rendu : l'outil échoue si
// une image échappe au registre. À relancer après un changement de version d'un chart (versions.yaml).
//
//	go run ./tools/mirror-values [-check]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"

	"sigs.k8s.io/yaml"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bundle"
)

const output = "internal/bootstrap/mirror.yaml"

// hints : images que le chart compose dans ses gabarits, invisibles dans ses valeurs (vérifiées par le rendu).
var hints = map[string]map[string]any{
	// traefik : registry et repository vides, défaut docker.io/traefik écrit dans _helpers.tpl.
	"traefik": {"image": map[string]any{"registry": bundle.MirrorPlaceholder + "/docker.io", "repository": "library/traefik"}},
	// sso (oauth2-proxy) : registry vide, défaut quay.io écrit dans les gabarits.
	"sso": {"image": map[string]any{"registry": bundle.MirrorPlaceholder + "/quay.io", "repository": "oauth2-proxy/oauth2-proxy"}},
	// zitadel : les outils (wait4x, kubectl) reçoivent imageRegistry (défaut docker.io) devant leur dépôt.
	"zitadel": {
		"imageRegistry": bundle.MirrorPlaceholder + "/docker.io",
		"tools": map[string]any{
			"wait4x":  map[string]any{"image": map[string]any{"repository": "wait4x/wait4x"}},
			"kubectl": map[string]any{"image": map[string]any{"repository": "alpine/k8s"}},
		},
	},
}

func main() {
	check := flag.Bool("check", false, "compare with the committed file instead of writing it")
	flag.Parse()
	ctx := context.Background()
	charts, render := bundle.HTTPCharts{}, bundle.HelmRenderer{}
	req := bootstrap.Request{Modules: bootstrap.Catalog(), Domain: "offline.devzone.invalid", Issuer: bootstrap.IssuerSelfSigned}
	file := map[string]any{}
	failed := false
	mods := bootstrap.Catalog()
	sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	for _, m := range mods {
		if m.Chart == "" {
			continue
		}
		archive, _, err := charts.Fetch(ctx, m.RepoURL, m.Chart, m.Version)
		if err != nil {
			fail("%s: %v", m.Name, err)
		}
		values := bootstrap.ModuleValues(m, req)
		mirror, err := bundle.MirrorValues(archive, values)
		if err != nil {
			fail("%s: %v", m.Name, err)
		}
		mirror = bundle.MergeValues(mirror, hints[m.Name])
		if err := bundle.CheckMirrored(render, archive, values, mirror, bootstrap.ApplicationName(m), m.Namespace); err != nil {
			fmt.Fprintf(os.Stderr, "✖ %s %s: %v\n", m.Name, m.Version, err)
			failed = true
			continue
		}
		fmt.Printf("✔ %s %s\n", m.Name, m.Version)
		file[m.Name] = map[string]any{"version": m.Version, "values": mirror}
	}
	if failed {
		os.Exit(1)
	}
	raw, err := yaml.Marshal(file)
	if err != nil {
		fail("%v", err)
	}
	raw = append([]byte("# Généré par go run ./tools/mirror-values : ne pas modifier à la main.\n"+
		"# Valeurs qui font tirer aux charts toutes leurs images du registre de l'organisation ("+bundle.MirrorPlaceholder+").\n"), raw...)
	if *check {
		cur, _ := os.ReadFile(output)
		if string(cur) != string(raw) {
			fail("%s is out of date: go run ./tools/mirror-values", output)
		}
		return
	}
	if err := os.WriteFile(output, raw, 0o644); err != nil {
		fail("%v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "mirror-values: "+format+"\n", args...)
	os.Exit(1)
}
