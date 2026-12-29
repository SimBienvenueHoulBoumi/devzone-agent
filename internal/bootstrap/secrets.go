package bootstrap

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"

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
	return in.ensureLabeledSecret(ctx, spec, nil)
}

// ensureLabeledSecret : ensureSecret avec des étiquettes ajoutées à celle de devzone, à la création.
func (in *Installer) ensureLabeledSecret(ctx context.Context, spec secretSpec, extra map[string]string) (map[string]string, error) {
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
	labels := map[string]any{ManagedLabel: "true"}
	for k, v := range extra {
		labels[k] = v
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": spec.typ,
		"metadata":   map[string]any{"name": spec.name, "namespace": spec.namespace, "labels": labels},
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

// webhookPending : erreurs d'un webhook d'admission pas encore joignable (son pod démarre juste après sa CRD).
var webhookPending = []string{"failed calling webhook", "connection refused", "no endpoints available", "service unavailable"}

// applyCR applique une ressource personnalisée ; tant que le webhook d'admission de son contrôleur ne répond pas
// encore, elle réessaie toutes les 5 s, dans la limite de dependencyWait. Toute autre erreur revient aussitôt.
// Pourquoi : la CRD est établie avant que le pod du webhook soit prêt, sur un cluster neuf.
func (in *Installer) applyCR(ctx context.Context, obj *unstructured.Unstructured) error {
	deadline := time.Now().Add(dependencyWait)
	for {
		err := in.cluster.Apply(ctx, obj)
		if err == nil || !isWebhookPending(err) || time.Now().After(deadline) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		in.sleep(5 * time.Second)
	}
}

func isWebhookPending(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range webhookPending {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
