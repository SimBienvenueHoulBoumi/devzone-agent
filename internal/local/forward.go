package local

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	traefikNamespace, traefikService = "traefik", "devzone-traefik"
	// checkFailures : échecs de suite avant de rouvrir le transfert.
	checkFailures = 3
	dialTimeout   = 5 * time.Second
)

// checkInterval : entre deux vérifications du transfert, et avant une nouvelle tentative ; raccourci dans les tests.
var checkInterval = 15 * time.Second

// Forward transfère les ports locaux vers Traefik et surveille le résultat jusqu'à l'arrêt. Un transfert vivant mais
// cassé (Traefik redémarré, cluster relancé) est rouvert : le relire depuis le kubeconfig suit aussi un changement de
// port de l'API.
func Forward(ctx context.Context, kubeconfig, name, domain string, httpPort, httpsPort int, caFile string, out io.Writer) error {
	open := func(ctx context.Context) (func(), <-chan error, error) {
		cfg, err := RestConfig(kubeconfig, name)
		if err != nil {
			return nil, nil, err
		}
		return bootstrap.ForwardPorts(ctx, cfg, traefikNamespace, traefikService, map[int]int{httpPort: 80, httpsPort: 443})
	}
	check := func(ctx context.Context) error {
		ca, err := os.ReadFile(caFile)
		if err != nil {
			return err
		}
		return probeTLS(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(httpsPort)), domain, ca)
	}
	return supervise(ctx, open, check, out)
}

func supervise(ctx context.Context, open func(context.Context) (func(), <-chan error, error), check func(context.Context) error, out io.Writer) error {
	logf := func(format string, args ...any) {
		fmt.Fprintf(out, time.Now().Format(time.DateTime)+" "+format+"\n", args...)
	}
	pause := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(checkInterval):
			return true
		}
	}
	last := ""
	for ctx.Err() == nil {
		stop, lost, err := open(ctx)
		if err != nil {
			// Cluster arrêté : la même erreur revient toutes les 15 s, une ligne suffit.
			if err.Error() != last {
				last = err.Error()
				logf("forward not possible yet: %v", err)
			}
			if !pause() {
				break
			}
			continue
		}
		last = ""
		logf("forward open")
	watch:
		for failures := 0; failures < checkFailures; {
			select {
			case <-ctx.Done():
				break watch
			case err := <-lost:
				logf("forward lost: %v", err)
				break watch
			case <-time.After(checkInterval):
			}
			if err := check(ctx); err != nil {
				failures++
				logf("check failed (%d/%d): %v", failures, checkFailures, err)
			} else {
				failures = 0
			}
		}
		stop()
		// Le pod remplaçant n'est pas forcément prêt : une courte attente évite d'ouvrir en boucle.
		select {
		case <-ctx.Done():
		case <-time.After(checkInterval / 15):
		}
	}
	return nil
}

// probeTLS ouvre une vraie connexion chiffrée, vérifiée avec l'autorité de la plateforme.
func probeTLS(ctx context.Context, addr, host string, ca []byte) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("unreadable certificate authority")
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{ServerName: host, RootCAs: pool, MinVersion: tls.VersionTLS12}}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// probeHTTP : l'adresse répond vraiment, sans erreur du serveur. Une page de connexion est une bonne réponse : une
// console qui démarre encore donne une erreur 500 ou 503 derrière un chiffrement déjà valable.
func probeHTTP(ctx context.Context, addr, host string, ca []byte) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("unreadable certificate authority")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
		}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: tr, Timeout: 2 * dialTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode >= 400 {
		return fmt.Errorf("%s: %s", host, res.Status)
	}
	return nil
}

// relay relaie chaque adresse d'écoute vers sa cible jusqu'à l'arrêt ; une écoute impossible est une erreur, le
// gestionnaire de services relancera le relais.
func relay(ctx context.Context, routes map[string]string) error {
	var listeners []net.Listener
	closeAll := func() {
		for _, l := range listeners {
			l.Close()
		}
	}
	defer closeAll()
	var wg sync.WaitGroup
	for listen, target := range routes {
		l, err := net.Listen("tcp", listen)
		if err != nil {
			return err
		}
		listeners = append(listeners, l)
		wg.Go(func() { accept(ctx, l, target) })
	}
	<-ctx.Done()
	closeAll()
	wg.Wait()
	return nil
}

func accept(ctx context.Context, l net.Listener, target string) {
	for {
		client, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go pipe(ctx, client, target)
	}
}

// pipe copie dans les deux sens. La fin d'un sens est transmise à l'autre côté, qui peut encore répondre : un client
// qui a fini d'envoyer reçoit sa réponse en entier.
func pipe(ctx context.Context, client net.Conn, target string) {
	defer client.Close()
	server, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", target)
	if err != nil {
		return // plateforme arrêtée : le navigateur voit la connexion fermée
	}
	defer server.Close()
	stop := context.AfterFunc(ctx, func() { client.Close(); server.Close() })
	defer stop()
	half := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if t, ok := dst.(*net.TCPConn); ok {
			_ = t.CloseWrite()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { half(server, client) })
	half(client, server)
	wg.Wait()
}
