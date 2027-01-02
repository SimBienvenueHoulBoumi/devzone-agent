package bootstrap

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// hosted is a measured cluster that knows its machines.
type hosted struct {
	*measured
	nodes int
}

func (h *hosted) AgentImage(context.Context) (string, int, error) { return "agent:v1", h.nodes, nil }

// cacheJobs names the Jobs started to free the cache.
func cacheJobs(c *measured) (names []string) {
	for _, a := range c.applied {
		if strings.HasPrefix(a, "Job/devzone-free-cache-") {
			names = append(names, strings.TrimPrefix(a, "Job/"))
		}
	}
	return names
}

// onMachine is the watched platform on a cluster with that many machines.
func onMachine(t *testing.T, nodes int) (*measured, *Installer, func(time.Duration)) {
	t.Helper()
	c, in, pass := watched(t)
	in.cluster = &hosted{c, nodes}
	c.jobs = map[string]JobState{}
	return c, in, pass
}

func TestTheCacheGoesBeforeAService(t *testing.T) {
	c, _, pass := onMachine(t, 1)
	c.used = 50
	pass(0)
	pass(tightIdle)
	if jobs := cacheJobs(c); len(jobs) != 0 || len(c.scaled) != 0 {
		t.Fatalf("memory is not short: jobs %v, scaled %v", jobs, c.scaled)
	}
	c.used = 80
	pass(time.Minute)
	if jobs := cacheJobs(c); len(jobs) != 1 || len(c.scaled) != 0 {
		t.Fatalf("jobs %v, scaled %v: want the cache alone", jobs, c.scaled)
	}
	c.jobs[cacheJobs(c)[0]] = JobState{Done: true}
	pass(time.Minute)
	if len(c.scaled) != 0 {
		t.Fatalf("service stopped before the measure shows the effect: %v", c.scaled)
	}
	pass(cacheSettled)
	if !slices.Contains(c.scaled, gitlabStopped) || len(cacheJobs(c)) != 1 {
		t.Errorf("still short: scaled %v, jobs %v; want GitLab stopped and a single Job", c.scaled, cacheJobs(c))
	}
}

func TestTheCacheIsFreedOnceAServiceHasStopped(t *testing.T) {
	for name, stop := range map[string]func(*Installer) error{
		"removed": func(in *Installer) error { m, _ := lookup("nexus"); return in.Remove(context.Background(), m, false) },
		"asleep":  func(in *Installer) error { m, _ := lookup("nexus"); return in.Standby(context.Background(), m, true) },
	} {
		t.Run(name, func(t *testing.T) {
			c, in, pass := onMachine(t, 1)
			c.used = 10
			if err := stop(in); err != nil {
				t.Fatal(err)
			}
			pass(time.Minute)
			if jobs := cacheJobs(c); len(jobs) != 0 {
				t.Fatalf("freed while the service was stopping: %v", jobs)
			}
			pass(cacheSettled)
			pass(time.Minute)
			pass(2 * cacheInterval)
			if jobs := cacheJobs(c); len(jobs) != 1 {
				t.Errorf("jobs = %v, want one", jobs)
			}
		})
	}
}

func TestTheCacheIsLeftAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		nodes   int
		prepare func(*measured, *Installer)
		want    int
	}{
		"several machines":  {3, func(*measured, *Installer) {}, 0},
		"management is off": {1, func(_ *measured, in *Installer) { policy(t, in, "memory=off;limit=70") }, 0},
		"installing":        {1, func(_ *measured, in *Installer) { in.phase = PhaseApplying }, 0},
		"already failed":    {1, func(_ *measured, in *Installer) { in.cache.off = true }, 0},
	} {
		c, in, pass := onMachine(t, tc.nodes)
		c.used = 90
		tc.prepare(c, in)
		pass(0)
		if jobs := cacheJobs(c); len(jobs) != tc.want {
			t.Errorf("%s: jobs = %v", name, jobs)
		}
	}
}

func TestAMachineThatCannotFreeItsCacheIsNotAskedAgain(t *testing.T) {
	c, _, pass := onMachine(t, 1)
	c.used = 90
	pass(0)
	c.jobs[cacheJobs(c)[0]] = JobState{Failed: true, Message: "this system cannot free the cache of the pods"}
	pass(time.Minute)
	pass(2 * cacheInterval)
	if jobs := cacheJobs(c); len(jobs) != 1 {
		t.Errorf("jobs = %v, want one", jobs)
	}
}

// The Job sees the control groups of the machine and nothing else, without any privilege.
func TestTheCacheJobHasNoPrivilege(t *testing.T) {
	c, _, pass := onMachine(t, 1)
	c.used = 90
	pass(0)
	job := c.last["Job devzone-agent/"+cacheJobs(c)[0]]
	for _, want := range []string{`"drop":["ALL"]`, `"allowPrivilegeEscalation":false`, `"automountServiceAccountToken":false`, `"path":"/sys/fs/cgroup"`, `"image":"agent:v1"`} {
		if !strings.Contains(job, want) {
			t.Errorf("%s missing from %s", want, job)
		}
	}
	if strings.Contains(job, "privileged") || strings.Count(job, "hostPath") != 1 {
		t.Errorf("too many rights: %s", job)
	}
}
