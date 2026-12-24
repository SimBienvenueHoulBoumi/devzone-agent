package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestValidateConfigRepo(t *testing.T) {
	ok := map[string]ConfigRepo{
		"https":    {URL: "https://github.com/team/config.git"},
		"ssh url":  {URL: "ssh://git@gitlab.example:2222/team/config.git", Branch: "release/1.0"},
		"scp-like": {URL: "git@github.com:team/config.git", Path: "envs/dev/"},
		"token":    {URL: "https://github.com/team/config.git", Password: "t"},
		"ssh key":  {URL: "git@github.com:team/config.git", SSHKey: "key"},
	}
	for name, r := range ok {
		got, err := ValidateConfigRepo(r)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.Branch == "" || got.Path == "" {
			t.Errorf("%s: defaults not applied: %+v", name, got)
		}
	}
	if got, _ := ValidateConfigRepo(ok["token"]); got.Username != "git" {
		t.Errorf("default username = %q", got.Username)
	}
	if got, _ := ValidateConfigRepo(ok["scp-like"]); got.Path != "envs/dev" {
		t.Errorf("path not cleaned: %q", got.Path)
	}
	bad := map[string]ConfigRepo{
		"empty":         {},
		"http":          {URL: "http://github.com/team/config.git"},
		"file":          {URL: "file:///tmp/repo"},
		"no path":       {URL: "https://github.com"},
		"branch dots":   {URL: "https://github.com/a/b", Branch: "a..b"},
		"branch space":  {URL: "https://github.com/a/b", Branch: "a b"},
		"absolute path": {URL: "https://github.com/a/b", Path: "/etc"},
		"parent path":   {URL: "https://github.com/a/b", Path: "x/../../y"},
		"both creds":    {URL: "https://github.com/a/b", Password: "t", SSHKey: "k"},
	}
	for name, r := range bad {
		if _, err := ValidateConfigRepo(r); !errors.Is(err, ErrInvalidConfigRepo) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestConfigureRepoAppliesTheRepositoryThenTheRootApplication(t *testing.T) {
	rec := &recorder{}
	in := NewInstaller(rec)
	err := in.ConfigureRepo(context.Background(), ConfigRepo{URL: "https://github.com/team/config.git", Password: "t"})
	if err != nil {
		t.Fatalf("ConfigureRepo: %v", err)
	}
	want := []string{"Secret/" + ConfigRepoSecret, "Application/" + ConfigApplication}
	if len(rec.applied) != 2 || rec.applied[0] != want[0] || rec.applied[1] != want[1] {
		t.Errorf("applied = %v, want %v", rec.applied, want)
	}
	if err := in.ConfigureRepo(context.Background(), ConfigRepo{URL: "http://x/y"}); !errors.Is(err, ErrInvalidConfigRepo) {
		t.Errorf("invalid repo accepted: %v", err)
	}
}

func TestConfigObjects(t *testing.T) {
	r, _ := ValidateConfigRepo(ConfigRepo{URL: "git@github.com:team/config.git", SSHKey: "KEY", Path: "apps"})
	sec := repoSecret(r)
	if sec.GetNamespace() != ArgoNamespace || sec.GetLabels()[repoSecretTypeLabel] != "repository" {
		t.Errorf("secret metadata = %v", sec.Object["metadata"])
	}
	data := sec.Object["stringData"].(map[string]any)
	if data["sshPrivateKey"] != "KEY" || data["url"] != r.URL || data["password"] != nil {
		t.Errorf("secret data = %v", data)
	}
	app := configApplication(r)
	src := app.Object["spec"].(map[string]any)["source"].(map[string]any)
	if src["repoURL"] != r.URL || src["targetRevision"] != "main" || src["path"] != "apps" {
		t.Errorf("source = %v", src)
	}
	sync := app.Object["spec"].(map[string]any)["syncPolicy"].(map[string]any)["automated"].(map[string]any)
	if sync["prune"] != true || sync["selfHeal"] != true {
		t.Errorf("sync = %v", sync)
	}
}

func TestInstallArgoCDAppliesCRDsThenTheRest(t *testing.T) {
	rec := &recorder{notReady: 1}
	in := NewInstaller(rec)
	in.sleep = func(time.Duration) {}
	if err := in.InstallArgoCD(context.Background()); err != nil {
		t.Fatalf("InstallArgoCD: %v", err)
	}
	if len(rec.namespaces) != 1 || rec.namespaces[0] != ArgoNamespace {
		t.Errorf("namespaces = %v", rec.namespaces)
	}
	if len(rec.applied) == 0 || rec.applied[0][:25] != "CustomResourceDefinition/" {
		t.Errorf("applied = %v", rec.applied)
	}
}

// managedRecorder records the field manager of each apply.
type managedRecorder struct {
	recorder
	managers []string
}

func (m *managedRecorder) ApplyAs(ctx context.Context, manager string, obj *unstructured.Unstructured) error {
	m.managers = append(m.managers, manager+":"+obj.GetKind()+"/"+obj.GetNamespace()+"/"+obj.GetName())
	return m.Apply(ctx, obj)
}

func TestValidateConfigRepoAppNamespaces(t *testing.T) {
	r, err := ValidateConfigRepo(ConfigRepo{URL: "https://h/r.git", AppNamespaces: []string{" devzone-argocd", "", "devzone-argocd", "team"}})
	if err != nil {
		t.Fatalf("ValidateConfigRepo: %v", err)
	}
	if strings.Join(r.AppNamespaces, ",") != "devzone-argocd,team" {
		t.Errorf("AppNamespaces = %v", r.AppNamespaces)
	}
	for _, bad := range [][]string{{"argocd"}, {"Team"}, {"a_b"}, {"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}} {
		if _, err := ValidateConfigRepo(ConfigRepo{URL: "https://h/r.git", AppNamespaces: bad}); !errors.Is(err, ErrInvalidConfigRepo) {
			t.Errorf("%v accepted: %v", bad, err)
		}
	}
}

func TestConfigureRepoFollowsTheAppNamespacesUnderItsOwnManager(t *testing.T) {
	rec := &managedRecorder{}
	in := NewInstaller(rec)
	err := in.ConfigureRepo(context.Background(), ConfigRepo{URL: "https://h/r.git", AppNamespaces: []string{"devzone-argocd"}})
	if err != nil {
		t.Fatalf("ConfigureRepo: %v", err)
	}
	if strings.Join(rec.namespaces, ",") != "devzone-argocd" {
		t.Errorf("namespaces = %v", rec.namespaces)
	}
	want := []string{
		"devzone-config-repo:ConfigMap/argocd/argocd-cmd-params-cm",
		"devzone-config-repo:AppProject/argocd/default",
		"devzone-config-repo:Role/devzone-argocd/" + appNamespacesRole,
		"devzone-config-repo:RoleBinding/devzone-argocd/" + appNamespacesRole,
		"devzone-config-repo:StatefulSet/argocd/argocd-application-controller",
		"devzone-config-repo:Deployment/argocd/argocd-server",
	}
	if strings.Join(rec.managers, "\n") != strings.Join(want, "\n") {
		t.Errorf("managed applies =\n%s\nwant\n%s", strings.Join(rec.managers, "\n"), strings.Join(want, "\n"))
	}
	if last := rec.applied[len(rec.applied)-1]; last != "Application/"+ConfigApplication {
		t.Errorf("the root Application is not applied last: %v", rec.applied)
	}
	cm := cmdParams("devzone-argocd")
	if v, _, _ := unstructured.NestedString(cm.Object, "data", appNamespacesKey); v != "devzone-argocd" {
		t.Errorf("application.namespaces = %q", v)
	}
	p := defaultProject([]string{"devzone-argocd"})
	if s, _, _ := unstructured.NestedSlice(p.Object, "spec", "sourceNamespaces"); len(s) != 1 || s[0] != "devzone-argocd" {
		t.Errorf("sourceNamespaces = %v", s)
	}
}

func TestConfigureRepoWithoutAppNamespacesLeavesArgoCDAlone(t *testing.T) {
	rec := &managedRecorder{}
	if err := NewInstaller(rec).ConfigureRepo(context.Background(), ConfigRepo{URL: "https://h/r.git"}); err != nil {
		t.Fatal(err)
	}
	if len(rec.managers) != 0 || len(rec.namespaces) != 0 {
		t.Errorf("unexpected changes: %v %v", rec.managers, rec.namespaces)
	}
}

func TestCredsPrefixValidation(t *testing.T) {
	ok := []ConfigRepo{
		{URL: "https://github.com/team/config.git", Password: "t", CredsPrefix: "https://github.com/team/"},
		{URL: "git@github.com:team/config.git", SSHKey: "k", CredsPrefix: "git@github.com:team/"},
	}
	for _, r := range ok {
		if _, err := ValidateConfigRepo(r); err != nil {
			t.Errorf("%+v refused: %v", r.CredsPrefix, err)
		}
	}
	bad := []ConfigRepo{
		{URL: "https://github.com/team/config.git", CredsPrefix: "https://github.com/team/"},
		{URL: "https://github.com/team/config.git", Password: "t", CredsPrefix: "https://github.com/"},
		{URL: "https://github.com/team/config.git", Password: "t", CredsPrefix: "https://github.com/other/"},
		{URL: "https://github.com/team/config.git", Password: "t", CredsPrefix: "https://github.com/team"},
		{URL: "git@github.com:team/config.git", SSHKey: "k", CredsPrefix: "git@github.com:"},
	}
	for _, r := range bad {
		if _, err := ValidateConfigRepo(r); !errors.Is(err, ErrInvalidConfigRepo) {
			t.Errorf("%q accepted: %v", r.CredsPrefix, err)
		}
	}
}

func TestConfigureRepoAppliesTheCredentialsTemplate(t *testing.T) {
	rec := &recorder{}
	err := NewInstaller(rec).ConfigureRepo(context.Background(), ConfigRepo{
		URL: "https://github.com/team/config.git", Password: "t", CredsPrefix: "https://github.com/team/",
	})
	if err != nil {
		t.Fatalf("ConfigureRepo: %v", err)
	}
	want := "Secret/" + ConfigRepoSecret + ",Secret/" + ConfigCredsSecret + ",Application/" + ConfigApplication
	if strings.Join(rec.applied, ",") != want {
		t.Errorf("applied = %v", rec.applied)
	}
	s := credsSecret(ConfigRepo{URL: "https://github.com/team/config.git", Username: "git", Password: "t", CredsPrefix: "https://github.com/team/"})
	if s.GetLabels()[repoSecretTypeLabel] != "repo-creds" {
		t.Errorf("labels = %v", s.GetLabels())
	}
	data, _, _ := unstructured.NestedStringMap(s.Object, "stringData")
	if data["url"] != "https://github.com/team/" || data["password"] != "t" || data["type"] != "" {
		t.Errorf("stringData = %v", data)
	}
	// Le Secret du dépôt de configuration n'est pas modifié par la copie.
	if r, _, _ := unstructured.NestedString(repoSecret(ConfigRepo{URL: "https://h/r.git"}).Object, "stringData", "url"); r != "https://h/r.git" {
		t.Errorf("repository secret url = %q", r)
	}
}
