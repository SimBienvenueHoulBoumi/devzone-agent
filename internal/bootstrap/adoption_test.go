package bootstrap

import (
	"context"
	"errors"
	"fmt"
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
	simulateClock(in)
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
	simulateClock(in)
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
	simulateClock(in)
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

// Why: on a local machine nothing gives Traefik a public address; a service added later from the console must not
// put Traefik back behind a load balancer, which would never become healthy.
func TestInternalIngressIsKeptForLaterRequests(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	simulateClock(in)
	owner, _ := ParseRequest("modules=traefik;domain=example.org")
	owner.SSONamespace, owner.InternalIngress = "sso", true
	if _, err := in.resolveAdoption(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	local := map[string]map[string]string{adoptionKey: {adoptionSSO: "sso", adoptionIngress: "true"}}
	signed, _ := ParseRequest("modules=traefik;domain=example.org")
	for name, want := range map[string]bool{"signed request on a local platform": true, "elsewhere": false} {
		// Each case sets its own state: the order of a map is random.
		rec.configMaps = nil
		if want {
			rec.configMaps = local
		}
		got, err := in.resolveAdoption(context.Background(), signed)
		if err != nil {
			t.Fatal(err)
		}
		app := fmt.Sprint(Application(got.Modules[0], got).Object)
		if strings.Contains(app, "ClusterIP") != want {
			t.Errorf("%s: ClusterIP = %v, want %v", name, !want, want)
		}
	}
}
