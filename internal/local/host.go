package local

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	// diskSize : taille maximale du disque du cluster (il grossit avec l'usage).
	diskSize = "60g"
	// minFreeDiskGB : place libre exigée avant de créer un cluster.
	minFreeDiskGB = 40
	// hostReserveGB : mémoire laissée au système et aux programmes de l'utilisateur.
	hostReserveGB = 4
	minCPUs       = 4
)

// cpus : au plus six processeurs, deux restent au système.
func (p *Platform) cpus() int { return max(2, min(6, p.CPUs-2)) }

// preflight vérifie la machine avant toute modification et donne tous les refus d'un coup. Pour une plateforme déjà
// créée, la place et la mémoire sont acquises : seuls les moyens de la démarrer sont vérifiés.
func (p *Platform) preflight(ctx context.Context, created bool, memoryErr error) error {
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf("  ✖ "+format, args...)) }

	switch p.OS {
	case "darwin":
		if v, err := p.Exec.Output(ctx, nil, "sysctl", "-n", "kern.hv_support"); err != nil || strings.TrimSpace(v) != "1" {
			add("virtualization is not available on this Mac")
		}
		if _, err := p.brew(); err != nil && !p.hasTools() {
			add("Homebrew is needed to install minikube and QEMU: https://brew.sh")
		}
	case "linux":
		if !exists(filepath.Join(p.Machine.Root, "/run/systemd/system")) {
			add("systemd is needed for the background services")
		}
		if _, err := p.Exec.Output(ctx, nil, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
			add("Docker must be running and usable without sudo: https://docs.docker.com/engine/install/ (%v)", err)
		}
	}
	if p.MachineAccess {
		if foreign, err := p.Machine.foreign(); err != nil {
			add("%v", err)
		} else if foreign {
			add("this machine already uses the devzone names of another installation: %v", ErrForeign)
		}
		if !p.Machine.Present() {
			for _, port := range []string{"80", "443"} {
				if p.busy("127.0.0.1:" + port) {
					add("port %s is already used by another program: stop it first", port)
				}
			}
		}
	}
	if !exists(p.forwardUnit()) {
		for _, port := range []int{p.HTTPPort, p.HTTPSPort} {
			if p.busy("127.0.0.1:" + strconv.Itoa(port)) {
				add("port %d is already used by another program: stop it first", port)
			}
		}
	}
	if !created {
		if p.CPUs < minCPUs {
			add("%d processors: devzone needs at least %d", p.CPUs, minCPUs)
		}
		if memoryErr != nil {
			add("cannot read the memory of this machine: %v", memoryErr)
		} else if need := p.neededGB() + hostReserveGB; p.totalGB < need {
			add("%d GB of memory: this choice needs %d GB (%d for devzone, %d for your system). Choose fewer services", p.totalGB, need, p.neededGB(), hostReserveGB)
		}
		if free, err := p.diskFreeGB(ctx); err != nil {
			add("cannot read the free disk space: %v", err)
		} else if free < minFreeDiskGB {
			add("%d GB of free disk space: devzone needs %d GB", free, minFreeDiskGB)
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("this machine is not ready, nothing was changed:\n%w", errors.Join(problems...))
}

// memoryTotalGB : arrondi, une machine de 16 Go sous Linux en annonce un peu moins.
func (p *Platform) memoryTotalGB(ctx context.Context) (int, error) {
	if p.OS == "darwin" {
		out, err := p.Exec.Output(ctx, nil, "sysctl", "-n", "hw.memsize")
		if err != nil {
			return 0, err
		}
		n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		return int((n + 1<<29) >> 30), err
	}
	f, err := os.Open(filepath.Join(p.Machine.Root, "/proc/meminfo"))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		if fields := strings.Fields(s.Text()); len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			return int((kb + 1<<19) >> 20), err
		}
	}
	return 0, errors.New("MemTotal not found")
}

func (p *Platform) diskFreeGB(ctx context.Context) (int, error) {
	out, err := p.Exec.Output(ctx, []string{"LC_ALL=C"}, "df", "-Pk", p.Home)
	if err != nil {
		return 0, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 6 {
		return 0, fmt.Errorf("unexpected df output")
	}
	kb, err := strconv.ParseInt(fields[3], 10, 64)
	return int(kb >> 20), err
}

// toolDirs : dossiers où chercher les outils quand le PATH ne les contient pas.
func (p *Platform) toolDirs() []string {
	return []string{filepath.Join(p.Home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"}
}

func (p *Platform) find(name string) (string, error) {
	if path, err := p.Exec.LookPath(name); err == nil {
		return path, nil
	}
	for _, d := range p.toolDirs() {
		if path, err := p.Exec.LookPath(filepath.Join(d, name)); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s not found", name)
}

func (p *Platform) brew() (string, error) { return p.find("brew") }

func qemuName() string {
	if runtime.GOARCH == "arm64" {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

func (p *Platform) hasTools() bool {
	_, err := p.find("minikube")
	if p.OS == "darwin" {
		_, qemu := p.find(qemuName())
		err = errors.Join(err, qemu)
	}
	return err == nil
}

// ensureTools installe ce qui manque : Homebrew sous macOS, binaire officiel vérifié sous Linux (aucune dépendance
// au gestionnaire de paquets de la distribution).
func (p *Platform) ensureTools(ctx context.Context) error {
	if p.hasTools() {
		return nil
	}
	if p.OS == "darwin" {
		brew, err := p.brew()
		if err != nil {
			return err
		}
		p.say("… installing minikube and QEMU with Homebrew")
		if err := p.Exec.Run(ctx, []string{"HOMEBREW_NO_AUTO_UPDATE=1"}, brew, "install", "minikube", "qemu"); err != nil {
			return fmt.Errorf("brew install minikube qemu: %w", err)
		}
	} else {
		p.say("… installing minikube %s", bootstrap.LocalVersion("minikube"))
		url := "https://storage.googleapis.com/minikube/releases/" + bootstrap.LocalVersion("minikube") + "/minikube-linux-" + runtime.GOARCH
		if err := download(ctx, url, filepath.Join(p.Home, ".local", "bin", "minikube")); err != nil {
			return fmt.Errorf("minikube: %w", err)
		}
	}
	if !p.hasTools() {
		return errors.New("minikube is still missing after its installation")
	}
	return nil
}

// download enregistre un programme dont l'empreinte publiée à côté (url.sha256) est vérifiée.
func download(ctx context.Context, url, dest string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	sum, err := get(ctx, url+".sha256", 1<<10)
	if err != nil {
		return err
	}
	data, err := get(ctx, url, 512<<20)
	if err != nil {
		return err
	}
	got := sha256.Sum256(data)
	if want := strings.Fields(string(sum)); len(want) == 0 || want[0] != hex.EncodeToString(got[:]) {
		return fmt.Errorf("%s: wrong digest, nothing installed", url)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return writeFile(dest, data, 0o755)
}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s: too large", url)
	}
	return data, err
}

// portBusy : un programme répond déjà sur l'adresse.
func portBusy(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
