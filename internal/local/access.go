package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// forwardWait couvre aussi le redémarrage de la console et de la connexion après un arrêt.
	forwardWait = 6 * time.Minute
	caWait      = 2 * time.Minute
	// argoWait : au-delà, l'adresse d'Argo CD n'a sans doute pas été publiée, et la plateforme marche sans elle.
	argoWait = 3 * time.Minute
)

func (p *Platform) forwardLabel() string { return "io.devzone.local.forward." + p.Name }

func (p *Platform) forwardUnit() string {
	if p.OS == "darwin" {
		return filepath.Join(p.Home, "Library", "LaunchAgents", p.forwardLabel()+".plist")
	}
	return filepath.Join(p.Home, ".config", "systemd", "user", p.forwardLabel()+".service")
}

func (p *Platform) forwardService() []byte {
	s := service{Label: p.forwardLabel(), Description: "devzone: access to the local cluster " + p.Name,
		Command: []string{p.binary(), "machine", "forward", "--name", p.Name, "--domain", p.Domain, "--kubeconfig", p.kubeconfig(),
			"--ca", p.caFile(), "--http-port", strconv.Itoa(p.HTTPPort), "--https-port", strconv.Itoa(p.HTTPSPort)},
		Log: filepath.Join(p.dir(), "forward.log")}
	if p.OS == "darwin" {
		return s.launchd()
	}
	return s.systemd()
}

// openAccess relie le navigateur à la plateforme : transfert de l'utilisateur, puis réglages de la machine. Le mot de
// passe n'est demandé que s'il reste quelque chose à faire.
func (p *Platform) openAccess(ctx context.Context, c Cluster) error {
	var ca []byte
	err := p.wait(ctx, caWait, "the certificate authority", func(ctx context.Context) (bool, error) {
		var err error
		ca, err = c.CA(ctx)
		return len(ca) > 0, err
	})
	if err != nil {
		return err
	}
	access := Access{Domain: p.Domain, HTTPPort: p.HTTPPort, HTTPSPort: p.HTTPSPort, CA: ca}
	if _, err := access.authority(); err != nil {
		return err
	}
	self, err := os.ReadFile(p.Self)
	if err != nil {
		return err
	}
	if err := errors.Join(writeFile(p.binary(), self, 0o755), writeFile(p.caFile(), ca, 0o644)); err != nil {
		return err
	}
	if err := p.loadForward(ctx); err != nil {
		return err
	}
	answer := func(port int) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			for _, prefix := range []string{"", "auth.", "zitadel."} {
				if err := p.probe(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), prefix+p.Domain, ca); err != nil {
					return false, err
				}
			}
			return true, nil
		}
	}
	p.say("… waiting for the console and the sign-in page")
	if err := p.wait(ctx, forwardWait, "the console", answer(p.HTTPSPort)); err != nil {
		return fmt.Errorf("%w; see %s", err, filepath.Join(p.dir(), "forward.log"))
	}
	p.say("✔ the console and the sign-in page answer")
	// La console y mène : annoncer « prêt » avant qu'il réponde ferait ouvrir une page d'erreur après un redémarrage. Pas
	// bloquant : l'installation peut se terminer sans cette adresse, avec un avertissement.
	if err := p.wait(ctx, p.argoWait, "Argo CD", func(ctx context.Context) (bool, error) {
		err := p.probe(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(p.HTTPSPort)), "argocd."+p.Domain, ca)
		return err == nil, err
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.say("⚠ Argo CD does not answer yet; everything else works")
	}
	if !p.MachineAccess {
		return nil
	}
	if ok, _ := answer(443)(ctx); !ok || !p.Machine.UpToDate(access, self) {
		p.say("… your administrator password sets up the names, the certificate and ports 80 and 443 (sudo asks for it)")
		if err := p.Exec.Run(ctx, nil, "sudo", p.Self, "machine", "apply", "--domain", p.Domain, "--ca", p.caFile(),
			"--http-port", strconv.Itoa(p.HTTPPort), "--https-port", strconv.Itoa(p.HTTPSPort)); err != nil {
			return fmt.Errorf("machine settings: %w\nThe platform is installed: finish with: %s", err, p.command("up"))
		}
		p.trustBrowsers(ctx)
		if err := p.wait(ctx, forwardWait, "the relay of port 443", answer(443)); err != nil {
			return err
		}
	}
	p.say("✔ names, certificate and ports 80 and 443 in place")
	return nil
}

// loadForward pose et (re)lance le service de la session.
func (p *Platform) loadForward(ctx context.Context) error {
	unit := p.forwardUnit()
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		return err
	}
	want := p.forwardService()
	if got, err := os.ReadFile(unit); err != nil || !bytes.Equal(got, want) {
		if err := writeFile(unit, want, 0o644); err != nil {
			return err
		}
	}
	if p.OS == "darwin" {
		return loadLaunchd(ctx, p.Exec, "gui/"+strconv.Itoa(p.UID), p.forwardLabel(), unit)
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", p.forwardLabel() + ".service"}, {"restart", p.forwardLabel() + ".service"}} {
		if _, err := p.Exec.Output(ctx, nil, "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return fmt.Errorf("systemctl --user %s: %w", args[0], err)
		}
	}
	return nil
}

// unloadForward arrête le transfert ; il ne revient ni seul ni à la prochaine session, seulement avec up.
func (p *Platform) unloadForward(ctx context.Context) error {
	if !exists(p.forwardUnit()) {
		return nil
	}
	if p.OS == "darwin" {
		_, _ = p.Exec.Output(ctx, nil, "launchctl", "bootout", "gui/"+strconv.Itoa(p.UID)+"/"+p.forwardLabel())
		return removeFile(p.forwardUnit())
	}
	if _, err := p.Exec.Output(ctx, nil, "systemctl", "--user", "disable", "--now", p.forwardLabel()+".service"); err != nil {
		return fmt.Errorf("systemctl --user disable: %w", err)
	}
	if err := removeFile(p.forwardUnit()); err != nil {
		return err
	}
	_, err := p.Exec.Output(ctx, nil, "systemctl", "--user", "daemon-reload")
	return err
}

// trustBrowsers : sous Linux, Chrome et Chromium lisent leur propre base de certificats. Sans certutil, l'utilisateur
// est prévenu : la plateforme marche, le navigateur affichera un avertissement.
func (p *Platform) trustBrowsers(ctx context.Context) {
	if p.OS != "linux" {
		return
	}
	db := filepath.Join(p.Home, ".pki", "nssdb")
	_, err := p.Exec.LookPath("certutil")
	if err == nil {
		if err = os.MkdirAll(db, 0o700); err == nil {
			_, err = p.Exec.Output(ctx, nil, "certutil", "-d", "sql:"+db, "-A", "-t", "C,,", "-n", "devzone-local-ca", "-i", p.caFile())
		}
	}
	if err != nil {
		p.say("⚠ import %s into your browser as an authority, or it will show a warning (%v)", p.caFile(), err)
	}
}

func (p *Platform) untrustBrowsers(ctx context.Context) {
	if p.OS == "linux" {
		_, _ = p.Exec.Output(ctx, nil, "certutil", "-d", "sql:"+filepath.Join(p.Home, ".pki", "nssdb"), "-D", "-n", "devzone-local-ca")
	}
}
