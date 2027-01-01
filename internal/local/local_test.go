package local

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

// fakeExec records every program and answers like the machine would.
type fakeExec struct {
	calls  []string
	host   string // state of the virtual machine
	fail   map[string]error
	out    map[string]string
	missed map[string]bool // programs that are not installed
	onRun  func(line string)
}

func (f *fakeExec) line(name string, args []string) string {
	return strings.TrimSpace(filepath.Base(name) + " " + strings.Join(args, " "))
}

func (f *fakeExec) answer(line string) (string, error) {
	f.calls = append(f.calls, line)
	if f.onRun != nil {
		f.onRun(line)
	}
	for prefix, err := range f.fail {
		if strings.HasPrefix(line, prefix) {
			return "", err
		}
	}
	for prefix, out := range f.out {
		if strings.HasPrefix(line, prefix) {
			return out, nil
		}
	}
	return "", nil
}

func (f *fakeExec) Output(_ context.Context, _ []string, name string, args ...string) (string, error) {
	line := f.line(name, args)
	if strings.HasPrefix(line, "minikube status") {
		return fmt.Sprintf(`{"Host":%q,"Kubelet":%q,"APIServer":%q}`, f.host, f.host, f.host), nil
	}
	return f.answer(line)
}

func (f *fakeExec) Run(_ context.Context, env []string, name string, args ...string) error {
	line := f.line(name, args)
	if strings.HasPrefix(line, "minikube") && (len(env) == 0 || !strings.Contains(env[0], ".devzone/local")) {
		return errors.New("minikube must not touch the kubeconfig of the user")
	}
	if strings.HasPrefix(line, "minikube start") {
		f.host = "Running"
	}
	if strings.HasPrefix(line, "minikube stop") {
		f.host = "Stopped"
	}
	_, err := f.answer(line)
	return err
}

func (f *fakeExec) LookPath(name string) (string, error) {
	if f.missed[filepath.Base(name)] {
		return "", errors.New("not found")
	}
	return "/bin/" + filepath.Base(name), nil
}

func (f *fakeExec) ran(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

type fakeCluster struct {
	ca    []byte
	empty bool // the cluster lost its content
	dns   int
	known map[string]string
}

func (c *fakeCluster) NodeReady(context.Context) (bool, error) { return true, nil }
func (c *fakeCluster) NamespaceExists(context.Context, string) (bool, error) {
	return !c.empty, nil
}
func (c *fakeCluster) EnsureDNS(context.Context, string) error { c.dns++; return nil }
func (c *fakeCluster) Announce(_ context.Context, r map[string]string) error {
	c.known = r
	return nil
}
func (c *fakeCluster) CA(context.Context) ([]byte, error)       { return c.ca, nil }
func (c *fakeCluster) Password(context.Context) (string, error) { return "secret", nil }

func authority(t *testing.T, isCA bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "devzone-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: isCA, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

const userHosts = "127.0.0.1 localhost\n10.0.0.1 my-server # keep me"

// bench is a machine under a temporary folder; sudo runs the real machine code there.
type bench struct {
	*Platform
	exec      *fakeExec
	cluster   *fakeCluster
	out       *bytes.Buffer
	installed int
	installEr error
}

func newBench(t *testing.T, system string) *bench {
	t.Helper()
	t.Setenv("MINIKUBE_HOME", "")
	launchdRetry = 0
	root, home := t.TempDir(), t.TempDir()
	for path, content := range map[string]string{"/etc/hosts": userHosts, "/proc/meminfo": "MemTotal: 32000000 kB\n", "/run/systemd/system/x": "",
		"/usr/local/share/ca-certificates/other.crt": "other"} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(root+path), 0o755), os.WriteFile(root+path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	self := filepath.Join(home, "devzonectl")
	if err := os.WriteFile(self, []byte("program"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := &fakeExec{host: "", fail: map[string]error{}, missed: map[string]bool{}, out: map[string]string{
		"sysctl -n kern.hv_support": "1\n", "sysctl -n hw.memsize": "34359738368\n",
		"df": "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1 1 209715200 1% /\n"}}
	b := &bench{exec: e, cluster: &fakeCluster{ca: authority(t, true)}, out: &bytes.Buffer{}}
	b.Platform = New(Platform{Name: DefaultName, Domain: DefaultDomain, HTTPPort: DefaultHTTPPort, HTTPSPort: DefaultHTTPSPort,
		MachineAccess: true, Yes: true, OS: system, Home: home, UID: 501, Self: self, Exec: e, In: strings.NewReader(""), Out: b.out,
		Machine: Machine{OS: system, Root: root, Exec: e}, Poll: time.Millisecond,
		Open:    func(string, string) (Cluster, error) { return b.cluster, nil },
		Install: func(context.Context, string, string, []string) error { b.installed++; return b.installEr }})
	b.CPUs = 10
	b.busy = func(string) bool { return false }
	b.probe = func(context.Context, string, string, []byte) error { return nil }
	e.onRun = func(line string) {
		if strings.HasPrefix(line, "sudo") && strings.Contains(line, " machine apply ") {
			ca, _ := os.ReadFile(b.caFile())
			if err := b.Machine.Apply(context.Background(), Access{Domain: b.Domain, HTTPPort: b.HTTPPort, HTTPSPort: b.HTTPSPort, CA: ca}, []byte("program")); err != nil {
				t.Errorf("machine apply: %v", err)
			}
		}
		if strings.HasPrefix(line, "sudo") && strings.HasSuffix(line, " machine remove") {
			if err := b.Machine.Remove(context.Background()); err != nil {
				t.Errorf("machine remove: %v", err)
			}
		}
		if strings.HasPrefix(line, "minikube start") {
			_ = os.WriteFile(filepath.Join(b.profileDir(), "config.json"), []byte("{}"), 0o644)
		}
	}
	return b
}

func (b *bench) hosts(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(b.Machine.hostsFile())
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func systems(t *testing.T, f func(t *testing.T, system string)) {
	for _, system := range []string{"darwin", "linux"} {
		t.Run(system, func(t *testing.T) { f(t, system) })
	}
}

func TestUpInstallsThenChangesNothingTheSecondTime(t *testing.T) {
	systems(t, func(t *testing.T, system string) {
		b := newBench(t, system)
		b.Modules = []string{"gitlab"}
		if err := b.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		if b.installed != 1 || b.exec.ran("minikube start") != 1 || b.exec.ran("sudo") != 1 {
			t.Fatalf("installed %d times, calls: %v", b.installed, b.exec.calls)
		}
		hosts := b.hosts(t)
		if !strings.HasPrefix(hosts, userHosts+"\n") || !strings.Contains(hosts, "127.0.0.1 grafana.devzone.internal\n") {
			t.Errorf("hosts = %q", hosts)
		}
		if err := b.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Reinstalling would put an updated console back to older versions, and sudo would ask for nothing.
		if b.installed != 1 || b.exec.ran("minikube start") != 1 || b.exec.ran("sudo") != 1 || b.hosts(t) != hosts {
			t.Errorf("second run changed something: installed %d, calls %v", b.installed, b.exec.calls)
		}
	})
}

// The console links to Argo CD: right after a restart it still answered 503 while devzone was said to be running.
func TestUpWaitsForArgoCDButDoesNotNeedIt(t *testing.T) {
	for name, answersAfter := range map[string]int{"slow": 3, "never": -1} {
		t.Run(name, func(t *testing.T) {
			b, calls := newBench(t, "linux"), 0
			b.argoWait = 50 * time.Millisecond
			b.probe = func(_ context.Context, _, host string, _ []byte) error {
				if host != "argocd."+b.Domain {
					return nil
				}
				if calls++; answersAfter < 0 || calls < answersAfter {
					return errors.New("503")
				}
				return nil
			}
			if err := b.Up(t.Context()); err != nil {
				t.Fatal(err)
			}
			if calls < 3 {
				t.Errorf("Argo CD asked %d times, want it waited for", calls)
			}
			if warned := strings.Contains(b.out.String(), "Argo CD does not answer yet"); warned != (answersAfter < 0) {
				t.Errorf("warned = %v, output:\n%s", warned, b.out)
			}
		})
	}
}

func TestUpResumesAnInterruptedInstallation(t *testing.T) {
	b := newBench(t, "linux")
	b.installEr = errors.New("network down")
	b.Modules = []string{"gitlab", "nexus"}
	if err := b.Up(t.Context()); err == nil || !strings.Contains(err.Error(), "resume with: devzonectl up"+resumeModules(b.Modules)) {
		t.Fatalf("err = %v", err)
	}
	b.installEr = nil
	if err := b.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.installed != 2 || b.exec.ran("minikube start") != 1 {
		t.Errorf("installed %d, calls %v", b.installed, b.exec.calls)
	}
}

func TestStopThenUpKeepsTheInstallation(t *testing.T) {
	systems(t, func(t *testing.T, system string) {
		b := newBench(t, system)
		if err := errors.Join(b.Up(t.Context()), b.Stop(t.Context())); err != nil {
			t.Fatal(err)
		}
		if b.exec.host != "Stopped" || exists(b.forwardUnit()) || b.exec.ran("minikube delete") != 0 {
			t.Fatalf("host %s, calls %v", b.exec.host, b.exec.calls)
		}
		b.Modules = []string{"nexus"}
		if err := b.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		if b.installed != 1 || b.exec.ran("minikube start") != 2 || b.cluster.dns != 2 || !strings.Contains(b.out.String(), "add nexus from the Services page") {
			t.Errorf("installed %d, output %s", b.installed, b.out)
		}
	})
}

// Why: site.yml uses the same profile name; its data must survive any devzonectl command.
func TestAPlatformFromElsewhereIsNeverTouched(t *testing.T) {
	b := newBench(t, "darwin")
	if err := errors.Join(os.MkdirAll(b.profileDir(), 0o755), os.WriteFile(filepath.Join(b.profileDir(), "config.json"), []byte("{}"), 0o644)); err != nil {
		t.Fatal(err)
	}
	for name, command := range map[string]func(context.Context) error{"up": b.Up, "stop": b.Stop, "delete": b.Delete, "password": b.Password} {
		if err := command(t.Context()); !errors.Is(err, ErrForeign) {
			t.Errorf("%s: %v, want ErrForeign", name, err)
		}
	}
	if len(b.exec.calls) != 0 || b.installed != 0 || b.hosts(t) != userHosts {
		t.Errorf("calls %v", b.exec.calls)
	}
}

func TestAnUnreadyMachineIsRefusedBeforeAnyChange(t *testing.T) {
	for name, tc := range map[string]struct {
		system string
		break_ func(b *bench)
		want   string
	}{
		"no virtualization": {"darwin", func(b *bench) { b.exec.out["sysctl -n kern.hv_support"] = "0" }, "virtualization"},
		"no homebrew":       {"darwin", func(b *bench) { b.exec.missed["brew"], b.exec.missed["minikube"] = true, true }, "Homebrew"},
		"no docker":         {"linux", func(b *bench) { b.exec.fail["docker info"] = errors.New("denied") }, "Docker"},
		"no systemd":        {"linux", func(b *bench) { os.RemoveAll(b.Machine.path("/run/systemd")) }, "systemd"},
		"little memory":     {"darwin", func(b *bench) { b.exec.out["sysctl -n hw.memsize"] = "8589934592" }, "8 GB of memory"},
		"full disk":         {"linux", func(b *bench) { b.exec.out["df"] = "x\n/dev/x 1 1 1048576 1% /\n" }, "1 GB of free disk"},
		"few processors":    {"linux", func(b *bench) { b.CPUs = 2 }, "2 processors"},
		"port 443 used":     {"darwin", func(b *bench) { b.busy = func(a string) bool { return strings.HasSuffix(a, ":443") } }, "port 443"},
		"names of site.yml": {"darwin", func(b *bench) {
			_ = os.WriteFile(b.Machine.hostsFile(), []byte(foreignHosts+"\n"), 0o644)
		}, "another installation"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, tc.system)
			tc.break_(b)
			before := b.hosts(t)
			err := b.Up(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if b.installed+b.exec.ran("minikube")+b.exec.ran("sudo")+b.exec.ran("brew") != 0 || exists(b.markerFile()) || b.hosts(t) != before {
				t.Errorf("something changed: %v", b.exec.calls)
			}
		})
	}
}

func TestNothingHappensWithoutConsent(t *testing.T) {
	for _, answer := range []string{"", "n\n", "maybe\n"} {
		b := newBench(t, "darwin")
		b.Yes, b.In = false, strings.NewReader(answer)
		if err := b.Up(t.Context()); err == nil || b.exec.ran("minikube") != 0 || exists(b.markerFile()) {
			t.Errorf("answer %q: %v, calls %v", answer, err, b.exec.calls)
		}
	}
	b := newBench(t, "darwin")
	if err := b.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.Yes, b.In = false, strings.NewReader("yes\n")
	if err := b.Delete(t.Context()); err == nil || b.exec.ran("minikube delete") != 0 {
		t.Errorf("delete accepted yes instead of the name: %v", err)
	}
}

func TestDeleteRemovesOnlyWhatUpAdded(t *testing.T) {
	systems(t, func(t *testing.T, system string) {
		b := newBench(t, system)
		if err := b.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		b.Yes, b.In = false, strings.NewReader("devzone\n")
		if err := b.Delete(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := b.hosts(t); got != userHosts+"\n" {
			t.Errorf("hosts = %q", got)
		}
		if b.Machine.Present() || exists(b.dir()) || exists(b.profileDir()) || exists(b.forwardUnit()) {
			t.Error("something of devzone is left")
		}
		if !exists(b.Machine.path("/usr/local/share/ca-certificates/other.crt")) || exists(b.Machine.path("/usr/local/share/ca-certificates/"+trustedName)) {
			t.Error("wrong certificates removed")
		}
		b.Yes = true
		if err := b.Up(t.Context()); err != nil {
			t.Errorf("up after delete: %v", err)
		}
	})
}

func TestARefusedPasswordKeepsThePlatformOnDelete(t *testing.T) {
	b := newBench(t, "darwin")
	if err := b.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.exec.fail["sudo"] = errors.New("exit status 1")
	if err := b.Delete(t.Context()); err == nil || b.exec.ran("minikube delete") != 0 || !exists(b.markerFile()) {
		t.Errorf("err %v, calls %v", err, b.exec.calls)
	}
}

// Why: a restart has already wiped a cluster once; its data must come back and nothing be installed over it.
func TestAClusterThatComesBackEmptyIsRestored(t *testing.T) {
	b := newBench(t, "darwin")
	if err := errors.Join(b.Up(t.Context()), b.Stop(t.Context())); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(b.disk()), 0o755), os.WriteFile(b.disk(), []byte("data"), 0o644)); err != nil {
		t.Fatal(err)
	}
	run := b.exec.onRun
	b.exec.onRun = func(line string) {
		run(line)
		if strings.HasPrefix(line, "cp -c") {
			_ = os.WriteFile(b.diskCopy(), []byte("data"), 0o644)
		}
		if strings.HasPrefix(line, "minikube start") {
			_ = os.WriteFile(b.disk(), []byte("empty"), 0o644)
		}
	}
	b.cluster.empty = true
	err := b.Up(t.Context())
	disk, _ := os.ReadFile(b.disk())
	if err == nil || string(disk) != "data" || b.installed != 1 || b.exec.host != "Stopped" {
		t.Errorf("err %v, disk %q, installed %d, host %s", err, disk, b.installed, b.exec.host)
	}
}

func TestADegradedInstalledClusterIsNotRestarted(t *testing.T) {
	b := newBench(t, "linux")
	if err := b.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.exec.host = "Running"
	b.Exec = degraded{b.exec}
	if err := b.Up(t.Context()); err == nil || !strings.Contains(err.Error(), "answers badly") || b.exec.ran("minikube start") != 1 {
		t.Errorf("err %v, calls %v", err, b.exec.calls)
	}
}

type degraded struct{ *fakeExec }

func (d degraded) Output(ctx context.Context, env []string, name string, args ...string) (string, error) {
	if strings.HasPrefix(d.line(name, args), "minikube status") {
		return `{"Host":"Running","Kubelet":"Running","APIServer":"Stopped"}`, errors.New("exit status 2")
	}
	return d.fakeExec.Output(ctx, env, name, args...)
}

func TestWithoutMachineAccessNothingNeedsThePassword(t *testing.T) {
	b := newBench(t, "darwin")
	b.MachineAccess = false
	if err := errors.Join(os.WriteFile(b.Machine.hostsFile(), []byte(foreignHosts), 0o644), b.Up(t.Context()), b.Delete(t.Context())); err != nil {
		t.Fatal(err)
	}
	if b.exec.ran("sudo") != 0 || b.hosts(t) != foreignHosts {
		t.Errorf("calls %v", b.exec.calls)
	}
}

func TestOneCommandAtATime(t *testing.T) {
	b := newBench(t, "darwin")
	b.exec.out["ps"] = "/x/devzonectl"
	if err := errors.Join(os.MkdirAll(b.dir(), 0o755), os.WriteFile(filepath.Join(b.dir(), "lock"), []byte("42"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := b.Up(t.Context()); err == nil || !strings.Contains(err.Error(), "process 42") {
		t.Fatalf("err = %v", err)
	}
	b.exec.fail["ps"] = errors.New("no such process")
	if err := b.Up(t.Context()); err != nil {
		t.Errorf("lock of a dead process not taken over: %v", err)
	}
}

func TestInvalidChoicesAreRefused(t *testing.T) {
	for name, change := range map[string]func(b *bench){
		"root":            func(b *bench) { b.UID = 0 },
		"windows":         func(b *bench) { b.OS = "windows" },
		"unknown service": func(b *bench) { b.Modules = []string{"harbor"} },
		"path as name":    func(b *bench) { b.Name = "../x" },
		"hosts injection": func(b *bench) { b.Domain = "a.test\n1.2.3.4 bank.com" },
		"tiny memory":     func(b *bench) { b.MemoryGB = 2 },
	} {
		b := newBench(t, "darwin")
		change(b)
		if err := b.Up(t.Context()); err == nil || len(b.exec.calls) != 0 {
			t.Errorf("%s accepted: %v", name, b.exec.calls)
		}
	}
}

// Why: the printed commands left out the options; after a restart, the advised up was refused for another domain.
func TestPrintedCommandsTargetThisPlatform(t *testing.T) {
	custom := Platform{Name: "lab", Domain: "lab.test", MachineAccess: true}
	noAccess := custom
	noAccess.MachineAccess = false
	for _, c := range []struct {
		p          Platform
		verb, want string
	}{
		{Platform{Name: DefaultName, Domain: DefaultDomain, MachineAccess: true}, "up", "devzonectl up"},
		{custom, "up", "devzonectl up --name lab --domain lab.test"},
		{custom, "password", "devzonectl password --name lab"},
		{noAccess, "up", "devzonectl up --name lab --domain lab.test --no-machine-access"},
		{noAccess, "delete", "devzonectl delete --name lab --no-machine-access"},
		{noAccess, "stop", "devzonectl stop --name lab"},
	} {
		if got := c.p.command(c.verb); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

func resumeModules(modules []string) string {
	if len(modules) == 0 {
		return ""
	}
	return " --modules " + strings.Join(modules, ",")
}

// Why: a console installed before the daily check never learns that a version exists; up tells it, and changes nothing else.
func TestUpAnnouncesItsVersionsToAnInstalledConsole(t *testing.T) {
	b := newBench(t, "darwin")
	b.Release = map[string]string{"agent": "v1.2.3"}
	if err := b.Up(t.Context()); err != nil || b.cluster.known != nil {
		t.Fatalf("a new console needs no announcement: %v, %v", b.cluster.known, err)
	}
	if err := b.Up(t.Context()); err != nil || b.cluster.known["agent"] != "v1.2.3" || b.installed != 1 {
		t.Errorf("announced %v, installed %d, %v", b.cluster.known, b.installed, err)
	}
}

func TestAnnounceCreatesThenReplaces(t *testing.T) {
	k := Kube{cs: fake.NewClientset()}
	for _, v := range []string{"v1.0.0", "v1.1.0"} {
		if err := k.Announce(t.Context(), bootstrap.Release(v)); err != nil {
			t.Fatal(err)
		}
		cm, err := k.cs.CoreV1().ConfigMaps(ConsoleNamespace).Get(t.Context(), bootstrap.ReleaseConfigMap, metav1.GetOptions{})
		if err != nil || cm.Data["agent"] != v || cm.Data["sentinel"] == "" || cm.Data["web"] == "" {
			t.Errorf("%v, %v", cm.Data, err)
		}
	}
}

func TestTheClusterLeavesRoomForAService(t *testing.T) {
	for name, tc := range map[string]struct {
		total, chosen int
		modules       []string
		want          int
	}{
		"16 GB machine":       {total: 16, want: 8},
		"16 GB with GitLab":   {total: 16, modules: []string{"gitlab"}, want: 11},
		"small machine":       {total: 10, want: 6},
		"32 GB machine":       {total: 32, want: 16},
		"large machine":       {total: 128, want: 16},
		"chosen by the user":  {total: 32, chosen: 7, want: 7},
		"unreadable machine":  {total: 0, want: 6},
		"more than half used": {total: 24, modules: []string{"gitlab", "nexus", "monitoring"}, want: 16},
	} {
		p := &Platform{totalGB: tc.total, MemoryGB: tc.chosen, Modules: tc.modules}
		if got := p.memoryGB(); got != tc.want {
			t.Errorf("%s: %d GB, want %d", name, got, tc.want)
		}
	}
}
