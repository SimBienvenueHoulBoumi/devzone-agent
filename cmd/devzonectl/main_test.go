package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bundle"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/install"
)

// nopCluster accepts everything and is always ready.
type nopCluster struct {
	applied int
	// ca : autorité écrite dans la ConfigMap de l'agent.
	ca string
}

func (n *nopCluster) Apply(context.Context, *unstructured.Unstructured) error {
	n.applied++
	return nil
}
func (n *nopCluster) Delete(context.Context, *unstructured.Unstructured) error { return nil }
func (n *nopCluster) UpsertSecretKey(context.Context, string, string, string, []byte) error {
	return nil
}
func (n *nopCluster) UpsertConfigMapKey(_ context.Context, _, _, _, value string) error {
	n.ca = value
	return nil
}
func (n *nopCluster) DeploymentReady(context.Context, string, string) (bool, error) { return true, nil }
func (n *nopCluster) Get(context.Context, *unstructured.Unstructured) (*unstructured.Unstructured, bool, error) {
	return nil, false, nil
}

// fakeArgo records the Argo CD steps instead of touching a cluster.
type fakeArgo struct {
	installed int
	repo      *bootstrap.ConfigRepo
}

func (f *fakeArgo) InstallArgoCD(context.Context) error { f.installed++; return nil }
func (f *fakeArgo) ConfigureRepo(_ context.Context, r bootstrap.ConfigRepo) error {
	f.repo = &r
	return nil
}

// useFakeArgo replaces openArgo for the test and returns the recorder.
func useFakeArgo(t *testing.T) *fakeArgo {
	t.Helper()
	f := &fakeArgo{}
	prev := openArgo
	openArgo = func(string, string) (argoInstaller, error) { return f, nil }
	t.Cleanup(func() { openArgo = prev })
	return f
}

func opener(c install.Cluster, gotCtx *string) clusterFactory {
	return func(_, kubeContext string) (install.Cluster, string, error) {
		*gotCtx = kubeContext
		return c, "resolved", nil
	}
}

func TestInstallReadsTheTokenFromStdin(t *testing.T) {
	c := &nopCluster{}
	var ctxName string
	var out bytes.Buffer
	args := []string{"agent", "install", "--platform", "https://devzone.example", "--token", "-", "--version", "v1.0.0", "--context", "lab", "--wait", "0s"}
	if err := run(context.Background(), args, strings.NewReader("tok\n"), &out, opener(c, &ctxName)); err != nil {
		t.Fatalf("install: %v", err)
	}
	if ctxName != "lab" || c.applied == 0 || !strings.Contains(out.String(), "context resolved") {
		t.Errorf("context = %q, applied = %d, out = %s", ctxName, c.applied, out.String())
	}
}

func TestInstallRefusesBadInputBeforeTouchingTheCluster(t *testing.T) {
	opened := false
	open := func(string, string) (install.Cluster, string, error) {
		opened = true
		return nil, "", errors.New("unused")
	}
	for _, args := range [][]string{
		{"agent", "install", "--platform", "http://x", "--token", "t", "--version", "v1.0.0"},
		{"agent", "install", "--platform", "https://x", "--token", "t"},
		{"agent", "install", "--platform", "https://x", "--version", "v1.0.0"},
		{"agent", "install", "--platform", "https://x", "--token", "t", "--version", "v1.0.0", "extra"},
		{"agent", "unknown"},
		{"other"},
	} {
		if err := run(context.Background(), args, strings.NewReader(""), &bytes.Buffer{}, open); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if opened {
		t.Error("the cluster was opened for invalid input")
	}
}

func TestOptInCommandsAndVersion(t *testing.T) {
	useFakeArgo(t)
	var ctxName string
	for _, cmd := range []string{"allow-bootstrap", "revoke-bootstrap"} {
		var out bytes.Buffer
		if err := run(context.Background(), []string{"agent", cmd}, nil, &out, opener(&nopCluster{}, &ctxName)); err != nil {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"version"}, nil, &out, nil); err != nil || strings.TrimSpace(out.String()) != version {
		t.Errorf("version = %q, %v", out.String(), err)
	}
}

func TestInstallWithBootstrapInstallsArgoCDAndTheConfigRepo(t *testing.T) {
	argo := useFakeArgo(t)
	tokenFile := t.TempDir() + "/token"
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var ctxName string
	var out bytes.Buffer
	args := []string{"agent", "install", "--platform", "https://devzone.example", "--token", "tok", "--version", "v1.2.3", "--wait", "0",
		"--allow-bootstrap", "--config-repo", "https://git.example/team/config.git", "--config-path", "envs/dev",
		"--config-repo-token-file", tokenFile}
	if err := run(context.Background(), args, nil, &out, opener(&nopCluster{}, &ctxName)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if argo.installed != 1 || argo.repo == nil {
		t.Fatalf("argo = %+v", argo)
	}
	r := argo.repo
	if r.URL != "https://git.example/team/config.git" || r.Branch != "main" || r.Path != "envs/dev" ||
		r.Username != "git" || r.Password != "secret-token" {
		t.Errorf("repo = %+v", *r)
	}
	if strings.Contains(out.String(), "secret-token") {
		t.Error("the repository token was printed")
	}
}

func TestInstallWithoutBootstrapSkipsArgoCD(t *testing.T) {
	argo := useFakeArgo(t)
	var ctxName string
	args := []string{"agent", "install", "--platform", "https://devzone.example", "--token", "tok", "--version", "v1.2.3", "--wait", "0"}
	if err := run(context.Background(), args, nil, &bytes.Buffer{}, opener(&nopCluster{}, &ctxName)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if argo.installed != 0 {
		t.Error("Argo CD installed without the bootstrap opt-in")
	}
}

func TestConfigRepoOptionsAreRefusedBeforeTouchingTheCluster(t *testing.T) {
	useFakeArgo(t)
	base := []string{"agent", "install", "--platform", "https://devzone.example", "--token", "tok", "--version", "v1.2.3", "--wait", "0"}
	cases := map[string][]string{
		"repo without opt-in":   {"--config-repo", "https://git.example/team/config.git"},
		"branch without repo":   {"--allow-bootstrap", "--config-branch", "dev"},
		"plain http repo":       {"--allow-bootstrap", "--config-repo", "http://git.example/team/config.git"},
		"path leaving the repo": {"--allow-bootstrap", "--config-repo", "git@git.example:team/config.git", "--config-path", "../x"},
	}
	for name, extra := range cases {
		c := &nopCluster{}
		var ctxName string
		if err := run(context.Background(), append(append([]string{}, base...), extra...), nil, &bytes.Buffer{}, opener(c, &ctxName)); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if c.applied != 0 {
			t.Errorf("%s: cluster touched before validation", name)
		}
	}
}

func TestAllowBootstrapRegistersTheConfigRepo(t *testing.T) {
	argo := useFakeArgo(t)
	var ctxName string
	args := []string{"agent", "allow-bootstrap", "--config-repo", "git@github.com:team/config.git", "--config-branch", "prod"}
	if err := run(context.Background(), args, nil, &bytes.Buffer{}, opener(&nopCluster{}, &ctxName)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if argo.installed != 1 || argo.repo == nil || argo.repo.Branch != "prod" || argo.repo.Path != "." {
		t.Errorf("argo = %+v repo = %+v", argo, argo.repo)
	}
}

func TestAllowBootstrapPassesTheAppNamespaces(t *testing.T) {
	argo := useFakeArgo(t)
	var ctxName string
	args := []string{"agent", "allow-bootstrap", "--config-repo", "https://github.com/team/config.git",
		"--config-path", "apps", "--config-app-namespaces", "devzone-argocd,team"}
	if err := run(context.Background(), args, nil, &bytes.Buffer{}, opener(&nopCluster{}, &ctxName)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if argo.repo == nil || strings.Join(argo.repo.AppNamespaces, ",") != "devzone-argocd,team" {
		t.Errorf("repo = %+v", argo.repo)
	}
	err := run(context.Background(), []string{"agent", "allow-bootstrap", "--config-app-namespaces", "x"},
		nil, &bytes.Buffer{}, opener(&nopCluster{}, &ctxName))
	if err == nil {
		t.Error("--config-app-namespaces without --config-repo was accepted")
	}
}

// fakeConsole enregistre l'ordre des étapes de console install.
type fakeConsole struct {
	steps    []string
	req      bootstrap.Request
	external []string
	// zitadelService et registry : reçus par openConsole.
	zitadelService string
	registry       string
}

func (f *fakeConsole) Apply(_ context.Context, o *unstructured.Unstructured) error {
	f.steps = append(f.steps, "apply "+o.GetKind())
	return nil
}
func (f *fakeConsole) GetSecret(_ context.Context, ns, name string) (map[string]string, bool, error) {
	// Autorité autosignée déjà émise par cert-manager, comme après l'installation du socle.
	if ns == "cert-manager" && name == bootstrap.SelfSignedCASecret {
		return map[string]string{"ca.crt": "CA PEM"}, true, nil
	}
	return nil, false, nil
}
func (f *fakeConsole) CreateSecret(context.Context, *unstructured.Unstructured) error { return nil }
func (f *fakeConsole) DeploymentReady(context.Context, string, string) (bool, error) {
	return true, nil
}
func (f *fakeConsole) Modules(context.Context) ([]bootstrap.ModuleStatus, error) {
	f.steps = append(f.steps, "modules")
	var out []bootstrap.ModuleStatus
	for _, m := range f.req.Modules {
		out = append(out, bootstrap.ModuleStatus{Name: m.Name, Sync: "Synced", Health: "Healthy"})
	}
	return out, nil
}
func (f *fakeConsole) Close() { f.steps = append(f.steps, "close") }

func (f *fakeConsole) EnsureMembers(_ context.Context, domain, namespace string) error {
	f.steps = append(f.steps, "members "+domain+" "+namespace)
	return nil
}

func (f *fakeConsole) SyncAccess(context.Context) error { return nil }

func (f *fakeConsole) Warnings() map[string]string { return nil }

func (f *fakeConsole) InstallBase(_ context.Context, req bootstrap.Request) ([]string, error) {
	f.steps = append(f.steps, "base")
	f.req = req
	return f.external, nil
}

func withConsole(t *testing.T, f *fakeConsole) {
	t.Helper()
	prev := openConsole
	openConsole = func(_, _, service, registry string) (consoleTarget, error) {
		f.zitadelService, f.registry = service, registry
		return f, nil
	}
	t.Cleanup(func() { openConsole = prev })
}

func TestConsoleInstallInstallsTheBaseThenTheConsole(t *testing.T) {
	f := &fakeConsole{}
	withConsole(t, f)
	var out strings.Builder
	if err := run(context.Background(), []string{"console", "install", "--domain", "acme.example"}, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.steps) < 4 || f.steps[0] != "base" || f.steps[1] != "modules" || f.steps[2] != "members acme.example devzone-sentinel" || f.steps[3] != "apply Namespace" {
		t.Fatalf("steps = %v, want base, health check, members account, then the console", f.steps)
	}
	if f.req.Domain != "acme.example" || len(f.req.Modules) != len(console.BaseModules) {
		t.Errorf("base request = %+v", f.req)
	}
	for _, want := range []string{"console running in namespace devzone-sentinel", "https://acme.example", "admin@devzone.zitadel.acme.example"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q: %q", want, out.String())
		}
	}
	if f.steps[len(f.steps)-1] != "close" {
		t.Errorf("the Zitadel access is not closed: %v", f.steps)
	}
}

func TestConsoleInstallRefusesBadInputBeforeTouchingTheCluster(t *testing.T) {
	for name, args := range map[string][]string{
		"no domain":      {"console", "install"},
		"invalid domain": {"console", "install", "--domain", "Not A Domain"},
		"extra argument": {"console", "install", "--domain", "acme.example", "extra"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeConsole{}
			withConsole(t, f)
			if err := run(context.Background(), args, nil, io.Discard, nil); err == nil {
				t.Fatal("accepted")
			}
			if len(f.steps) != 0 {
				t.Errorf("cluster touched: %v", f.steps)
			}
		})
	}
}

func TestConsoleInstallAdoptsTheExistingIssuerAndSSO(t *testing.T) {
	f := &fakeConsole{}
	withConsole(t, f)
	var out strings.Builder
	args := []string{"console", "install", "--domain", "devzone.internal", "--cluster-issuer", "devzone-local-ca", "--sso-namespace", "traefik"}
	if err := run(context.Background(), args, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.req.Modules {
		if m.Name == "sso" {
			t.Error("sso installed while adopting")
		}
	}
	if f.req.ClusterIssuer != "devzone-local-ca" {
		t.Errorf("cluster issuer = %q", f.req.ClusterIssuer)
	}
	if strings.Contains(out.String(), "admin@") {
		t.Errorf("adopted installation keeps its own accounts: %q", out.String())
	}
}

func TestConsoleInstallDeploysTheGivenImages(t *testing.T) {
	f := &fakeConsole{}
	withConsole(t, f)
	var out strings.Builder
	args := []string{"console", "install", "--domain", "acme.example",
		"--sentinel-image", "registry.local/devzone-sentinel:v9.9.9", "--web-image", "registry.local/devzone-sentinel-web:v9.9.9"}
	if err := run(context.Background(), args, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "registry.local/devzone-sentinel:v9.9.9") || !strings.Contains(out.String(), "registry.local/devzone-sentinel-web:v9.9.9") {
		t.Errorf("output = %q", out.String())
	}
	bad := []string{"console", "install", "--domain", "acme.example", "--web-image", "evil image"}
	f2 := &fakeConsole{}
	withConsole(t, f2)
	if err := run(context.Background(), bad, nil, io.Discard, nil); err == nil || len(f2.steps) != 0 {
		t.Errorf("invalid image accepted or cluster touched: %v %v", err, f2.steps)
	}
}

func TestConsoleInstallReachesTheAdoptedZitadelService(t *testing.T) {
	f := &fakeConsole{}
	withConsole(t, f)
	if err := run(context.Background(), []string{"console", "install", "--domain", "acme.example"}, nil, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if f.zitadelService != "devzone-zitadel" {
		t.Errorf("default zitadel service = %q", f.zitadelService)
	}
	args := []string{"console", "install", "--domain", "acme.example", "--zitadel-service", "zitadel"}
	if err := run(context.Background(), args, nil, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if f.zitadelService != "zitadel" {
		t.Errorf("adopted zitadel service = %q", f.zitadelService)
	}
}

func TestAgentUpgradeNeedsAnInstalledAgent(t *testing.T) {
	err := run(context.Background(), []string{"agent", "upgrade", "--version", "v9.9.9"}, nil, io.Discard, opener(&nopCluster{}, new(string)))
	if err == nil || !strings.Contains(err.Error(), "devzonectl agent install") {
		t.Errorf("err = %v", err)
	}
	if err := run(context.Background(), []string{"agent", "upgrade", "--version", "latest"}, nil, io.Discard, opener(&nopCluster{}, new(string))); err == nil {
		t.Error("invalid version accepted")
	}
}

type bundleCharts struct{}

func (bundleCharts) Fetch(context.Context, string, string, string) ([]byte, string, error) {
	return []byte("c"), "d", nil
}

func (bundleCharts) FetchRelease(context.Context, string) ([]byte, string, error) {
	return []byte("c"), "d", nil
}

type bundleRenderer struct{}

func (bundleRenderer) Images(_ []byte, values map[string]any, _, _ string) ([]string, error) {
	if raw, _ := json.Marshal(values); strings.Contains(string(raw), bootstrap.MirrorPlaceholder) {
		return []string{bootstrap.MirrorImage(bootstrap.MirrorPlaceholder, "example.org/app:1")}, nil
	}
	return []string{"example.org/app:1"}, nil
}

type bundleStore struct{ copied *[]string }

func (b bundleStore) Copy(_ context.Context, ref string) error {
	*b.copied = append(*b.copied, ref)
	return nil
}

func withBundle(t *testing.T, copied *[]string, platforms *[]v1.Platform) {
	prev := bundleSources
	bundleSources = func(_ string, p []v1.Platform) (bundle.ChartSource, bundle.Renderer, func() (bundle.ImageStore, error)) {
		*platforms = p
		return bundleCharts{}, bundleRenderer{}, func() (bundle.ImageStore, error) { return bundleStore{copied}, nil }
	}
	t.Cleanup(func() { bundleSources = prev })
}

func TestBundleCreateWritesTheArchive(t *testing.T) {
	var copied []string
	var platforms []v1.Platform
	withBundle(t, &copied, &platforms)
	output := filepath.Join(t.TempDir(), "devzone.tar")
	var out strings.Builder
	args := []string{"bundle", "create", "--output", output, "--modules", "traefik", "--agent-version", "v1.2.3", "--platform", "linux/amd64,linux/arm64"}
	if err := run(context.Background(), args, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatal(err)
	}
	if len(platforms) != 2 || platforms[1].Architecture != "arm64" || !slices.Contains(copied, "example.org/app:1") {
		t.Errorf("platforms %v copied %v", platforms, copied)
	}
	if !strings.Contains(out.String(), "✔ bundle "+output) {
		t.Errorf("output = %q", out.String())
	}
	entries, _ := os.ReadDir(filepath.Dir(output))
	if len(entries) != 1 {
		t.Errorf("work directory left behind: %v", entries)
	}
	if err := run(context.Background(), args, nil, io.Discard, nil); err == nil {
		t.Error("existing archive overwritten")
	}
}

func TestBundleCreateRefusesBadArguments(t *testing.T) {
	var copied []string
	var platforms []v1.Platform
	withBundle(t, &copied, &platforms)
	for _, args := range [][]string{
		{"bundle", "create"},
		{"bundle", "create", "--output", filepath.Join(t.TempDir(), "b.tar"), "--platform", "amd64", "--agent-version", "v1.2.3"},
		{"bundle", "create", "--output", filepath.Join(t.TempDir(), "b.tar"), "--modules", "evil", "--agent-version", "v1.2.3"},
	} {
		if err := run(context.Background(), args, nil, io.Discard, nil); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if len(copied) != 0 {
		t.Errorf("images copied: %v", copied)
	}
}

type recordPusher struct{ refs []string }

func (r *recordPusher) PushIndex(_ context.Context, dst string, _ v1.ImageIndex) error {
	r.refs = append(r.refs, dst)
	return nil
}
func (r *recordPusher) PushImage(_ context.Context, dst string, _ v1.Image) error {
	r.refs = append(r.refs, dst)
	return nil
}
func (r *recordPusher) PushChart(_ context.Context, dst string, _ []byte) error {
	r.refs = append(r.refs, dst)
	return nil
}

func TestBundlePushRefusesBadArgumentsBeforeTouchingTheRegistry(t *testing.T) {
	called := false
	prev := newPusher
	newPusher = func([]byte, bool) (bundle.Pusher, error) { called = true; return &recordPusher{}, nil }
	t.Cleanup(func() { newPusher = prev })
	dir := t.TempDir()
	for _, args := range [][]string{
		{"bundle", "push"},
		{"bundle", "push", "--bundle", dir},
		{"bundle", "push", "--bundle", dir, "--registry", "https://registry.corp"},
		{"bundle", "push", "--bundle", filepath.Join(dir, "absent.tar"), "--registry", "registry.corp/devzone"},
		{"bundle", "push", "--bundle", dir, "--registry", "registry.corp/devzone", "--ca-file", filepath.Join(dir, "absent.pem")},
	} {
		if err := run(context.Background(), args, nil, io.Discard, nil); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if called {
		t.Error("registry opened for invalid arguments")
	}
	if err := run(context.Background(), []string{"bundle", "push", "--bundle", dir, "--registry", "registry.corp/devzone"}, nil, io.Discard, nil); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("empty directory: %v", err)
	}
}

func TestConsoleInstallFromTheRegistry(t *testing.T) {
	f := &fakeConsole{}
	withConsole(t, f)
	var out strings.Builder
	args := []string{"console", "install", "--domain", "acme.example", "--registry", "registry.corp/devzone"}
	if err := run(context.Background(), args, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	if f.registry != "registry.corp/devzone" || f.req.Registry != "registry.corp/devzone" {
		t.Errorf("registry %q request %q", f.registry, f.req.Registry)
	}
	if !strings.Contains(out.String(), "registry.corp/devzone/ghcr.io/simbienvenuehoulboumi/devzone-sentinel:") {
		t.Errorf("console images not from the registry: %q", out.String())
	}
	if err := run(context.Background(), []string{"console", "install", "--domain", "acme.example", "--registry", "https://evil"}, nil, io.Discard, nil); err == nil {
		t.Error("invalid registry accepted")
	}
}

func TestInstallTrustsTheCAPinnedByTheConsole(t *testing.T) {
	prev := fetchCA
	t.Cleanup(func() { fetchCA = prev })
	var gotPlatform, gotPin string
	fetchCA = func(_ context.Context, platform, pin string) ([]byte, error) {
		gotPlatform, gotPin = platform, pin
		return []byte("PINNED CA"), nil
	}
	c := &nopCluster{}
	var ctxName string
	var out bytes.Buffer
	pin := strings.Repeat("ab", 32)
	args := []string{"agent", "install", "--platform", "https://devzone.example", "--token", "t", "--version", "v1.0.0", "--wait", "0s", "--ca-sha256", pin}
	if err := run(context.Background(), args, nil, &out, opener(c, &ctxName)); err != nil {
		t.Fatal(err)
	}
	if gotPlatform != "https://devzone.example" || gotPin != pin || c.ca != "PINNED CA" || !strings.Contains(out.String(), "authority checked") {
		t.Errorf("platform %q pin %q ca %q out %s", gotPlatform, gotPin, c.ca, out.String())
	}
	fetchCA = func(context.Context, string, string) ([]byte, error) { return nil, errors.New("does not match") }
	c = &nopCluster{}
	if err := run(context.Background(), args, nil, io.Discard, opener(c, &ctxName)); err == nil || c.applied != 0 {
		t.Errorf("mismatch: err %v, applied %d", err, c.applied)
	}
	both := append(args, "--ca-file", "x.pem")
	if err := run(context.Background(), both, nil, io.Discard, opener(c, &ctxName)); err == nil {
		t.Error("--ca-file with --ca-sha256 accepted")
	}
}

// consoleCluster : cluster où tourne une console qui a préparé l'enregistrement de son cluster ; l'agent
// s'enregistre dès que son manifeste est appliqué.
type consoleCluster struct {
	nopCluster
	registered bool
	token      []byte
}

func (c *consoleCluster) UpsertSecretKey(_ context.Context, _, _, key string, v []byte) error {
	if key == install.TokenKey {
		c.token = v
	}
	return nil
}

func (c *consoleCluster) Get(_ context.Context, o *unstructured.Unstructured) (*unstructured.Unstructured, bool, error) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	switch o.GetKind() + "/" + o.GetNamespace() + "/" + o.GetName() {
	case "Deployment/devzone-sentinel/sentinel":
		return &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"env": []any{map[string]any{"name": "PLATFORM_URL", "value": "https://devzone.internal"}}}},
		}}}}}, true, nil
	case "ConfigMap/devzone-sentinel/devzone-ca":
		return &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"devzone-ca.crt": "CONSOLE-CA"}}}, true, nil
	case "Secret/devzone-sentinel/sentinel-local-registration":
		return &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"token": b64("local-token")}}}, true, nil
	case "Secret/devzone-agent/devzone-agent":
		if c.registered || c.applied > 0 {
			return &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"agentToken": b64("agent")}}}, true, nil
		}
	}
	return nil, false, nil
}

func TestInstallFromConsoleRegistersTheClusterOfTheConsole(t *testing.T) {
	c := &consoleCluster{}
	var ctxName string
	var out bytes.Buffer
	args := []string{"agent", "install", "--from-console", "--context", "devzone", "--version", "v1.2.3", "--wait", "0"}
	if err := run(context.Background(), args, strings.NewReader(""), &out, opener(c, &ctxName)); err != nil {
		t.Fatal(err)
	}
	if string(c.token) != "local-token" || c.ca != "CONSOLE-CA" || c.applied == 0 {
		t.Fatalf("token %q, CA %q, applied %d", c.token, c.ca, c.applied)
	}
	if !strings.Contains(out.String(), "agent registered in the console") || strings.Contains(out.String(), "local-token") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestInstallFromConsoleLeavesARegisteredAgent(t *testing.T) {
	c := &consoleCluster{registered: true}
	var ctxName string
	var out bytes.Buffer
	if err := run(context.Background(), []string{"agent", "install", "--from-console", "--version", "v1.2.3"}, strings.NewReader(""), &out, opener(c, &ctxName)); err != nil {
		t.Fatal(err)
	}
	if c.applied != 0 || c.token != nil || !strings.Contains(out.String(), "already registered") {
		t.Fatalf("applied %d, token %q, output %s", c.applied, c.token, out.String())
	}
}

func TestInstallFromConsoleRefusesAGivenToken(t *testing.T) {
	err := run(context.Background(), []string{"agent", "install", "--from-console", "--token", "tok"}, strings.NewReader(""), io.Discard,
		func(string, string) (install.Cluster, string, error) { t.Fatal("cluster opened"); return nil, "", nil })
	if err == nil || !strings.Contains(err.Error(), "--from-console") {
		t.Fatalf("err = %v", err)
	}
}
