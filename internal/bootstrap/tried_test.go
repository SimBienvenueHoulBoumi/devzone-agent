package bootstrap

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func list(revision int, tags ...TriedVersion) Tried {
	return Tried{Revision: revision, Services: map[string]TriedService{"gitlab": {Fixed: "19.7.1", Versions: tags}}}
}

func TestBuiltinTriedVersionsAreValid(t *testing.T) {
	b := BuiltinTried()
	if b.Revision < 1 {
		t.Error("versions.yaml: revision missing")
	}
	for name, app := range versions.Apps {
		if b.tag(name, knownVersion(name)) != app.Tag {
			t.Errorf("%s: the installed tag %s is not among the tried ones", name, app.Tag)
		}
		for _, v := range app.Tried {
			if !triedTag.MatchString(v.Tag) || older(cleanVersion(v.Tag), app.Fixed) {
				t.Errorf("%s: %s is invalid or has a published flaw", name, v.Tag)
			}
		}
	}
}

func TestChoicesFollowTheStepsOfThePublisher(t *testing.T) {
	l := list(9, TriedVersion{Tag: "19.6.4-ce.0", From: "19.5.0"}, TriedVersion{Tag: "19.8.0-ce.0", From: "19.7.0"},
		TriedVersion{Tag: "19.7.1-ce.0", From: "19.6.0"})
	for current, want := range map[string][]string{
		"19.4.0": nil, "19.5.2": {"19.6.4"}, "19.6.4": {"19.7.1"}, "19.7.0": {"19.8.0", "19.7.1"}, "19.8.0": nil, "": nil,
	} {
		if got := l.choices("gitlab", current); !slices.Equal(got, want) {
			t.Errorf("from %q: %v, want %v", current, got, want)
		}
	}
	if !l.flawed("gitlab", "19.7.0") || l.flawed("gitlab", "19.7.1") {
		t.Error("the flaws of the published list are ignored")
	}
}

func TestParseTriedRefusesWhatItCannotTrust(t *testing.T) {
	ok, err := ParseTried([]byte(`{"revision":3,"services":{"evil":{"fixed":"x"},"nexus":{"fixed":"3.99.0","versions":[{"tag":"3.99.4-ubi"}]}}}`))
	if err != nil || len(ok.Services) != 1 {
		t.Fatalf("%+v, %v", ok, err)
	}
	for name, raw := range map[string]string{
		"no revision": `{"services":{}}`,
		"other image": `{"revision":3,"services":{"nexus":{"fixed":"3.99.0","versions":[{"tag":"evil/nexus3:3.99.4"}]}}}`,
		"latest":      `{"revision":3,"services":{"nexus":{"fixed":"3.99.0","versions":[{"tag":"latest"}]}}}`,
		"digest":      `{"revision":3,"services":{"nexus":{"fixed":"3.99.0","versions":[{"tag":"3.99.4@sha256:00"}]}}}`,
		"bad step":    `{"revision":3,"services":{"nexus":{"fixed":"3.99.0","versions":[{"tag":"3.99.4","from":"old"}]}}}`,
		"not json":    `<html>`,
	} {
		if _, err := ParseTried([]byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAnOlderListIsRefused(t *testing.T) {
	in := NewInstaller(&recorder{})
	if in.SetTried(list(versions.Revision)) {
		t.Error("a list no newer than the one of the agent was taken")
	}
	if !in.SetTried(list(versions.Revision+2)) || in.SetTried(list(versions.Revision+1)) || in.triedVersions().Revision != versions.Revision+2 {
		t.Error("a published list went backwards")
	}
}

// A version published after this agent is installed on request, and nothing puts the service back to an older one.
func TestAPublishedVersionIsInstalledAndKept(t *testing.T) {
	rec, in, req := outdated(t)
	ctx := context.Background()
	in.SetTried(list(versions.Revision+1, TriedVersion{Tag: "19.6.4-ce.0"}, TriedVersion{Tag: "19.6.9-ce.0"}))
	gitlab, _ := lookup("gitlab")
	for _, to := range []string{"19.6.5", "19.6.3", "19.6.2"} {
		if err := in.Update(ctx, gitlab, to); !errors.Is(err, ErrNoVersion) {
			t.Errorf("%s: %v", to, err)
		}
	}
	if err := in.Update(ctx, gitlab, "19.6.9"); err != nil {
		t.Fatal(err)
	}
	// The list may change while the service is being updated: the chosen version stays.
	in.SetTried(list(versions.Revision + 2))
	for range 8 {
		u := in.serviceUpdates()["gitlab"]
		if !u.active() {
			break
		}
		if u.Step == StepCopying {
			finishJob(rec, u.Job, JobState{Done: true})
			rec.images = []string{"docker.io/gitlab/gitlab-ce:19.6.9-ce.0"}
		}
		advance(t, in, "gitlab")
	}
	if u := in.serviceUpdates()["gitlab"]; u.Step != "" || version(rec, "gitlab") != "19.6.9" {
		t.Fatalf("%+v, version %s", u, version(rec, "gitlab"))
	}
	if err := in.Run(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := version(rec, "gitlab"); got != "19.6.9" {
		t.Errorf("a new installation of the base moved GitLab to %s", got)
	}
}

// The offline bundle only holds the images of the versions of this agent.
func TestTheOfflineBundleOffersItsOwnVersionsOnly(t *testing.T) {
	in := NewInstaller(&recorder{})
	if err := in.SetRegistry("registry.corp/devzone"); err != nil {
		t.Fatal(err)
	}
	if in.SetTried(list(versions.Revision + 1)) {
		t.Error("a published list was taken")
	}
	for name, s := range in.triedVersions().Services {
		if len(s.Versions) != 1 || s.Versions[0].Tag != appVersion(name) {
			t.Errorf("%s: %+v", name, s.Versions)
		}
	}
}
