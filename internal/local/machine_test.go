package local

import (
	"context"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

// A service added to the catalog without its name here installs, then cannot be reached from the browser.
func TestEveryPublishedServiceHasItsName(t *testing.T) {
	block := Access{Domain: "a.test"}.hosts()
	for service := range Services {
		m, err := bootstrap.ParseModule("module=" + service)
		if err != nil {
			t.Fatal(err)
		}
		host := m.Name
		if host == "monitoring" {
			host = "grafana"
		}
		if m.NeedsDomain && !strings.Contains(block, "127.0.0.1 "+host+".a.test\n") {
			t.Errorf("%s publishes %s.<domain>, unknown to the machine", m.Name, host)
		}
	}
}

func TestTheHostsBlockLeavesOtherLinesAlone(t *testing.T) {
	block := Access{Domain: "devzone.internal"}.hosts()
	for _, text := range []string{"", "a", "a\n", "a\n\nb\n"} {
		with, err := replaceBlock(text, block)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := replaceBlock(with, block)
		without, _ := replaceBlock(with+"added later\n", "")
		want := text
		if want != "" && !strings.HasSuffix(want, "\n") {
			want += "\n"
		}
		if again != with || without != want+"added later\n" {
			t.Errorf("%q: again %q, without %q", text, again, without)
		}
	}
	if _, err := replaceBlock("a\n"+hostsBegin+"\n1.1.1.1 x\n", ""); err == nil {
		t.Error("a block without its end was cut to the end of the file")
	}
}

func TestOnlyAValidAuthorityIsTrusted(t *testing.T) {
	good := authority(t, true)
	for name, ca := range map[string][]byte{"empty": nil, "text": []byte("x"), "server certificate": authority(t, false), "two certificates": append(good, good...)} {
		b := newBench(t, "darwin")
		err := b.Machine.Apply(t.Context(), Access{Domain: "a.test", HTTPPort: 2000, HTTPSPort: 2001, CA: ca}, []byte("x"))
		if err == nil || b.Machine.Present() || len(b.exec.calls) != 0 {
			t.Errorf("%s accepted", name)
		}
	}
}

// Why: a platform created again has a new authority; the machine must stop trusting the previous one.
func TestANewAuthorityReplacesTheOldOne(t *testing.T) {
	b := newBench(t, "darwin")
	apply := func(ca []byte) {
		t.Helper()
		if err := b.Machine.Apply(t.Context(), Access{Domain: "a.test", HTTPPort: 2000, HTTPSPort: 2001, CA: ca}, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	apply(b.cluster.ca)
	b.exec.out["security find-certificate"] = "SHA-1 hash: " + sha1Of(b.cluster.ca)
	apply(b.cluster.ca)
	if b.exec.ran("security delete-certificate") != 0 {
		t.Error("the same authority was removed")
	}
	apply(authority(t, true))
	if b.exec.ran("security delete-certificate -Z "+sha1Of(b.cluster.ca)) != 1 {
		t.Errorf("calls %v", b.exec.calls)
	}
	// Why: on macOS these wait for a window, even for root; devzonectl delete stayed blocked.
	if b.exec.ran("security remove-trusted-cert") != 0 || b.exec.ran("security delete-certificate -t") != 0 {
		t.Errorf("a command that opens a window ran: %v", b.exec.calls)
	}
}

func TestServiceFilesQuoteTheirArguments(t *testing.T) {
	s := service{Label: "l", Command: []string{"/Users/a & b/x", `50% "$HOME"`}, Log: "/l"}
	if err := xml.Unmarshal(s.launchd(), new(struct{})); err != nil || !strings.Contains(string(s.launchd()), "a &amp; b") {
		t.Errorf("launchd: %v\n%s", err, s.launchd())
	}
	if !strings.Contains(string(s.systemd()), `ExecStart="/Users/a & b/x" "50%% \"$$HOME\""`) {
		t.Errorf("systemd:\n%s", s.systemd())
	}
	s.System = true
	if !strings.Contains(string(s.systemd()), "DynamicUser=yes") {
		t.Error("the relay must not run as root on Linux")
	}
}

func TestTheRelayCarriesAWholeAnswer(t *testing.T) {
	body := strings.Repeat("x", 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
	defer srv.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- relay(ctx, map[string]string{addr: srv.Listener.Addr().String()}) }()
	var res *http.Response
	for range 100 {
		if res, err = http.Get("http://" + addr); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(got) != body {
		t.Errorf("%d bytes, %v", len(got), err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the relay does not stop")
	}
}

func TestABrokenForwardIsOpenedAgain(t *testing.T) {
	prev := checkInterval
	checkInterval = time.Millisecond
	defer func() { checkInterval = prev }()
	ctx, cancel := context.WithCancel(t.Context())
	var opened, closed atomic.Int32
	open := func(context.Context) (func(), <-chan error, error) {
		if opened.Add(1) == 1 {
			return nil, nil, errors.New("cluster stopped")
		}
		if opened.Load() == 4 {
			cancel()
		}
		lost := make(chan error, 1)
		if opened.Load() == 2 {
			lost <- errors.New("pod replaced")
		}
		return func() { closed.Add(1) }, lost, nil
	}
	if err := supervise(ctx, open, func(context.Context) error { return errors.New("broken") }, io.Discard); err != nil {
		t.Fatal(err)
	}
	if opened.Load() != 4 || closed.Load() != 3 {
		t.Errorf("opened %d, closed %d", opened.Load(), closed.Load())
	}
}

func TestADownloadWithAWrongDigestIsNotInstalled(t *testing.T) {
	sum := "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881" // sha256 of "x"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.sha256":
			_, _ = io.WriteString(w, sum+"\n")
		case "/bad.sha256":
			_, _ = io.WriteString(w, strings.Repeat("0", 64))
		case "/empty.sha256":
		default:
			_, _ = io.WriteString(w, "x")
		}
	}))
	defer srv.Close()
	for name, ok := range map[string]bool{"good": true, "bad": false, "empty": false} {
		dest := filepath.Join(t.TempDir(), "bin", "minikube")
		err := download(t.Context(), srv.URL+"/"+name, dest)
		info, stat := os.Stat(dest)
		if (err == nil) != ok || (stat == nil) != ok || (ok && info.Mode().Perm() != 0o755) {
			t.Errorf("%s: %v, %v", name, err, stat)
		}
	}
}

// Why: the agent and the services reach the console by its public name; without the rule none of them registers.
func TestTheClusterResolvesTheDomainOnce(t *testing.T) {
	const corefile = ".:53 {\n    errors\n    ready\n    forward . /etc/resolv.conf\n}\n"
	cs := fake.NewClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "coredns"}, Data: map[string]string{"Corefile": corefile}})
	k := Kube{cs: cs}
	for range 2 {
		if err := k.EnsureDNS(t.Context(), "devzone.internal"); err != nil {
			t.Fatal(err)
		}
	}
	cm, err := cs.CoreV1().ConfigMaps("kube-system").Get(t.Context(), "coredns", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(corefile, "ready\n", "ready\n    rewrite name regex (.*\\.)?devzone\\.internal\\.?$ devzone-traefik.traefik.svc.cluster.local answer auto\n", 1)
	if cm.Data["Corefile"] != want {
		t.Errorf("Corefile =\n%s", cm.Data["Corefile"])
	}
	if _, err := corefileWith("something else", "a.test"); err == nil {
		t.Error("an unknown configuration was changed")
	}
}

// Why: up once announced a console that still answered 500; TLS alone does not prove that it works.
func TestAStartingConsoleIsNotReady(t *testing.T) {
	status := http.StatusInternalServerError
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://elsewhere.invalid/")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	addr := srv.Listener.Addr().String()
	if err := probeHTTP(t.Context(), addr, "example.com", ca); err == nil {
		t.Error("a 500 answer counted as ready")
	}
	status = http.StatusFound
	if err := probeHTTP(t.Context(), addr, "example.com", ca); err != nil {
		t.Errorf("sign-in redirect refused: %v", err)
	}
	if err := probeHTTP(t.Context(), addr, "example.com", authority(t, true)); err == nil {
		t.Error("another authority accepted")
	}
}
