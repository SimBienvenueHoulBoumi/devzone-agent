package bootstrap

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// outdated installs the services, then puts GitLab and Nexus back to the versions of an earlier agent.
func outdated(t *testing.T) (*recorder, *Installer, Request) {
	t.Helper()
	rec, _, in, req := installed(t)
	values := rec.sources["devzone-gitlab"]["helm"].(map[string]any)["valuesObject"]
	setTag(values, appImage("gitlab"), "19.6.3-ce.0")
	delete(rec.sources["devzone-nexus"]["helm"].(map[string]any)["valuesObject"].(map[string]any), "image")
	rec.images = []string{"docker.io/gitlab/gitlab-ce:19.6.3-ce.0"}
	rec.volumes = []Volume{{Name: "data-devzone-gitlab-0", Bytes: 20 << 30}, {Name: "gitlab-db-1", Bytes: 10 << 30}}
	rec.jobs, rec.scaled, rec.applied = map[string]JobState{}, nil, nil
	return rec, in, req
}

func setTag(v any, repository, tag string) {
	switch v := v.(type) {
	case map[string]any:
		if r, _ := v["repository"].(string); strings.HasSuffix(r, repository) {
			v["tag"] = tag
		}
		for _, item := range v {
			setTag(item, repository, tag)
		}
	case []any:
		for _, item := range v {
			setTag(item, repository, tag)
		}
	}
}

func version(rec *recorder, module string) string {
	return serviceVersion(module, rec.sources["devzone-"+module])
}

// advance runs one pass, as KeepServices does, and returns the record of the service.
func advance(t *testing.T, in *Installer, module string) serviceUpdate {
	t.Helper()
	if err := in.advanceUpdates(context.Background(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	return in.serviceUpdates()[module]
}

func finishJob(rec *recorder, name string, st JobState) { rec.jobs[name] = st }

func TestParseUpdate(t *testing.T) {
	for params, want := range map[string]string{"module=gitlab;to=new": ToNew, "module=monitoring;to=new": ToNew,
		"module=nexus;to=previous": ToPrevious, "module=gitlab;to=19.7.0": "19.7.0",
		"module=postgresql;to=18.8": "18.8"} {
		if _, to, err := ParseUpdate(params); err != nil || to != want {
			t.Errorf("%q: to %v, err %v", params, to, err)
		}
	}
	for _, bad := range []string{"", "module=gitlab", "module=gitlab;to=19.0", "module=postgresql;to=18.8.0", "module=gitlab;to=19.0.0-ce.0", "module=gitlab;to=latest", "module=zitadel;to=new", "module=evil;to=new", "to=new"} {
		if _, _, err := ParseUpdate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestVersionsOfTheInstalledServices(t *testing.T) {
	rec, _, _ := outdated(t)
	for module, want := range map[string][2]string{
		"gitlab": {"19.6.3", knownVersion("gitlab")}, "nexus": {"3.98.3", knownVersion("nexus")},
		"monitoring": {pinned("monitoring"), ""}, "traefik": {"", ""},
	} {
		current, choices := BuiltinTried().versionsOf(module, rec.sources["devzone-"+module])
		available := ""
		if len(choices) > 0 {
			available = choices[0]
		}
		if current != want[0] || available != want[1] {
			t.Errorf("%s: %q, %q available, want %v", module, current, available, want)
		}
	}
	flawed := BuiltinTried().flawed
	if !flawed("gitlab", "19.6.3") || flawed("gitlab", "19.6.4") || flawed("gitlab", "19.10.0") || flawed("monitoring", "1.0.0") {
		t.Error("published flaws not recognised")
	}
	// An installation ahead of this agent is not offered a step back.
	if _, choices := BuiltinTried().versionsOf("nexus", map[string]any{"helm": map[string]any{"valuesObject": map[string]any{"image": map[string]any{"tag": "3.200.0-ubi"}}}}); len(choices) != 0 {
		t.Errorf("choices = %q", choices)
	}
}

// Adding a service applies the whole base again: the services in place keep their version.
func TestAnInstallationDoesNotUpdateTheServices(t *testing.T) {
	rec, in, req := outdated(t)
	if err := in.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if version(rec, "gitlab") != "19.6.3" || version(rec, "nexus") != "3.98.3" {
		t.Errorf("gitlab %s, nexus %s", version(rec, "gitlab"), version(rec, "nexus"))
	}
}

func TestUpdateCopiesTheDataThenStartsTheNewVersion(t *testing.T) {
	rec, in, req := outdated(t)
	ctx := context.Background()
	gitlab, _ := lookup("gitlab")
	if err := in.Update(ctx, gitlab, ToNew); err != nil {
		t.Fatal(err)
	}
	rec.volumes[0].InUse, rec.volumes[1].InUse = true, true
	if u := advance(t, in, "gitlab"); u.Step != StepStopping || rec.hibernated["gitlab/gitlab-db"] {
		t.Fatalf("the database stops before GitLab: %+v", u)
	}
	rec.volumes[0].InUse = false
	if u := advance(t, in, "gitlab"); u.Step != StepStopping || !rec.hibernated["gitlab/gitlab-db"] || len(rec.jobs) != 0 {
		t.Fatalf("copied while the database runs: %+v", u)
	}
	rec.volumes[1].InUse = false
	u := advance(t, in, "gitlab")
	if u.Step != StepCopying || !strings.Contains(rec.last["Job gitlab/"+u.Job], "19.6.3") {
		t.Fatalf("copy not started: %+v", u)
	}
	// Everything else waits, and the version does not move before the copy is complete.
	finishJob(rec, u.Job, JobState{})
	if u = advance(t, in, "gitlab"); u.Step != StepCopying || version(rec, "gitlab") != "19.6.3" {
		t.Fatalf("updated before the end of the copy: %+v", u)
	}
	nexus, _ := lookup("nexus")
	for name, err := range map[string]error{
		"install": in.Start(ctx, req), "remove": in.Remove(ctx, nexus, false),
		"standby": in.Standby(ctx, nexus, true), "update": in.Update(ctx, nexus, ToNew),
	} {
		if !errors.Is(err, ErrBusy) {
			t.Errorf("%s during the update: %v", name, err)
		}
	}
	// A new agent process goes on with only what the cluster remembers.
	finishJob(rec, u.Job, JobState{Done: true})
	next := NewInstaller(rec)
	next.now, next.sleep, next.zitadel, next.nexus = in.now, in.sleep, in.zitadel, in.nexus
	in = next
	if u = advance(t, in, "gitlab"); u.Step != StepApplying || u.Saved == nil || u.Saved.Version != "19.6.3" {
		t.Fatalf("after the copy: %+v", u)
	}
	// Argo CD has not placed the new version yet: started now, GitLab would first run the old one.
	if u = advance(t, in, "gitlab"); u.Step != StepApplying || slices.Contains(rec.scaled, "gitlab/devzone-gitlab=1") {
		t.Fatalf("started with the old version: %+v %v", u, rec.scaled)
	}
	rec.images = []string{"docker.io/gitlab/gitlab-ce:" + appVersion("gitlab")}
	if u = advance(t, in, "gitlab"); u.Step != StepStarting || version(rec, "gitlab") != knownVersion("gitlab") {
		t.Fatalf("not applied: %+v, version %s", u, version(rec, "gitlab"))
	}
	if rec.hibernated["gitlab/gitlab-db"] || rec.scaled[len(rec.scaled)-1] != "gitlab/devzone-gitlab=1" {
		t.Errorf("not started again: %v %v", rec.hibernated, rec.scaled)
	}
	rec.notRunning = true
	if u = advance(t, in, "gitlab"); !u.active() {
		t.Error("announced as done before it runs")
	}
	rec.notRunning = false
	if u = advance(t, in, "gitlab"); u.Step != "" || u.previous() != "19.6.3" {
		t.Fatalf("not finished: %+v", u)
	}
	if version(rec, "nexus") != "3.98.3" {
		t.Error("another service was updated")
	}
	if err := in.Update(ctx, gitlab, ToNew); !errors.Is(err, ErrNoVersion) {
		t.Errorf("up to date: %v", err)
	}

	// Going back puts the copy back, then the saved version.
	if err := in.Update(ctx, gitlab, ToPrevious); err != nil {
		t.Fatal(err)
	}
	u = advance(t, in, "gitlab")
	if u.Step != StepCopying || !strings.Contains(rec.last["Job gitlab/"+u.Job], "no complete copy") {
		t.Fatalf("copy not put back: %+v", u)
	}
	finishJob(rec, u.Job, JobState{Done: true})
	rec.images = []string{"docker.io/gitlab/gitlab-ce:19.6.3-ce.0"}
	for range 3 {
		u = advance(t, in, "gitlab")
	}
	if u.Step != "" || version(rec, "gitlab") != "19.6.3" || u.previous() != "" {
		t.Errorf("after going back: %+v, version %s", u, version(rec, "gitlab"))
	}
}

func TestAFailedCopyLeavesTheServiceAsItWas(t *testing.T) {
	rec, in, _ := outdated(t)
	gitlab, _ := lookup("gitlab")
	if err := in.Update(context.Background(), gitlab, ToNew); err != nil {
		t.Fatal(err)
	}
	u := advance(t, in, "gitlab")
	finishJob(rec, u.Job, JobState{Failed: true, Message: "not enough free space"})
	u = advance(t, in, "gitlab")
	if u.Step != StepFailed || !strings.Contains(u.Error, "not enough free space") || u.previous() != "" {
		t.Errorf("update = %+v", u)
	}
	if version(rec, "gitlab") != "19.6.3" || rec.hibernated["gitlab/gitlab-db"] || rec.scaled[len(rec.scaled)-1] != "gitlab/devzone-gitlab=1" {
		t.Errorf("not started again as it was: %s %v", version(rec, "gitlab"), rec.scaled)
	}
	if err := in.Update(context.Background(), gitlab, ToNew); err != nil {
		t.Errorf("cannot be tried again: %v", err)
	}
}

// Data put back halfway must not be started on, nor copied over the good copy.
func TestAnInterruptedReturnOnlyAllowsAnotherReturn(t *testing.T) {
	rec, in, _ := outdated(t)
	ctx := context.Background()
	gitlab, _ := lookup("gitlab")
	saved := serviceUpdate{Saved: &savedVersion{Version: "19.6.2", Source: rec.sources["devzone-gitlab"], Data: true}}
	if err := in.saveUpdates(ctx, map[string]serviceUpdate{"gitlab": saved}); err != nil {
		t.Fatal(err)
	}
	if err := in.Update(ctx, gitlab, ToPrevious); err != nil {
		t.Fatal(err)
	}
	u := advance(t, in, "gitlab")
	finishJob(rec, u.Job, JobState{Failed: true})
	if u = advance(t, in, "gitlab"); u.Step != StepFailed || !u.Torn || rec.scaled[len(rec.scaled)-1] != "gitlab/devzone-gitlab=0" {
		t.Fatalf("started on half the data: %+v %v", u, rec.scaled)
	}
	rec.asleep = map[string]bool{"devzone-gitlab": true}
	if err := in.Update(ctx, gitlab, ToNew); !errors.Is(err, ErrBusy) {
		t.Errorf("update: %v", err)
	}
	if err := in.Standby(ctx, gitlab, false); !errors.Is(err, ErrBusy) {
		t.Errorf("wake up: %v", err)
	}
	if err := in.Update(ctx, gitlab, ToPrevious); err != nil {
		t.Errorf("another return: %v", err)
	}
}

func TestAStepThatLastsTooLongEnds(t *testing.T) {
	rec, in, _ := outdated(t)
	gitlab, _ := lookup("gitlab")
	rec.volumes[0].InUse = true
	if err := in.Update(context.Background(), gitlab, ToNew); err != nil {
		t.Fatal(err)
	}
	advance(t, in, "gitlab")
	in.sleep(stepLimits[StepStopping] + time.Second)
	if u := advance(t, in, "gitlab"); u.Step != StepFailed || rec.scaled[len(rec.scaled)-1] != "gitlab/devzone-gitlab=1" {
		t.Errorf("update = %+v, scaled %v", u, rec.scaled)
	}
}

// The metrics keep no volume: nothing to stop, nothing to copy.
func TestAServiceWithoutVolumeIsUpdatedWithoutACopy(t *testing.T) {
	rec, in, _ := outdated(t)
	rec.volumes = nil
	rec.sources["devzone-monitoring"]["targetRevision"] = "1.0.0"
	m, _ := lookup("monitoring")
	if err := in.Update(context.Background(), m, ToNew); err != nil {
		t.Fatal(err)
	}
	var u serviceUpdate
	for range 3 {
		u = advance(t, in, "monitoring")
	}
	if u.Step != "" || version(rec, "monitoring") != pinned("monitoring") || len(rec.scaled) != 0 {
		t.Errorf("update = %+v, version %s, scaled %v", u, version(rec, "monitoring"), rec.scaled)
	}
}

func TestUpdateRefusals(t *testing.T) {
	rec, in, _ := outdated(t)
	ctx := context.Background()
	gitlab, _ := lookup("gitlab")
	if err := in.Update(ctx, gitlab, ToPrevious); !errors.Is(err, ErrNoVersion) {
		t.Errorf("nothing to go back to: %v", err)
	}
	rec.asleep = map[string]bool{"devzone-gitlab": true}
	if err := in.Update(ctx, gitlab, ToNew); !errors.Is(err, ErrAsleep) {
		t.Errorf("asleep: %v", err)
	}
	delete(rec.sources, "devzone-gitlab")
	if err := in.Update(ctx, gitlab, ToNew); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("absent: %v", err)
	}
	in.phase = PhaseInstalling
	if err := in.Update(ctx, gitlab, ToNew); !errors.Is(err, ErrBusy) {
		t.Errorf("during an installation: %v", err)
	}
}

// The scripts run for real on folders: what is put back is what was copied, hidden files included.
func TestTheCopyScriptsKeepEveryFile(t *testing.T) {
	root := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(script string) (string, error) {
		script = strings.NewReplacer("/data", root+"/data", "/copy", root+"/copy").Replace(script)
		// The folder of the copy also holds one named data.
		script = strings.ReplaceAll(script, root+"/copy"+root+"/data", root+"/copy/data")
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		return string(out), err
	}
	files := func() map[string]string {
		out := map[string]string{}
		_ = filepath.WalkDir(root+"/data", func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				b, _ := os.ReadFile(path)
				out[strings.TrimPrefix(path, root)] = string(b)
			}
			return err
		})
		return out
	}
	write("data/one/file", "a")
	write("data/one/.hidden", "b")
	write("data/one/..odd", "c")
	write("data/two/deep/er", "d")
	if err := os.MkdirAll(root+"/copy", 0o755); err != nil {
		t.Fatal(err)
	}
	before := files()
	if out, err := run(restoreScript); err == nil || !strings.Contains(out, "no complete copy") || !maps.Equal(files(), before) {
		t.Errorf("without a copy: %v %s", err, out)
	}
	for range 2 { // the second copy replaces the first.
		if out, err := run(copyScript); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	write("data/one/file", "changed")
	write("data/one/.new", "x")
	if err := os.RemoveAll(root + "/data/two/deep"); err != nil {
		t.Fatal(err)
	}
	if out, err := run(restoreScript); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := files(); !maps.Equal(got, before) {
		t.Errorf("after the return: %v, want %v", got, before)
	}
}

func TestTheCopyOnlyWritesWhereItMust(t *testing.T) {
	m, _ := lookup("nexus")
	volumes := []Volume{{Name: "data-devzone-nexus-nexus3-0"}}
	for back, want := range map[bool][]any{false: {false, true}, true: {true, false}} {
		job := copyJob(m, "j", "nexus3:1", volumes, back)
		containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
		var got []any
		for _, v := range containers[0].(map[string]any)["volumeMounts"].([]any) {
			got = append(got, v.(map[string]any)["readOnly"])
		}
		if !slices.Equal(got, want) {
			t.Errorf("back %v: read only = %v, want %v", back, got, want)
		}
	}
}
