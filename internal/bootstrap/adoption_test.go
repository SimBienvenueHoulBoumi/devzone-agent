package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const adoptionKey = ArgoNamespace + "/" + adoptionConfigMap

var adopted = map[string]string{adoptionIssuer: "devzone-ca", adoptionSSO: "traefik", adoptionZitadel: "zitadel"}

// Pourquoi : un module ajouté par une instruction signée doit suivre l'autorité et le SSO choisis à l'installation.
func TestSignedRequestFollowsTheRecordedAdoption(t *testing.T) {
	rec := &recorder{helm: map[string]bool{"traefik": true, "cert-manager": true}}
	in := NewInstaller(rec)
	in.sleep = func(time.Duration) {}
	owner, _ := ParseRequest("modules=traefik,cert-manager;domain=example.org;issuer=selfsigned")
	owner.Issuer, owner.ClusterIssuer, owner.SSONamespace, owner.ZitadelService = "", "devzone-ca", "traefik", "zitadel"
	if err := in.Run(context.Background(), owner); err != nil {
		t.Fatalf("owner Run: %v", err)
	}
	signed, _ := ParseRequest("modules=traefik,nexus;domain=example.org")
	got, err := in.resolveAdoption(context.Background(), signed)
	if err != nil {
		t.Fatal(err)
	}
	if got.TLSIssuer() != "devzone-ca" || got.SSONamespace != "traefik" || got.zitadelURL() != "http://zitadel.zitadel.svc.cluster.local:8080" {
		t.Errorf("adoption = %+v (%s)", got, got.zitadelURL())
	}
}

// Pourquoi : une instruction signée avec issuer=selfsigned ne doit pas créer une seconde autorité ni un second SSO.
func TestAdoptedClusterGetsNoSecondAuthorityNorSSO(t *testing.T) {
	rec := &recorder{
		helm:       map[string]bool{"traefik": true, "cert-manager": true, "cnpg-system": true, "zitadel": true},
		configMaps: map[string]map[string]string{adoptionKey: adopted},
	}
	in := NewInstaller(rec)
	in.sleep = func(time.Duration) {}
	fake := &fakeZitadel{}
	in.zitadel = fake.api
	req, err := ParseRequest("modules=traefik,cert-manager,cloudnative-pg,zitadel,sso;domain=example.org;issuer=selfsigned")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}
	applied := strings.Join(rec.applied, ",")
	if strings.Contains(applied, "ClusterIssuer/") || strings.Contains(applied, "devzone-sso") || len(fake.calls) != 0 {
		t.Errorf("applied = %s, zitadel calls = %v", applied, fake.calls)
	}
	if !contains(in.External(), "sso") {
		t.Errorf("external = %v, want sso", in.External())
	}
}

func TestUnreadableAdoptionStopsTheInstall(t *testing.T) {
	rec := &recorder{configMapErr: errors.New("api down")}
	in := NewInstaller(rec)
	in.sleep = func(time.Duration) {}
	req, _ := ParseRequest("modules=traefik")
	if err := in.Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "adoption") {
		t.Errorf("err = %v", err)
	}
	if strings.Contains(strings.Join(rec.applied, ","), "Application/") {
		t.Errorf("module installed without knowing the adoption: %v", rec.applied)
	}
}

func TestTraefikAddressOfAnAdoptedInstall(t *testing.T) {
	for name, ips := range map[string]map[string]string{
		"devzone": {"traefik/devzone-traefik": "10.0.0.1", "traefik/traefik": "10.0.0.2"},
		"adopted": {"traefik/traefik": "10.0.0.1"},
	} {
		in := NewInstaller(&recorder{serviceIPs: ips})
		in.sleep = func(time.Duration) { t.Fatalf("%s: waited", name) }
		if ip, err := in.traefikIP(context.Background()); err != nil || ip != "10.0.0.1" {
			t.Errorf("%s: %q %v", name, ip, err)
		}
	}
}
