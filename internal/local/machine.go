package local

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // empreinte par laquelle le trousseau de macOS désigne un certificat, pas une protection
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Partie qui demande les droits root. Elle tient en une commande (devzonectl machine apply | remove), lancée par sudo.
// Le relais qui reste en marche ne lit aucun fichier de l'utilisateur et n'en exécute aucun : il utilise une copie du
// programme qui appartient à root, et ne connaît ni le cluster ni son kubeconfig.

const (
	relayLabel   = "io.devzone.local.relay"
	hostsBegin   = "# BEGIN devzone local (managed by devzonectl)"
	hostsEnd     = "# END devzone local"
	foreignHosts = "# BEGIN devzone traefik"
	keychain     = "/Library/Keychains/System.keychain"
)

// hostPrefixes : adresses des services, ceux qui s'ajoutent plus tard depuis la console compris (/etc/hosts ne
// connaît pas de joker).
var hostPrefixes = []string{"", "auth.", "zitadel.", "argocd.", "gitlab.", "nexus.", "grafana."}

var domainRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// Access : ce que la machine doit savoir de la plateforme.
type Access struct {
	Domain              string
	HTTPPort, HTTPSPort int
	CA                  []byte
}

// Validate : ces valeurs entrent dans des fichiers du système.
func (a Access) Validate() error {
	if len(a.Domain) > 200 || !domainRe.MatchString(a.Domain) {
		return fmt.Errorf("invalid domain %q", a.Domain)
	}
	for _, port := range []int{a.HTTPPort, a.HTTPSPort} {
		if port < 1024 || port > 65535 {
			return fmt.Errorf("invalid port %d: between 1024 and 65535", port)
		}
	}
	return nil
}

// authority vérifie que CA contient une seule autorité de certification en cours de validité.
func (a Access) authority() (*x509.Certificate, error) {
	block, rest := pem.Decode(a.CA)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("certificate authority: one PEM certificate expected")
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("certificate authority: %w", err)
	}
	if !c.IsCA || time.Now().After(c.NotAfter) {
		return nil, errors.New("certificate authority: not a valid authority")
	}
	return c, nil
}

func (a Access) hosts() string {
	var b strings.Builder
	b.WriteString(hostsBegin + "\n")
	for _, prefix := range hostPrefixes {
		b.WriteString("127.0.0.1 " + prefix + a.Domain + "\n")
	}
	b.WriteString(hostsEnd + "\n")
	return b.String()
}

// Machine : fichiers du système. Root est vide en service, un dossier dans les tests.
type Machine struct {
	OS, Root string
	Exec     Exec
}

func (m Machine) path(p string) string { return filepath.Join(m.Root, p) }
func (m Machine) binary() string       { return m.path("/usr/local/libexec/devzone-local/devzonectl") }
func (m Machine) savedCA() string      { return m.path("/usr/local/etc/devzone-local/ca.crt") }
func (m Machine) hostsFile() string    { return m.path("/etc/hosts") }
func (m Machine) unit() string {
	if m.OS == "darwin" {
		return m.path("/Library/LaunchDaemons/" + relayLabel + ".plist")
	}
	return m.path("/etc/systemd/system/" + relayLabel + ".service")
}

func (m Machine) relay(a Access) []byte {
	s := service{Label: relayLabel, Description: "devzone: relay of ports 80 and 443 to the local cluster", System: true,
		Command: []string{"/usr/local/libexec/devzone-local/devzonectl", "machine", "relay",
			"--http-port", strconv.Itoa(a.HTTPPort), "--https-port", strconv.Itoa(a.HTTPSPort)},
		Log: "/var/log/devzone-local-relay.log"}
	if m.OS == "darwin" {
		return s.launchd()
	}
	return s.systemd()
}

// Present : la machine porte des réglages de devzonectl, même incomplets.
func (m Machine) Present() bool {
	hosts, _ := os.ReadFile(m.hostsFile())
	return exists(m.unit()) || exists(m.binary()) || exists(m.savedCA()) || bytes.Contains(hosts, []byte(hostsBegin))
}

// foreign : les noms de devzone y sont déjà posés par une autre installation (infra-ansible).
func (m Machine) foreign() (bool, error) {
	hosts, err := os.ReadFile(m.hostsFile())
	return bytes.Contains(hosts, []byte(foreignHosts)), err
}

// UpToDate : rien à refaire ; se vérifie sans droits root, pour ne demander le mot de passe que s'il sert.
func (m Machine) UpToDate(a Access, self []byte) bool {
	same := func(path string, want []byte) bool {
		got, err := os.ReadFile(path)
		return err == nil && bytes.Equal(got, want)
	}
	hosts, err := os.ReadFile(m.hostsFile())
	return err == nil && strings.Contains(string(hosts), a.hosts()) &&
		same(m.binary(), self) && same(m.unit(), m.relay(a)) && same(m.savedCA(), a.CA)
}

// Apply pose les noms, l'autorité et le relais ; recommencer ne change rien de plus.
func (m Machine) Apply(ctx context.Context, a Access, self []byte) error {
	if err := a.Validate(); err != nil {
		return err
	}
	if _, err := a.authority(); err != nil {
		return err
	}
	if foreign, err := m.foreign(); err != nil || foreign {
		return errors.Join(err, ErrForeign)
	}
	// Autorité changée (plateforme recréée) : l'ancienne n'est plus de confiance.
	if old, err := os.ReadFile(m.savedCA()); err == nil && !bytes.Equal(old, a.CA) {
		if err := m.untrust(ctx, old); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		path string
		data []byte
		mode os.FileMode
	}{{m.binary(), self, 0o755}, {m.savedCA(), a.CA, 0o644}, {m.unit(), m.relay(a), 0o644}} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return err
		}
		if err := writeFile(f.path, f.data, f.mode); err != nil {
			return err
		}
	}
	if err := m.editHosts(a.hosts()); err != nil {
		return err
	}
	if err := m.trust(ctx); err != nil {
		return err
	}
	return m.restartRelay(ctx)
}

// Remove retire tout ce qu'Apply a posé ; ce qui manque déjà n'est pas une erreur.
func (m Machine) Remove(ctx context.Context) error {
	if m.OS == "darwin" {
		_, _ = m.Exec.Output(ctx, nil, "launchctl", "bootout", "system/"+relayLabel)
	} else {
		_, _ = m.Exec.Output(ctx, nil, "systemctl", "disable", "--now", relayLabel+".service")
	}
	if err := m.editHosts(""); err != nil {
		return err
	}
	if ca, err := os.ReadFile(m.savedCA()); err == nil {
		if err := m.untrust(ctx, ca); err != nil {
			return err
		}
	}
	err := errors.Join(removeFile(m.unit()), removeFile(m.path("/var/log/devzone-local-relay.log")),
		os.RemoveAll(filepath.Dir(m.binary())), os.RemoveAll(filepath.Dir(m.savedCA())))
	if m.OS == "linux" {
		_, reload := m.Exec.Output(ctx, nil, "systemctl", "daemon-reload")
		err = errors.Join(err, reload)
	}
	return err
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// editHosts remplace le bloc de devzonectl (vide : le retire) et laisse chaque autre ligne telle quelle.
func (m Machine) editHosts(block string) error {
	raw, err := os.ReadFile(m.hostsFile())
	if err != nil {
		return err
	}
	text, err := replaceBlock(string(raw), block)
	if err != nil {
		return fmt.Errorf("%s: %w", m.hostsFile(), err)
	}
	if text == string(raw) {
		return nil
	}
	info, err := os.Stat(m.hostsFile())
	if err != nil {
		return err
	}
	return writeFile(m.hostsFile(), []byte(text), info.Mode().Perm())
}

func replaceBlock(text, block string) (string, error) {
	start := strings.Index(text, hostsBegin)
	if start < 0 {
		if block == "" {
			return text, nil
		}
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return text + block, nil
	}
	end := strings.Index(text[start:], hostsEnd)
	if end < 0 {
		// Bloc coupé à la main : effacer jusqu'à la fin emporterait des lignes de l'utilisateur.
		return "", fmt.Errorf("the devzone block has no end line (%s): fix it by hand", hostsEnd)
	}
	rest := strings.TrimPrefix(text[start+end+len(hostsEnd):], "\n")
	return text[:start] + block + rest, nil
}

// trustStores : magasins de certificats des distributions Linux, le premier présent sert.
var trustStores = []struct {
	dir     string
	refresh []string
}{
	{"/usr/local/share/ca-certificates", []string{"update-ca-certificates"}},
	{"/etc/pki/ca-trust/source/anchors", []string{"update-ca-trust", "extract"}},
	{"/etc/pki/trust/anchors", []string{"update-ca-certificates"}},
	{"/etc/ca-certificates/trust-source/anchors", []string{"update-ca-trust"}},
}

const (
	trustedName = "devzone-local-ca.crt"
	untrustWait = 2 * time.Minute
)

func (m Machine) trust(ctx context.Context) error {
	if m.OS == "darwin" {
		_, err := m.Exec.Output(ctx, nil, "security", "add-trusted-cert", "-d", "-r", "trustRoot", "-k", keychain, m.savedCA())
		return err
	}
	for _, s := range trustStores {
		if !exists(m.path(s.dir)) {
			continue
		}
		ca, err := os.ReadFile(m.savedCA())
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(m.path(s.dir), trustedName), ca, 0o644); err != nil {
			return err
		}
		_, err = m.Exec.Output(ctx, nil, s.refresh[0], s.refresh[1:]...)
		return err
	}
	return errors.New("no known certificate store: install the ca-certificates package of your distribution")
}

// sha1Of : empreinte du certificat telle que l'affiche macOS ; vide si illisible.
func sha1Of(ca []byte) string {
	block, _ := pem.Decode(ca)
	if block == nil {
		return ""
	}
	return fmt.Sprintf("%X", sha1.Sum(block.Bytes)) //nolint:gosec // voir l'import
}

func (m Machine) untrust(ctx context.Context, ca []byte) error {
	if m.OS == "darwin" {
		// Par empreinte : seul ce certificat est visé, jamais un autre du même nom.
		sum := sha1Of(ca)
		if sum == "" {
			return nil
		}
		found, _ := m.Exec.Output(ctx, nil, "security", "find-certificate", "-a", "-Z", keychain)
		if !strings.Contains(found, sum) {
			return nil
		}
		// Un délai : macOS peut ouvrir une fenêtre de confirmation, que personne ne voit dans une session à distance.
		ctx, cancel := context.WithTimeout(ctx, untrustWait)
		defer cancel()
		// La confiance d'abord (réglages de l'administrateur, -d) : en cas d'échec, le certificat reste trouvable et une
		// relance reprend (déjà retirée : « could not be found »). Jamais delete-certificate -t : il vise les réglages de l'utilisateur et attend une fenêtre.
		if _, err := m.Exec.Output(ctx, nil, "security", "remove-trusted-cert", "-d", m.savedCA()); err != nil && !strings.Contains(err.Error(), "could not be found") {
			return fmt.Errorf("remove the trust in the certificate: %w", err)
		}
		_, err := m.Exec.Output(ctx, nil, "security", "delete-certificate", "-Z", sum, keychain)
		return err
	}
	for _, s := range trustStores {
		path := filepath.Join(m.path(s.dir), trustedName)
		if !exists(path) {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if _, err := m.Exec.Output(ctx, nil, s.refresh[0], s.refresh[1:]...); err != nil {
			return err
		}
	}
	return nil
}

func (m Machine) restartRelay(ctx context.Context) error {
	if m.OS == "darwin" {
		return loadLaunchd(ctx, m.Exec, "system", relayLabel, m.unit())
	}
	if _, err := m.Exec.Output(ctx, nil, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := m.Exec.Output(ctx, nil, "systemctl", "enable", relayLabel+".service"); err != nil {
		return err
	}
	_, err := m.Exec.Output(ctx, nil, "systemctl", "restart", relayLabel+".service")
	return err
}

// launchdRetry : launchd refuse un chargement tant que l'arrêt précédent n'est pas fini.
var launchdRetry = time.Second

func loadLaunchd(ctx context.Context, e Exec, domain, label, unit string) error {
	_, _ = e.Output(ctx, nil, "launchctl", "bootout", domain+"/"+label)
	var err error
	for range 10 {
		if _, err = e.Output(ctx, nil, "launchctl", "bootstrap", domain, unit); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(launchdRetry):
		}
	}
	return fmt.Errorf("launchctl bootstrap %s: %w", label, err)
}

// Relay écoute sur les ports 80 et 443 de la boucle locale et relaie vers le transfert de l'utilisateur.
func Relay(ctx context.Context, httpPort, httpsPort int) error {
	return relay(ctx, map[string]string{
		"127.0.0.1:80":  net.JoinHostPort("127.0.0.1", strconv.Itoa(httpPort)),
		"127.0.0.1:443": net.JoinHostPort("127.0.0.1", strconv.Itoa(httpsPort)),
	})
}
