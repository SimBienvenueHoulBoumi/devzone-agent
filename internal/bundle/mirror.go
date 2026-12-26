package bundle

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"helm.sh/helm/v4/pkg/chart/common/util"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
)

// MirrorPlaceholder : registre fictif des valeurs générées (bootstrap.MirrorPlaceholder).
const MirrorPlaceholder = bootstrap.MirrorPlaceholder

// MirrorValues calcule les valeurs qui font tirer au chart toutes ses images de MirrorPlaceholder : ses
// valeurs par défaut, fusionnées avec celles du module, sont parcourues ; chaque image (registry/repository
// ou chaîne image) est remplacée par sa copie Mirror. Seules les valeurs changées sont renvoyées.
func MirrorValues(archive []byte, moduleValues map[string]any) (map[string]any, error) {
	ch, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	merged, err := util.CoalesceValues(ch, moduleValues)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	mirrorTree(merged, out)
	return out, nil
}

func mirrorTree(in map[string]any, out map[string]any) {
	for k, v := range in {
		switch t := v.(type) {
		case map[string]any:
			if spec, ok := mirrorSpec(t); ok {
				out[k] = spec
				continue
			}
			child := map[string]any{}
			mirrorTree(t, child)
			if len(child) > 0 {
				out[k] = child
			}
		case string:
			if k == "image" && looksLikeImage(t) {
				out[k] = Mirror(MirrorPlaceholder, t)
			}
			// Registre commun composé par le chart avec un espace de noms (cert-manager : imageRegistry/imageNamespace/name).
			if k == "imageRegistry" && t != "" && !strings.ContainsAny(t, "{} /") {
				out[k] = MirrorPlaceholder + "/" + t
			}
		}
	}
}

// mirrorSpec traite une image décrite par repository (et registry) ; tag et digest restent ceux du chart.
func mirrorSpec(m map[string]any) (map[string]any, bool) {
	repo, ok := m["repository"].(string)
	if !ok || repo == "" || strings.ContainsAny(repo, "{} ") {
		return nil, false
	}
	full := repo
	// Pourquoi : une clé registry nulle laisse le chart ajouter son registre par défaut ; elle doit être réécrite.
	rawReg, hasReg := m["registry"]
	reg, _ := rawReg.(string)
	// kyverno : registre par défaut à part (defaultRegistry), registry l'emporte sur lui.
	if def, ok := m["defaultRegistry"].(string); ok {
		hasReg = true
		if reg == "" {
			reg = def
		}
	}
	if reg != "" {
		full = strings.TrimSuffix(reg, "/") + "/" + repo
	}
	canon := Canonical(full)
	canon = canon[:strings.LastIndex(canon, ":")]
	host, rest, _ := strings.Cut(canon, "/")
	if hasReg {
		return map[string]any{"registry": MirrorPlaceholder + "/" + host, "repository": rest}, true
	}
	return map[string]any{"repository": MirrorPlaceholder + "/" + canon}, true
}

func looksLikeImage(s string) bool {
	return s != "" && !strings.ContainsAny(s, "{} ") && strings.Contains(s, ":")
}

// Escaping renvoie les images qui ne viennent pas du registre registry.
func Escaping(images []string, registry string) []string {
	var out []string
	for _, i := range images {
		if !strings.HasPrefix(i, registry+"/") {
			out = append(out, i)
		}
	}
	sort.Strings(out)
	return out
}

// CheckMirrored rend le chart deux fois, avec les valeurs du module seules puis avec les valeurs générées :
// les images du second rendu doivent être exactement les copies (Mirror) de celles du premier, celles que le
// paquet range dans le registre. Une image hors du registre, ou sous un autre nom que sa copie, est refusée.
func CheckMirrored(r Renderer, archive []byte, moduleValues, mirror map[string]any, release, namespace string) error {
	upstream, err := r.Images(archive, moduleValues, release, namespace)
	if err != nil {
		return err
	}
	mirrored, err := r.Images(archive, MergeValues(moduleValues, mirror), release, namespace)
	if err != nil {
		return err
	}
	if esc := Escaping(mirrored, MirrorPlaceholder); len(esc) > 0 {
		return fmt.Errorf("images not taken from the registry: %s", strings.Join(esc, ", "))
	}
	want := map[string]bool{}
	for _, i := range upstream {
		want[Mirror(MirrorPlaceholder, i)] = true
	}
	var wrong []string
	for _, i := range mirrored {
		if !want[i] {
			wrong = append(wrong, i)
		}
		delete(want, i)
	}
	for i := range want {
		wrong = append(wrong, "missing "+i)
	}
	if len(wrong) > 0 {
		sort.Strings(wrong)
		return fmt.Errorf("images that are not the copies of the bundle: %s", strings.Join(wrong, ", "))
	}
	return nil
}

// MergeValues fusionne over dans base en profondeur (bootstrap.MergeValues).
func MergeValues(base, over map[string]any) map[string]any { return bootstrap.MergeValues(base, over) }
