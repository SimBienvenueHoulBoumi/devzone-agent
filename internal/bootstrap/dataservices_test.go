package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var dataServiceNames = []string{"postgresql", "mysql", "mongodb", "rabbitmq", "kafka"}

// withDataServices installs the five services on an adopted platform, with its sign-in.
func withDataServices(t *testing.T) (*recorder, *roleZitadel, *Installer) {
	t.Helper()
	rec, z, in, _ := adoptedGitlab(t)
	req, err := ParseRequest("modules=traefik,cloudnative-pg," + strings.Join(dataServiceNames, ",") + ";domain=example.org")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	in.finish(nil)
	if w := in.Warnings(); len(w) != 0 {
		t.Fatalf("warnings = %v", w)
	}
	return rec, z, in
}

func sourceOf(t *testing.T, rec *recorder, module string) string {
	t.Helper()
	raw, err := json.Marshal(rec.sources["devzone-"+module])
	if err != nil || len(raw) < 10 {
		t.Fatalf("%s: no application (%v)", module, err)
	}
	return string(raw)
}

func TestDataServicesNeverShowTheirPassword(t *testing.T) {
	rec, _, _ := withDataServices(t)
	for _, name := range dataServiceNames {
		secret := rec.secrets[name+"/"+accessSecret]
		if secret["username"] != dataServiceUsers[name] || len(secret["password"]) < 20 {
			t.Fatalf("%s: no generated account", name)
		}
		if strings.Contains(sourceOf(t, rec, name), secret["password"]) {
			t.Errorf("%s: the password is in the application", name)
		}
	}
	if s := rec.secrets["kafka/"+accessSecret]; !strings.Contains(s[kafkaJAAS], `user_admin="`+s["password"]+`"`) {
		t.Error("Kafka does not know its account")
	}
}

func TestWebPagesAreOnlyPublishedBehindTheSignIn(t *testing.T) {
	rec, z, _ := withDataServices(t)
	for name, role := range dataServiceRoles {
		source := sourceOf(t, rec, name)
		if !strings.Contains(source, name+".example.org") || !strings.Contains(source, "-sso-"+role.Key+"@kubernetescrd") {
			t.Errorf("%s: not published behind the sign-in: %s", name, source)
		}
		if !contains(z.roles, role.Key) {
			t.Errorf("%s: role not created", role.Key)
		}
		values, _ := json.Marshal(ModuleValues(mustLookup(t, name), Request{Domain: "example.org"}))
		if strings.Contains(string(values), `"ingress":{"`+name) {
			t.Errorf("%s: published without a sign-in", name)
		}
	}
	for _, name := range []string{"postgresql", "mysql", "mongodb"} {
		if strings.Contains(sourceOf(t, rec, name), "example.org") {
			t.Errorf("%s has a public address", name)
		}
	}
}

func mustLookup(t *testing.T, name string) Module {
	t.Helper()
	m, ok := lookup(name)
	if !ok {
		t.Fatalf("no module %s", name)
	}
	return m
}

// The page of Kafka has no password: only the entry point may reach it, and its listener stays inside the pod.
func TestTheKafkaPageIsClosedToTheCluster(t *testing.T) {
	values := dataServiceValues("kafka", Request{Domain: "example.org"}, true)
	rules, _, _ := unstructured.NestedSlice(values, "networkpolicies", "kafka", "rules", "ingress")
	for _, r := range rules {
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), "8080") && !strings.Contains(string(raw), `"kubernetes.io/metadata.name":"traefik"`) {
			t.Errorf("the page is open: %s", raw)
		}
	}
	if len(rules) != 2 {
		t.Errorf("rules = %v", rules)
	}
	env := kafkaEnv()
	if l := env["KAFKA_LISTENERS"].(string); !strings.Contains(l, "PAGE://127.0.0.1:") || !strings.Contains(l, "CONTROLLER://127.0.0.1:") {
		t.Errorf("a listener without a password is open: %s", l)
	}
}

// The operator deletes the volumes of a database with it: a removal that keeps the data must not delete the database.
func TestRemovingPostgreSQLKeepsItsData(t *testing.T) {
	rec, _, in := withDataServices(t)
	if s := sourceOf(t, rec, "postgresql"); !strings.Contains(s, "Delete=false,Prune=false") {
		t.Errorf("the database leaves with its application: %s", s)
	}
	if err := in.Remove(context.Background(), mustLookup(t, "postgresql"), false); err != nil {
		t.Fatal(err)
	}
	if !rec.hibernated["postgresql/"+postgresqlCluster] {
		t.Error("the removed database keeps running")
	}
}

func TestDataServicesSleepByHandOnly(t *testing.T) {
	rec, _, in := withDataServices(t)
	settings, err := in.loadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range dataServiceNames {
		if settings[name].Idle != 0 {
			t.Errorf("%s would fall asleep while an application uses it", name)
		}
		if _, _, err := ParseSettings("module=" + name + ";idle=7200;economy=off"); !errors.Is(err, ErrUnknownModule) {
			t.Errorf("%s: automatic sleep accepted (%v)", name, err)
		}
		if _, asleep, err := ParseStandby("module=" + name + ";state=asleep"); err != nil || !asleep {
			t.Errorf("%s cannot be put to sleep by hand: %v", name, err)
		}
	}
	m := mustLookup(t, "postgresql")
	for _, asleep := range []bool{true, false} {
		if err := in.Standby(context.Background(), m, asleep); err != nil {
			t.Fatal(err)
		}
		if rec.hibernated["postgresql/"+postgresqlCluster] != asleep {
			t.Errorf("asleep %t: the database did not follow", asleep)
		}
	}
}

func TestTheConsoleKnowsHowToConnect(t *testing.T) {
	for _, d := range descriptions {
		c := d.Connection
		if _, data := dataServiceUsers[d.Name]; (c != nil) != data {
			t.Errorf("%s: connection = %v", d.Name, c)
		}
		if c == nil {
			continue
		}
		raw, _ := json.Marshal(c.Env)
		if !strings.Contains(string(raw), "{password}") || !strings.Contains(string(raw), "{host}:{port}") {
			t.Errorf("%s: env = %s", d.Name, raw)
		}
		if !strings.HasPrefix(c.Host, c.Service+"."+d.Namespace+".svc") || c.Port == 0 || c.LocalPort == 0 {
			t.Errorf("%s: %+v", d.Name, c)
		}
	}
	// Kafka sends its clients the address to call back: from the machine, that must be localhost.
	if adv := kafkaEnv()["KAFKA_ADVERTISED_LISTENERS"].(string); !strings.Contains(adv, "LOCAL://localhost:9095") || connectionOf("kafka").LocalPort != 9095 {
		t.Errorf("advertised = %s", adv)
	}
}

func TestTheVersionOfADatabaseIsRead(t *testing.T) {
	m := mustLookup(t, "postgresql")
	for _, registry := range []string{"", testRegistry} {
		app := Application(m, Request{Registry: registry, tags: map[string]string{"postgresql": "18.6-system-trixie"}})
		source, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
		if got := serviceVersion("postgresql", source); got != "18.6" {
			t.Errorf("registry %q: version = %q", registry, got)
		}
	}
}
