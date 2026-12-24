package bootstrap

import (
	"context"
	"errors"
	"testing"
	"time"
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
