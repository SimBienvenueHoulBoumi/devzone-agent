package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// measured is a cluster whose activity is set by the test.
type measured struct {
	*recorder
	requests map[string]float64
	usages   map[string]Usage
	err      error
	// used: memory of the cluster in use, out of total (100 when unset).
	used, total int64
	// unready: services that are starting, as namespace/name.
	unready map[string]bool
}

func (m *measured) WorkloadReady(ctx context.Context, namespace, name string) (bool, error) {
	if m.unready[namespace+"/"+name] {
		return false, nil
	}
	return m.recorder.WorkloadReady(ctx, namespace, name)
}

func (m *measured) Requests(context.Context) (map[string]float64, error) { return m.requests, m.err }
func (m *measured) ClusterMemory(context.Context) (int64, int64, error) {
	return m.used, cmp.Or(m.total, 100), nil
}
func (m *measured) Usages(context.Context) (map[string]Usage, error) { return m.usages, nil }

// watched is a platform with GitLab and Nexus in place, and a clock moved by the test.
func watched(t *testing.T) (*measured, *Installer, func(time.Duration)) {
	t.Helper()
	rec, _, in, _ := installed(t)
	rec.scaled = nil
	c := &measured{recorder: rec, requests: map[string]float64{"gitlab-devzone-gitlab-80@kubernetes": 5, "nexus-x": 1}, usages: map[string]Usage{}}
	in.cluster = c
	now := time.Now()
	in.now = func() time.Time { return now }
	return c, in, func(d time.Duration) {
		t.Helper()
		now = now.Add(d)
		if _, err := in.watchStandby(context.Background(), slog.New(slog.DiscardHandler)); err != nil && c.err == nil {
			t.Fatal(err)
		}
	}
}

func configure(t *testing.T, in *Installer, params string) {
	t.Helper()
	m, s, err := ParseSettings(params)
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Configure(context.Background(), m, s); err != nil {
		t.Fatal(err)
	}
}

func TestParseSettings(t *testing.T) {
	m, s, err := ParseSettings("module=gitlab;idle=7200;economy=on")
	if err != nil || m.Name != "gitlab" || s.Idle != 2*time.Hour || !s.Economy {
		t.Fatalf("%s %+v %v", m.Name, s, err)
	}
	for _, bad := range []string{"", "module=gitlab", "module=gitlab;idle=7200", "module=gitlab;idle=60;economy=on", "module=gitlab;idle=-7200;economy=on",
		"module=gitlab;idle=99999999;economy=on", "module=gitlab;idle=7200;economy=max", "module=zitadel;idle=7200;economy=off",
		"module=gitlab;economy=on;idle=7200", "module=gitlab;7200;on"} {
		if _, _, err := ParseSettings(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestAnUnusedServiceGoesToSleep(t *testing.T) {
	c, in, pass := watched(t)
	configure(t, in, "module=gitlab;idle=3600;economy=off")
	configure(t, in, "module=nexus;idle=0;economy=off")
	pass(0)
	pass(59 * time.Minute)
	if len(c.scaled) != 0 {
		t.Fatalf("stopped too early: %v", c.scaled)
	}
	pass(time.Minute)
	if !slices.Equal(c.scaled, []string{"gitlab/devzone-gitlab=0"}) {
		t.Fatalf("scaled = %v, want GitLab alone: Nexus never sleeps", c.scaled)
	}
	if c.last["IngressRoute devzone-agent/devzone-wake-gitlab"] == "" {
		t.Error("no waiting page in front of the sleeping service")
	}
}

func TestAServiceInUseStaysAwake(t *testing.T) {
	for name, use := range map[string]func(*measured){
		"visited":             func(c *measured) { c.requests["gitlab-devzone-gitlab-80@kubernetes"]++ },
		"traefik restarted":   func(c *measured) { c.requests["gitlab-devzone-gitlab-80@kubernetes"] = 0 },
		"working by itself":   func(c *measured) { c.usages["gitlab"] = Usage{CPUMilli: workingCPU} },
		"activity unreadable": func(c *measured) { c.err = errors.New("no traefik") },
	} {
		t.Run(name, func(t *testing.T) {
			c, in, pass := watched(t)
			configure(t, in, "module=gitlab;idle=3600;economy=off")
			configure(t, in, "module=nexus;idle=0;economy=off")
			pass(0)
			pass(50 * time.Minute)
			use(c)
			pass(10 * time.Minute)
			pass(0)
			if len(c.scaled) != 0 {
				t.Errorf("scaled = %v", c.scaled)
			}
		})
	}
	t.Run("another operation", func(t *testing.T) {
		c, in, pass := watched(t)
		configure(t, in, "module=gitlab;idle=3600;economy=off")
		pass(0)
		in.work.Lock()
		pass(2 * time.Hour)
		in.work.Unlock()
		if len(c.scaled) != 0 {
			t.Errorf("scaled = %v", c.scaled)
		}
	})
	t.Run("never, chosen for each service", func(t *testing.T) {
		c, in, pass := watched(t)
		configure(t, in, "module=gitlab;idle=0;economy=off")
		configure(t, in, "module=nexus;idle=0;economy=off")
		c.used = 99
		pass(0)
		pass(maxIdle)
		if len(c.scaled) != 0 {
			t.Errorf("scaled = %v", c.scaled)
		}
	})
}

func TestAVisitWakesTheService(t *testing.T) {
	c, in, pass := watched(t)
	c.asleep = map[string]bool{"devzone-gitlab": true}
	pass(0)
	ctx := context.Background()
	door := in.Door(ctx, func(context.Context) bool { return true }, slog.New(slog.DiscardHandler))
	visit := func(host string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/group/project", nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		door.ServeHTTP(w, r)
		return w
	}
	woken := func() bool {
		for range 50 {
			in.mu.Lock()
			busy := in.waking["gitlab"]
			in.mu.Unlock()
			if !busy {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return slices.Contains(c.scaled, "gitlab/devzone-gitlab=1")
	}
	visit("gitlab.example.org", map[string]string{"Sec-Fetch-Mode": "cors"})
	visit("gitlab.example.org", map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Purpose": "prefetch"})
	visit("nexus.example.org", nil)
	check := httptest.NewRequest(http.MethodHead, "https://gitlab.example.org/users/sign_in", nil)
	door.ServeHTTP(httptest.NewRecorder(), check)
	if woken() {
		t.Fatal("woken up by a tab left open, a page loaded in advance, a check or another service")
	}
	w := visit("gitlab.example.org", map[string]string{"Sec-Fetch-Mode": "navigate", "Accept": "text/html", "Accept-Language": "fr-FR"})
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Refresh") == "" || !strings.Contains(w.Body.String(), "GitLab démarre") {
		t.Errorf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	if !woken() {
		t.Fatal("a visit did not wake GitLab")
	}
	// Until it answers, the waiting page stays; then its visits go back to it.
	c.asleep, c.notRunning = nil, true
	pass(0)
	if !in.doorOpen("gitlab") {
		t.Error("the waiting page left before GitLab was ready")
	}
	c.notRunning = false
	pass(0)
	if in.doorOpen("gitlab") || c.last["IngressRoute devzone-agent/devzone-wake-gitlab"] != "" {
		t.Error("the waiting page is still in front of GitLab")
	}
}

func TestGitAndNpmWakeTheServiceToo(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://gitlab.example.org/a.git/info/refs", nil)
	if !wakes(r) {
		t.Error("a client that is not a browser does not wake the service")
	}
}

func TestTheEconomicalModeChangesGitlabAndNothingElse(t *testing.T) {
	c, in, _ := watched(t)
	config := func() string { return c.secrets["gitlab/gitlab-omnibus"]["config"] }
	configure(t, in, "module=gitlab;idle=0;economy=off")
	before, source := config(), c.last["Application argocd/devzone-gitlab"]
	configure(t, in, "module=gitlab;idle=0;economy=on")
	if got := c.last["Secret gitlab/gitlab-omnibus"]; !strings.Contains(got, "puma['worker_processes'] = 0") {
		t.Errorf("secret = %s", got)
	}
	if got := c.last["Application argocd/devzone-gitlab"]; got == source || !strings.Contains(got, economyAnnotation) {
		t.Error("GitLab is not restarted with its new settings")
	}
	if gitlabEconomy(gitlabEconomy(before, true), false) != before || gitlabEconomy(gitlabEconomy(before, true), true) != gitlabEconomy(before, true) {
		t.Error("the settings do not come back as they were")
	}
	nexus, _ := lookup("nexus")
	if err := in.Configure(context.Background(), nexus, ServiceSettings{Economy: true}); !errors.Is(err, ErrNoSetting) {
		t.Errorf("nexus: %v", err)
	}
}

func TestParseRequests(t *testing.T) {
	out := map[string]float64{}
	err := parseRequests(strings.NewReader(`# HELP x
traefik_entrypoint_requests_total{code="200",entrypoint="web"} 9
traefik_service_requests_total{code="200",method="GET",protocol="http",service="gitlab-devzone-gitlab-80@kubernetes"} 601
traefik_service_requests_total{code="302",method="GET",protocol="http",service="gitlab-devzone-gitlab-80@kubernetes"} 1.9e+01
traefik_service_requests_total{code="200",method="HEAD",protocol="http",service="gitlab-devzone-gitlab-80@kubernetes"} 5000
`), out)
	if err != nil || sumRequests(out, "gitlab") != 620 || sumRequests(out, "nexus") != 0 {
		t.Errorf("%v %v", out, err)
	}
	if err := parseRequests(strings.NewReader(requestsMetric+"broken\n"), out); err == nil {
		t.Error("a line that cannot be read was ignored")
	}
}

// Updating the agent every day must not keep an unused service awake for ever.
func TestARestartOfTheAgentKeepsTheDelay(t *testing.T) {
	for name, tt := range map[string]struct {
		visits float64
		want   int
	}{"still unused": {0, 1}, "visited meanwhile": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			c, in, pass := watched(t)
			configure(t, in, "module=gitlab;idle=3600;economy=off")
			configure(t, in, "module=nexus;idle=0;economy=off")
			pass(0)
			pass(10 * time.Minute)
			saved := c.last["ConfigMap argocd/"+activityConfigMap]
			if saved == "" {
				t.Fatal("the last activity is not kept")
			}
			pass(10 * time.Minute)
			if c.last["ConfigMap argocd/"+activityConfigMap] != saved {
				t.Error("written again without any change")
			}
			// Another agent starts on the same cluster.
			c.requests["gitlab-devzone-gitlab-80@kubernetes"] += tt.visits
			in.activities, in.savedActivity = nil, nil
			pass(45 * time.Minute)
			if len(c.scaled) != tt.want {
				t.Errorf("scaled = %v", c.scaled)
			}
		})
	}
}

// A new optional service says how its memory is managed: it sleeps, or there is a reason not to.
func TestEveryOptionalServiceManagesItsMemory(t *testing.T) {
	for _, d := range descriptions {
		_, on := alwaysOn[d.Name]
		if sleeps := standbyWorkloads[d.Name][1] != ""; d.Offered && sleeps == on {
			t.Errorf("%s: add it to standbyWorkloads, or to alwaysOn with the reason", d.Name)
		}
	}
}

func TestAServicePutToSleepByHandWaitsForAnAdministrator(t *testing.T) {
	c, in, pass := watched(t)
	ctx := context.Background()
	gitlab, _ := lookup("gitlab")
	door := in.Door(ctx, func(context.Context) bool { return true }, slog.New(slog.DiscardHandler))
	visit := func(accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://gitlab.example.org/", nil)
		r.Header.Set("Accept", accept)
		r.Header.Set("Accept-Language", "fr")
		w := httptest.NewRecorder()
		door.ServeHTTP(w, r)
		time.Sleep(20 * time.Millisecond)
		return w
	}
	pass(0)
	if err := in.Standby(ctx, gitlab, true); err != nil {
		t.Fatal(err)
	}
	c.asleep, c.held = map[string]bool{"devzone-gitlab": true}, map[string]bool{"devzone-gitlab": true}
	c.scaled = nil
	check := func(when string) {
		t.Helper()
		page := visit("text/html").Body.String()
		if !strings.Contains(page, "GitLab est en veille") || !strings.Contains(page, `href="https://example.org/services"`) {
			t.Errorf("%s: %s", when, page)
		}
		if tool := visit("*/*").Body.String(); !strings.Contains(tool, "administrator") {
			t.Errorf("%s: %s", when, tool)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if slices.Contains(c.scaled, "gitlab/devzone-gitlab=1") {
			t.Errorf("%s: a visit woke up a service put to sleep by hand", when)
		}
	}
	check("right away")
	in.held = nil // the agent restarts
	pass(0)
	check("after a restart")
	if err := in.Standby(ctx, gitlab, false); err != nil {
		t.Fatal(err)
	}
	if page := visit("text/html").Body.String(); !strings.Contains(page, "GitLab démarre") {
		t.Errorf("woken up by an administrator: %s", page)
	}
}

func TestOnlyAnAutomaticSleepEndsWithAVisit(t *testing.T) {
	gitlab, _ := lookup("gitlab")
	if wakesOnVisit(standbyApplication(gitlab, true, false)) || !wakesOnVisit(standbyApplication(gitlab, true, true)) {
		t.Error("the kind of sleep is not written on the Application")
	}
}
