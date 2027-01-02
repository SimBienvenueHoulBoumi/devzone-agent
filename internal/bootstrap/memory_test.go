package bootstrap

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

const gitlabStopped, nexusStopped = "gitlab/devzone-gitlab=0", "nexus/devzone-nexus-nexus3=0"

func policy(t *testing.T, in *Installer, params string) {
	t.Helper()
	p, err := ParseMemoryPolicy(params)
	if err != nil {
		t.Fatal(err)
	}
	if err := in.SetMemoryPolicy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func TestParseMemoryPolicy(t *testing.T) {
	p, err := ParseMemoryPolicy("memory=on;limit=80")
	if err != nil || !p.Automatic || p.Limit != 80 {
		t.Fatalf("%+v %v", p, err)
	}
	for _, bad := range []string{"", "memory=on", "memory=yes;limit=80", "memory=on;limit=0", "memory=on;limit=100", "memory=on;limit=x", "on;limit=80"} {
		if _, err := ParseMemoryPolicy(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, taken := lookup(policyKey); taken {
		t.Errorf("a module is called %q, like the policy", policyKey)
	}
}

// Nobody configures a service before it takes too much memory: it must sleep without being asked.
func TestUnusedServicesSleepWithoutAnySetting(t *testing.T) {
	c, in, pass := watched(t)
	pass(0)
	pass(automaticIdle - time.Minute)
	if len(c.scaled) != 0 {
		t.Fatalf("stopped too early: %v", c.scaled)
	}
	pass(time.Minute)
	if got := slices.Sorted(slices.Values(c.scaled)); !slices.Equal(got, []string{gitlabStopped, nexusStopped}) {
		t.Errorf("scaled = %v", got)
	}
	if st := in.memoryStatus(); st == nil || !st.Automatic || st.Limit != defaultLimit || st.Total != 100 {
		t.Errorf("status = %+v", st)
	}
}

func TestShortOfMemoryTheLargestUnusedServiceGoesFirst(t *testing.T) {
	c, _, pass := watched(t)
	c.used = defaultLimit
	c.usages = map[string]Usage{"gitlab": {Memory: 3000}, "nexus": {Memory: 1000}}
	pass(0)
	pass(tightIdle - time.Minute)
	if len(c.scaled) != 0 {
		t.Fatalf("stopped too early: %v", c.scaled)
	}
	pass(time.Minute)
	if !slices.Equal(c.scaled, []string{gitlabStopped}) {
		t.Fatalf("scaled = %v, want GitLab alone", c.scaled)
	}
	// Enough memory is back: the other one keeps its usual delay.
	c.asleep, c.used = map[string]bool{"devzone-gitlab": true}, defaultLimit-1
	pass(time.Minute)
	if slices.Contains(c.scaled, nexusStopped) {
		t.Error("Nexus stopped although memory was back")
	}
}

func TestAChosenDelayIsNeverShortened(t *testing.T) {
	c, in, pass := watched(t)
	configure(t, in, "module=gitlab;idle=7200;economy=off")
	configure(t, in, "module=nexus;idle=0;economy=off")
	c.used = 99
	pass(0)
	pass(2*time.Hour - time.Minute)
	if len(c.scaled) != 0 {
		t.Errorf("scaled = %v", c.scaled)
	}
}

func TestTheAutomaticManagementCanBeTurnedOff(t *testing.T) {
	c, in, pass := watched(t)
	configure(t, in, "module=gitlab;idle=3600;economy=off")
	policy(t, in, "memory=off;limit=80")
	c.used = 99
	pass(0)
	pass(maxIdle)
	if !slices.Equal(c.scaled, []string{gitlabStopped}) {
		t.Fatalf("scaled = %v, want GitLab alone, by its own setting", c.scaled)
	}
	if st := in.memoryStatus(); st.Automatic || st.Limit != 80 {
		t.Errorf("status = %+v", st)
	}
}

func TestAServiceGoesBackToTheAutomaticManagement(t *testing.T) {
	_, in, _ := watched(t)
	policy(t, in, "memory=on;limit=80")
	configure(t, in, "module=gitlab;idle=0;economy=off")
	if s := in.settings["gitlab"]; s.Automatic || s.Idle != 0 {
		t.Fatalf("settings = %+v", s)
	}
	configure(t, in, "module=gitlab;idle=auto;economy=auto")
	if s := in.settings["gitlab"]; !s.Automatic || s.Idle != automaticIdle {
		t.Errorf("settings = %+v", s)
	}
	if in.policy.Limit != 80 {
		t.Error("the policy is lost with the setting of a service")
	}
}

// A GitLab installed before this mode changes while it sleeps, never under its users.
func TestTheEconomicalModeWaitsForTheSleep(t *testing.T) {
	c, in, pass := watched(t)
	configure(t, in, "module=gitlab;idle=0;economy=off")
	configure(t, in, "module=gitlab;idle=auto;economy=auto")
	economical := func() bool { return strings.Contains(c.secrets["gitlab/gitlab-omnibus"]["config"], gitlabEconomyStart) }
	pass(0)
	if economical() || in.settings["gitlab"].Economy {
		t.Fatal("changed while GitLab was in use")
	}
	before := c.last["Application argocd/devzone-gitlab"]
	c.asleep = map[string]bool{"devzone-gitlab": true}
	pass(time.Minute)
	if !economical() || c.last["Application argocd/devzone-gitlab"] == before {
		t.Error("not applied during the sleep")
	}
	if slices.Contains(c.scaled, "gitlab/devzone-gitlab=1") {
		t.Error("GitLab was woken up for it")
	}
	pass(time.Minute)
	if !in.settings["gitlab"].Economy {
		t.Error("not reported")
	}
	// Taken out of this mode, then given back to the policy: the next sleep applies it again.
	c.asleep = nil
	configure(t, in, "module=gitlab;idle=0;economy=off")
	configure(t, in, "module=gitlab;idle=auto;economy=auto")
	pass(time.Minute)
	if economical() {
		t.Fatal("changed while GitLab was in use")
	}
	c.asleep = map[string]bool{"devzone-gitlab": true}
	pass(time.Minute)
	if !economical() {
		t.Error("not applied during the next sleep")
	}
}

func TestANewGitlabIsEconomical(t *testing.T) {
	rec, _, _, _ := installed(t)
	if !strings.Contains(rec.last["Secret gitlab/gitlab-omnibus"], "puma['worker_processes'] = 0") {
		t.Errorf("secret = %s", rec.last["Secret gitlab/gitlab-omnibus"])
	}
}

// waking puts Nexus to sleep, then back to starting after a visit, next to a GitLab unused for idle.
func waking(t *testing.T, idle time.Duration, prepare func(*measured, *Installer)) *measured {
	t.Helper()
	c, in, pass := watched(t)
	c.total, c.used = 10<<30, 6<<30
	c.usages = map[string]Usage{"gitlab": {Memory: 3 << 30}}
	c.asleep = map[string]bool{"devzone-nexus": true}
	if prepare != nil {
		prepare(c, in)
	}
	pass(0)
	pass(idle)
	if slices.Contains(c.scaled, gitlabStopped) {
		t.Fatal("GitLab stopped although nothing needed its memory")
	}
	c.asleep, c.unready = nil, map[string]bool{"nexus/" + nexusService: true}
	pass(0)
	return c
}

func TestAnUnusedServiceMakesRoomForTheOneBeingOpened(t *testing.T) {
	if c := waking(t, roomIdle, nil); !slices.Contains(c.scaled, gitlabStopped) {
		t.Errorf("scaled = %v, want GitLab stopped", c.scaled)
	}
}

func TestNoRoomIsMadeWithoutNeed(t *testing.T) {
	for name, tc := range map[string]struct {
		idle    time.Duration
		prepare func(*measured, *Installer)
	}{
		"in use a moment ago": {roomIdle - time.Second, nil},
		"room for both":       {roomIdle, func(c *measured, _ *Installer) { c.total = 16 << 30 }},
		"chosen delay":        {roomIdle, func(_ *measured, in *Installer) { configure(t, in, "module=gitlab;idle=3600;economy=off") }},
		"turned off":          {roomIdle, func(_ *measured, in *Installer) { policy(t, in, "memory=off;limit=70") }},
	} {
		if c := waking(t, tc.idle, tc.prepare); slices.Contains(c.scaled, gitlabStopped) {
			t.Errorf("%s: GitLab stopped", name)
		}
	}
}

func TestTheMemoryOfEveryServiceThatSleepsIsKnown(t *testing.T) {
	for module := range standbyWorkloads {
		if sleepsAlone(module) && awakeMemory[module] == 0 {
			t.Errorf("no memory for %q", module)
		}
	}
	if got := comingMemory("nexus", 5<<30); got != 0 {
		t.Errorf("coming = %d for a service already above its usual memory", got)
	}
}
