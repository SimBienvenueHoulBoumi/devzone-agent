// Package selfupdate passe le déploiement de l'agent à une autre version, sur instruction signée de la console.
package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// ErrInvalidVersion signale une version hors du format vMAJEUR.MINEUR.CORRECTIF.
var ErrInvalidVersion = errors.New("invalid version")

// versionPattern : seules les versions publiées (tags vX.Y.Z) sont acceptées, jamais une image arbitraire.
var versionPattern = regexp.MustCompile(`^v\d{1,4}\.\d{1,4}\.\d{1,4}$`)

// Updater change le tag de l'image du conteneur de l'agent dans son propre déploiement.
type Updater struct {
	client     kubernetes.Interface
	namespace  string
	deployment string
	container  string
}

// New renvoie un Updater pour le déploiement de l'agent dans namespace.
func New(client kubernetes.Interface, namespace, deployment, container string) *Updater {
	return &Updater{client: client, namespace: namespace, deployment: deployment, container: container}
}

// ParseVersion lit le paramètre signé « version=vX.Y.Z ».
func ParseVersion(params string) (string, error) {
	v, ok := strings.CutPrefix(params, "version=")
	if !ok || !versionPattern.MatchString(v) {
		return "", ErrInvalidVersion
	}
	return v, nil
}

// Upgrade passe l'image de l'agent au tag version, dans le même dépôt ; déjà à cette version, rien ne change.
// Pourquoi garder le dépôt : le registre (ghcr ou celui du paquet hors ligne) reste celui choisi à l'installation.
func (u *Updater) Upgrade(ctx context.Context, version string) error {
	if !versionPattern.MatchString(version) {
		return ErrInvalidVersion
	}
	d, err := u.client.AppsV1().Deployments(u.namespace).Get(ctx, u.deployment, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("deployment %s/%s: %w", u.namespace, u.deployment, err)
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name != u.container {
			continue
		}
		repo := Repository(c.Image)
		if repo == "" {
			return fmt.Errorf("container %s: unreadable image %q", u.container, c.Image)
		}
		image := repo + ":" + version
		if image == c.Image {
			return nil
		}
		patch, err := json.Marshal(map[string]any{
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []map[string]string{{"name": u.container, "image": image}},
			}}},
		})
		if err != nil {
			return err
		}
		_, err = u.client.AppsV1().Deployments(u.namespace).Patch(ctx, u.deployment, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
		if err != nil {
			return fmt.Errorf("patch deployment %s/%s: %w", u.namespace, u.deployment, err)
		}
		return nil
	}
	return fmt.Errorf("deployment %s/%s: container %s missing", u.namespace, u.deployment, u.container)
}

// Repository renvoie l'image sans tag ni empreinte ; le port éventuel du registre est gardé.
func Repository(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	slash := strings.LastIndex(image, "/")
	if i := strings.LastIndex(image, ":"); i > slash {
		image = image[:i]
	}
	return image
}
