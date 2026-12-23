package bootstrap

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// alphabet des secrets générés : alphanumérique, sans ambiguïté d'échappement dans un YAML ou une URL.
const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomString tire n caractères de l'alphabet avec crypto/rand.
func randomString(n int) (string, error) {
	out := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = alphabet[v.Int64()]
	}
	return string(out), nil
}

// strongPassword : 24 caractères aléatoires suivis d'un suffixe qui satisfait les politiques usuelles
// (majuscule, minuscule, chiffre, symbole) ; l'entropie vient des caractères aléatoires.
func strongPassword() (string, error) {
	s, err := randomString(24)
	if err != nil {
		return "", err
	}
	return s + "-Aa1", nil
}

// secretSpec décrit un Secret à créer s'il manque ; generate n'est appelé que dans ce cas.
type secretSpec struct {
	namespace, name, typ string
	generate             func() (map[string]string, error)
}

// ensureSecret crée le Secret s'il est absent et renvoie son contenu effectif (existant ou généré).
// Pourquoi ne jamais réécrire : un mot de passe déjà utilisé par une base ou un compte doit rester le même.
func (in *Installer) ensureSecret(ctx context.Context, spec secretSpec) (map[string]string, error) {
	existing, found, err := in.cluster.GetSecret(ctx, spec.namespace, spec.name)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: %w", spec.namespace, spec.name, err)
	}
	if found {
		return existing, nil
	}
	data, err := spec.generate()
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: %w", spec.namespace, spec.name, err)
	}
	values := map[string]any{}
	for k, v := range data {
		values[k] = v
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": spec.typ,
		"metadata":   map[string]any{"name": spec.name, "namespace": spec.namespace, "labels": map[string]any{ManagedLabel: "true"}},
		"stringData": values,
	}}
	if err := in.cluster.CreateSecret(ctx, obj); err != nil {
		return nil, fmt.Errorf("secret %s/%s: %w", spec.namespace, spec.name, err)
	}
	return data, nil
}

// fixed renvoie un générateur de contenu sans aléa calculé à partir de valeurs déjà connues.
func fixed(data map[string]string) func() (map[string]string, error) {
	return func() (map[string]string, error) { return data, nil }
}
