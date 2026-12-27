package registry

import (
	_ "embed"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

//go:embed registry.yaml
var settingsFile []byte

// Settings : réglages du registre (registry.yaml), vérifiés au chargement.
type Settings struct {
	Port         int           `json:"port"`
	Size         string        `json:"size"`
	ReadyWait    time.Duration `json:"-"`
	ReadyPoll    time.Duration `json:"-"`
	CALifetime   time.Duration `json:"-"`
	CertLifetime time.Duration `json:"-"`
	CertRenew    time.Duration `json:"-"`
	ClockSkew    time.Duration `json:"-"`
}

type rawSettings struct {
	Port         int    `json:"port"`
	Size         string `json:"size"`
	ReadyWait    string `json:"readyWait"`
	ReadyPoll    string `json:"readyPoll"`
	CALifetime   string `json:"caLifetime"`
	CertLifetime string `json:"certLifetime"`
	CertRenew    string `json:"certRenew"`
	ClockSkew    string `json:"clockSkew"`
}

// Defaults : réglages de registry.yaml ; une erreur est une erreur de construction (testée).
var Defaults = mustSettings(settingsFile)

func mustSettings(raw []byte) Settings {
	s, err := parseSettings(raw)
	if err != nil {
		panic(fmt.Sprintf("registry.yaml: %v", err))
	}
	return s
}

func parseSettings(raw []byte) (Settings, error) {
	var r rawSettings
	if err := yaml.UnmarshalStrict(raw, &r); err != nil {
		return Settings{}, err
	}
	s := Settings{Port: r.Port, Size: r.Size}
	for _, d := range []struct {
		name string
		in   string
		out  *time.Duration
	}{
		{"readyWait", r.ReadyWait, &s.ReadyWait}, {"readyPoll", r.ReadyPoll, &s.ReadyPoll},
		{"caLifetime", r.CALifetime, &s.CALifetime}, {"certLifetime", r.CertLifetime, &s.CertLifetime},
		{"certRenew", r.CertRenew, &s.CertRenew}, {"clockSkew", r.ClockSkew, &s.ClockSkew},
	} {
		v, err := time.ParseDuration(d.in)
		if err != nil || v <= 0 {
			return Settings{}, fmt.Errorf("%s %q: want a positive duration", d.name, d.in)
		}
		*d.out = v
	}
	if err := s.Check(); err != nil {
		return Settings{}, err
	}
	if s.CertRenew >= s.CertLifetime || s.CertLifetime > s.CALifetime {
		return Settings{}, fmt.Errorf("want certRenew < certLifetime <= caLifetime")
	}
	return s, nil
}

// Check vérifie port et taille (aussi après --port, --size).
func (s Settings) Check() error {
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("port %d: want 1-65535", s.Port)
	}
	if q, err := resource.ParseQuantity(s.Size); err != nil || q.Sign() <= 0 {
		return fmt.Errorf("size %q: want a positive quantity such as 50Gi", s.Size)
	}
	return nil
}
