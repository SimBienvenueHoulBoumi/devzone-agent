// Package link maintains the outgoing WebSocket link to the platform:
// periodic heartbeats and reconnection with growing backoff.
//
// The agent token is sent only in the Authorization header; it is never logged.
package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/inventory"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/repair"
)

const (
	connectPath      = "/api/agents/connect"
	defaultHeartbeat = 15 * time.Second
	// changingHeartbeat replaces it while the base is changing, so that the console follows an installation.
	changingHeartbeat = 3 * time.Second
	backoffInitial    = time.Second
	backoffMax        = 60 * time.Second
	heartbeatType     = "heartbeat"
)

// Clock abstracts the wait between two attempts, for tests.
type Clock interface {
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Config groups the link's dependencies.
type Config struct {
	PlatformURL  string
	Token        string // agentToken: never logged
	AgentVersion string
	HTTP         *http.Client
	Collector    interface {
		Snapshot(ctx context.Context) (cluster.Snapshot, error)
	}
	// InventoryCollector answers signed inventory instructions; when nil, they are refused.
	InventoryCollector interface {
		Inventory(ctx context.Context) (inventory.Inventory, error)
	}
	// Base reports the state of the devzone base, starts its bootstrap (#29) and removes a module (#37);
	// when nil, bootstrap and remove-module instructions are refused and heartbeats carry no base state.
	Base interface {
		Status(ctx context.Context) *bootstrap.Status
		Allowed(ctx context.Context) bool
		Start(ctx context.Context, req bootstrap.Request) error
		Remove(ctx context.Context, module bootstrap.Module, erase bool) error
		Standby(ctx context.Context, module bootstrap.Module, asleep bool) error
		Update(ctx context.Context, module bootstrap.Module, to string) error
		// Configure change les réglages de veille et de mémoire d'un service.
		Configure(ctx context.Context, module bootstrap.Module, s bootstrap.ServiceSettings) error
		SetMemoryPolicy(ctx context.Context, p bootstrap.MemoryPolicy) error
	}
	// Updater moves the agent to another version on a signed upgrade instruction (#222); when nil, it is refused.
	Updater interface {
		Upgrade(ctx context.Context, version string) error
	}
	// Repairer runs the repairs the console asks for (#233); when nil, they are refused.
	Repairer interface {
		Start(ctx context.Context, id string, req repair.Request) error
		Results() []repair.Result
		Kinds() []string
	}
	// SigningPublicKey is the Ed25519 public key (base64url) received at registration.
	// Empty (legacy), no instruction is accepted: the link stays heartbeat-only.
	SigningPublicKey string
	Logger           *slog.Logger

	// Clock and HeartbeatInterval are optional; they are used by tests.
	Clock             Clock
	HeartbeatInterval time.Duration
}

// Link maintains the link described by its Config.
type Link struct {
	cfg      Config
	url      string
	verifier *instruction.Verifier
	// due asks for a heartbeat before its time: an instruction has just changed the state.
	due chan struct{}
}

// heartbeat is the message sent every 15 s.
type heartbeat struct {
	Type         string         `json:"type"`
	KubeVersion  string         `json:"kubeVersion"`
	Nodes        []cluster.Node `json:"nodes"`
	AgentVersion string         `json:"agentVersion"`
	// Profile is the cluster profile (#28): sent from the first heartbeat on, so the platform detects the cluster on connection.
	Profile *cluster.Profile `json:"profile,omitempty"`
	// Base is the state of the devzone base: opt-in, bootstrap phase and Argo CD Applications (#29).
	Base *bootstrap.Status `json:"base,omitempty"`
	// Health : pression des nœuds, OOMKilled et évictions récents (#217) ; absent si les pods n'ont pu être lus.
	Health *cluster.Health `json:"health,omitempty"`
	// RepairKinds : réparations que l'agent sait faire et que le propriétaire a acceptées (#233) ; Repairs : leurs issues.
	RepairKinds []string        `json:"repairKinds,omitempty"`
	Repairs     []repair.Result `json:"repairs,omitempty"`
}

// New validates Config and prepares the link. The platform's HTTP(S) URL
// is converted to ws(s) for the WebSocket.
func New(cfg Config) (*Link, error) {
	u, err := url.Parse(cfg.PlatformURL)
	if err != nil {
		return nil, fmt.Errorf("platform URL: %w", err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return nil, errors.New("platform URL: expected http(s) scheme")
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
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	var verifier *instruction.Verifier
	if cfg.SigningPublicKey != "" {
		verifier, err = instruction.NewVerifier(cfg.SigningPublicKey)
		if err != nil {
			return nil, fmt.Errorf("signing public key: %w", err)
		}
	}
	return &Link{cfg: cfg, url: u.String(), verifier: verifier, due: make(chan struct{}, 1)}, nil
}

// Run maintains the link until ctx is canceled, and returns ctx.Err().
// After a successful session the delay resets to 1 s; otherwise it doubles,
// capped at 60 s.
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
		l.cfg.Logger.Warn("link interrupted, retrying", "delay", delay.String(), "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.cfg.Clock.After(delay):
		}
		delay = min(2*delay, backoffMax)
	}
}

// session opens a connection then sends heartbeats until disconnect.
// connected reports whether at least one heartbeat was sent.
func (l *Link) session(ctx context.Context) (connected bool, err error) {
	conn, _, err := websocket.Dial(ctx, l.url, &websocket.DialOptions{
		HTTPClient: l.cfg.HTTP,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + l.cfg.Token}},
	})
	if err != nil {
		return false, fmt.Errorf("connect: %w", err)
	}
	defer conn.CloseNow()
	l.cfg.Logger.Info("link established")

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Reading handles platform instructions and detects closure.
	writeMu := &sync.Mutex{}
	readErr := make(chan error, 1)
	go func() {
		for {
			_, data, err := conn.Read(sessCtx)
			if err != nil {
				readErr <- err
				return
			}
			if err := l.handleMessage(sessCtx, conn, writeMu, data); err != nil {
				readErr <- err
				return
			}
		}
	}()

	for {
		sent, changing, err := l.beat(sessCtx, conn, writeMu)
		connected = connected || sent
		if err != nil {
			return connected, err
		}
		delay := l.cfg.HeartbeatInterval
		if changing {
			delay = min(delay, changingHeartbeat)
		}
		timer := time.NewTimer(delay)
		select {
		case <-sessCtx.Done():
			timer.Stop()
			return connected, sessCtx.Err()
		case err := <-readErr:
			timer.Stop()
			return connected, fmt.Errorf("read: %w", err)
		case <-l.due:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// beat sends a heartbeat. If the cluster state cannot be read, the beat
// is skipped (and logged) instead of announcing an empty cluster.
// changing reports that the base will soon be in another state.
func (l *Link) beat(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex) (sent, changing bool, err error) {
	snap, err := l.cfg.Collector.Snapshot(ctx)
	if err != nil {
		l.cfg.Logger.Warn("cluster state unavailable, heartbeat skipped", "err", err)
		return false, false, nil
	}
	hb := heartbeat{
		Type:         heartbeatType,
		KubeVersion:  snap.KubeVersion,
		Nodes:        snap.Nodes,
		AgentVersion: l.cfg.AgentVersion,
		Profile:      snap.Profile,
		Health:       snap.Health,
	}
	if l.cfg.Base != nil {
		hb.Base = l.cfg.Base.Status(ctx)
	}
	if l.cfg.Repairer != nil {
		if hb.Base != nil && hb.Base.Allowed {
			hb.RepairKinds = l.cfg.Repairer.Kinds()
		}
		hb.Repairs = l.cfg.Repairer.Results()
	}
	payload, err := json.Marshal(hb)
	if err != nil {
		return false, false, fmt.Errorf("encode heartbeat: %w", err)
	}
	if err := writeText(ctx, conn, writeMu, payload); err != nil {
		return false, false, fmt.Errorf("send heartbeat: %w", err)
	}
	return true, hb.Base.Changing(), nil
}
