package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

const (
	// nexusKeySecret : clé qui chiffre les mots de passe gardés par Nexus. À conserver avec son volume : sans elle, ils
	// sont illisibles.
	nexusKeySecret, nexusKeyFile, nexusKeyDir = "nexus-secrets", "nexus-secrets.json", "/etc/nexus-secrets"
	// nexusKeyID : nom de la clé dans le fichier et dans la demande de chiffrement.
	nexusKeyID = "devzone"
	// nexusDefaultKeyCheck : contrôle de Nexus en échec tant qu'un secret utilise la clé par défaut, commune à tous.
	nexusDefaultKeyCheck = "Default Secret Encryption Key"
)

// newNexusKey génère le fichier de clé attendu par Nexus.
func newNexusKey() (map[string]string, error) {
	key, err := randomString(48)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(map[string]any{"active": nexusKeyID, "keys": []any{map[string]string{"id": nexusKeyID, "key": key}}})
	return map[string]string{nexusKeyFile: string(raw)}, err
}

// hardenNexus ferme l'accès anonyme, et fait chiffrer de nouveau les secrets tant que Nexus signale la clé par défaut.
// Pourquoi à chaque passage : le chiffrement est une tâche de Nexus ; interrompue, elle est redemandée.
func (in *Installer) hardenNexus(ctx context.Context) error {
	if _, installed, err := in.cluster.GetSecret(ctx, nexusNamespace, nexusKeySecret); err != nil || !installed {
		return err
	}
	if asleep, err := in.asleep(ctx, "nexus"); err != nil || asleep {
		return err
	}
	root, found, err := in.cluster.GetSecret(ctx, nexusNamespace, "nexus-root")
	if err != nil {
		return err
	}
	if !found {
		return errors.New("secret nexus/nexus-root absent")
	}
	call := func(method, path string, body, out any) error {
		_, err := in.nexus(ctx, root["password"], method, path, body, out)
		return err
	}
	// Une réponse illisible laisse l'accès considéré comme ouvert : il est fermé de nouveau, sans effet s'il l'était.
	anonymous := map[string]any{"enabled": true}
	if err := call(http.MethodGet, "/security/anonymous", nil, &anonymous); err != nil {
		return err
	}
	if anonymous["enabled"] != false {
		anonymous["enabled"] = false
		if err := call(http.MethodPut, "/security/anonymous", anonymous, nil); err != nil {
			return err
		}
	}
	var checks map[string]struct {
		Healthy bool `json:"healthy"`
	}
	if err := call(http.MethodGet, "/status/check", nil, &checks); err != nil {
		return err
	}
	if c, ok := checks[nexusDefaultKeyCheck]; !ok || c.Healthy {
		return nil
	}
	return call(http.MethodPut, "/secrets/encryption/re-encrypt", map[string]string{"secretKeyId": nexusKeyID}, nil)
}
