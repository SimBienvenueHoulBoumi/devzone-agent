// Package config lit la configuration de l'agent depuis l'environnement.
package config

import (
	"errors"
	"net/url"
	"strings"
)

// defaultSecretName est le Secret qui porte le jeton d'enregistrement puis
// les identifiants de l'agent (agentToken, clusterId).
const defaultSecretName = "devzone-agent"

// Config regroupe les réglages de l'agent.
//
// RegistrationToken est facultatif : il n'est utile qu'avant le premier
// enregistrement. Ne jamais journaliser cette structure en entier.
type Config struct {
	PlatformURL       string
	RegistrationToken string
	CAFile            string
	SecretName        string
	PodNamespace      string
	// Registry : registre de l'organisation où le paquet hors ligne est chargé (DEVZONE_REGISTRY), vide sinon.
	Registry string
	// UpdateCheck : lecture quotidienne des versions essayées sur GitHub (DEVZONE_UPDATE_CHECK=off la coupe) ; jamais avec
	// un registre, où seules les images du paquet existent.
	UpdateCheck bool
}

// Load construit la configuration à partir de getenv (os.Getenv en production).
// Pourquoi une fonction injectée : les tests n'ont pas à modifier
// l'environnement du processus.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		PlatformURL:       strings.TrimSpace(getenv("PLATFORM_URL")),
		RegistrationToken: strings.TrimSpace(getenv("REGISTRATION_TOKEN")),
		CAFile:            strings.TrimSpace(getenv("CA_FILE")),
		SecretName:        strings.TrimSpace(getenv("SECRET_NAME")),
		PodNamespace:      strings.TrimSpace(getenv("POD_NAMESPACE")),
		Registry:          strings.TrimSpace(getenv("DEVZONE_REGISTRY")),
	}
	cfg.UpdateCheck = cfg.Registry == "" && strings.TrimSpace(getenv("DEVZONE_UPDATE_CHECK")) != "off"
	if cfg.SecretName == "" {
		cfg.SecretName = defaultSecretName
	}
	if cfg.PlatformURL == "" {
		return Config{}, errors.New("PLATFORM_URL is required")
	}
	u, err := url.Parse(cfg.PlatformURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, errors.New("PLATFORM_URL must be an absolute http(s) URL")
	}
	if cfg.PodNamespace == "" {
		return Config{}, errors.New("POD_NAMESPACE is required (downward API)")
	}
	return cfg, nil
}
