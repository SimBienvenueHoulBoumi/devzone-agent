// Package link maintient la liaison sortante WebSocket vers la plateforme :
// battements de vie périodiques et reconnexion à délai croissant.
//
// Le jeton d'agent part uniquement dans l'en-tête Authorization ; il n'est
// jamais journalisé.
package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
)

const (
	connectPath      = "/api/agents/connect"
	defaultHeartbeat = 15 * time.Second
	backoffInitial   = time.Second
	backoffMax       = 60 * time.Second
	heartbeatType    = "heartbeat"
)

// Clock abstrait l'attente entre deux tentatives, pour les tests.
type Clock interface {
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Config regroupe les dépendances de la liaison.
type Config struct {
	PlatformURL  string
	Token        string // agentToken : jamais journalisé
	AgentVersion string
	HTTP         *http.Client
	Collector    interface {
		Snapshot(ctx context.Context) (cluster.Snapshot, error)
	}
	Logger *slog.Logger

	// Clock et HeartbeatInterval sont facultatifs ; ils servent aux tests.
	Clock             Clock
	HeartbeatInterval time.Duration
}

// Link maintient la liaison décrite par sa Config.
type Link struct {
	cfg Config
	url string
}

// heartbeat est le message envoyé toutes les 15 s.
type heartbeat struct {
	Type         string         `json:"type"`
	KubeVersion  string         `json:"kubeVersion"`
	Nodes        []cluster.Node `json:"nodes"`
	AgentVersion string         `json:"agentVersion"`
}

// New valide la Config et prépare la liaison. L'URL HTTP(S) de la plateforme
// est convertie en ws(s) pour le WebSocket.
func New(cfg Config) (*Link, error) {
	u, err := url.Parse(cfg.PlatformURL)
	if err != nil {
		return nil, fmt.Errorf("URL de la plateforme : %w", err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return nil, errors.New("URL de la plateforme : schéma http(s) attendu")
	}
	u = u.JoinPath(connectPath)
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{}
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeat
	}
	return &Link{cfg: cfg, url: u.String()}, nil
}

// Run maintient la liaison jusqu'à l'annulation de ctx, et retourne ctx.Err().
// Après une session réussie, le délai repart de 1 s ; sinon il double, plafonné
// à 60 s.
func (l *Link) Run(ctx context.Context) error {
	delay := backoffInitial
	for {
		connected, err := l.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if connected {
			delay = backoffInitial
		}
		l.cfg.Logger.Warn("liaison interrompue, nouvelle tentative", "delai", delay.String(), "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.cfg.Clock.After(delay):
		}
		delay = min(2*delay, backoffMax)
	}
}

// session ouvre une connexion puis envoie des battements jusqu'à la coupure.
// connected indique qu'au moins un battement a été envoyé.
func (l *Link) session(ctx context.Context) (connected bool, err error) {
	conn, _, err := websocket.Dial(ctx, l.url, &websocket.DialOptions{
		HTTPClient: l.cfg.HTTP,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + l.cfg.Token}},
	})
	if err != nil {
		return false, fmt.Errorf("connexion : %w", err)
	}
	defer conn.CloseNow()
	l.cfg.Logger.Info("liaison établie")

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// La lecture détecte la fermeture côté plateforme ; le contenu est ignoré.
	readErr := make(chan error, 1)
	go func() {
		for {
			if _, _, err := conn.Read(sessCtx); err != nil {
				readErr <- err
				return
			}
		}
	}()

	ticker := time.NewTicker(l.cfg.HeartbeatInterval)
	defer ticker.Stop()
	for {
		sent, err := l.beat(sessCtx, conn)
		connected = connected || sent
		if err != nil {
			return connected, err
		}
		select {
		case <-sessCtx.Done():
			return connected, sessCtx.Err()
		case err := <-readErr:
			return connected, fmt.Errorf("lecture : %w", err)
		case <-ticker.C:
		}
	}
}

// beat envoie un battement. Si l'état du cluster ne peut être lu, le battement
// est sauté (et journalisé) plutôt que d'annoncer un cluster vide.
func (l *Link) beat(ctx context.Context, conn *websocket.Conn) (bool, error) {
	snap, err := l.cfg.Collector.Snapshot(ctx)
	if err != nil {
		l.cfg.Logger.Warn("état du cluster indisponible, battement sauté", "err", err)
		return false, nil
	}
	payload, err := json.Marshal(heartbeat{
		Type:         heartbeatType,
		KubeVersion:  snap.KubeVersion,
		Nodes:        snap.Nodes,
		AgentVersion: l.cfg.AgentVersion,
	})
	if err != nil {
		return false, fmt.Errorf("encodage du battement : %w", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
		return false, fmt.Errorf("envoi du battement : %w", err)
	}
	return true, nil
}
