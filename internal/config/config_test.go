package config

import "testing"

// env construit un getenv fictif à partir d'une table.
func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"PLATFORM_URL":  " https://devzone.internal ",
		"POD_NAMESPACE": "devzone-agent",
	}))
	if err != nil {
		t.Fatalf("Load : %v", err)
	}
	if cfg.PlatformURL != "https://devzone.internal" {
		t.Errorf("PlatformURL = %q", cfg.PlatformURL)
	}
	if cfg.SecretName != "devzone-agent" {
		t.Errorf("SecretName = %q, attendu devzone-agent", cfg.SecretName)
	}
	if cfg.RegistrationToken != "" || cfg.CAFile != "" {
		t.Errorf("valeurs facultatives non vides : %+v", cfg)
	}
}

func TestLoadErrors(t *testing.T) {
	cas := map[string]map[string]string{
		"PLATFORM_URL absent":  {"POD_NAMESPACE": "ns"},
		"schéma invalide":      {"PLATFORM_URL": "ftp://x", "POD_NAMESPACE": "ns"},
		"URL sans hôte":        {"PLATFORM_URL": "https://", "POD_NAMESPACE": "ns"},
		"POD_NAMESPACE absent": {"PLATFORM_URL": "https://devzone.internal"},
	}
	for name, m := range cas {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(env(m)); err == nil {
				t.Fatal("erreur attendue")
			}
		})
	}
}

func TestLoadKeepsRegistrationTokenAndSecretName(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"PLATFORM_URL":       "http://localhost:8080",
		"POD_NAMESPACE":      "ns",
		"REGISTRATION_TOKEN": "tok",
		"SECRET_NAME":        "autre",
	}))
	if err != nil {
		t.Fatalf("Load : %v", err)
	}
	if cfg.RegistrationToken != "tok" || cfg.SecretName != "autre" {
		t.Errorf("config = %+v", cfg)
	}
}
