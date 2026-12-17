package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/cluster"
)

const testToken = "agent-token-secret-789"

// fakeCollector fournit un état de cluster fixe.
type fakeCollector struct{}

func (fakeCollector) Snapshot(context.Context) (cluster.Snapshot, error) {
	return cluster.Snapshot{KubeVersion: "v1.31.2", Nodes: []cluster.Node{{Name: "n1", Ready: true}}}, nil
}

// fakeClock enregistre les délais demandés. Quand cancelAt délais ont été
// demandés, il annule ctx ; sinon l'attente est immédiate.
type fakeClock struct {
	mu       sync.Mutex
	delays   []time.Duration
	cancelAt int
	cancel   context.CancelFunc
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.delays = append(c.delays, d)
	if c.cancel != nil && len(c.delays) >= c.cancelAt {
		c.cancel()
	}
	ch := make(chan time.Time, 1)
	ch <- time.Now()
	return ch
}

func (c *fakeClock) recorded() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.delays...)
}

// newLogger écrit les journaux JSON dans buf.
func newLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// wsURL convertit l'URL httptest en URL de base de la plateforme.
func newLink(t *testing.T, base string, clock Clock, interval time.Duration, logs *bytes.Buffer) *Link {
	t.Helper()
	l, err := New(Config{
		PlatformURL:       base,
		Token:             testToken,
		AgentVersion:      "test-version",
		HTTP:              &http.Client{},
		Collector:         fakeCollector{},
		Logger:            newLogger(logs),
		Clock:             clock,
		HeartbeatInterval: interval,
	})
	if err != nil {
		t.Fatalf("New : %v", err)
	}
	return l
}

func TestHeartbeatsReceivedWithAuth(t *testing.T) {
	beats := make(chan heartbeat, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/connect" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "non autorisé", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var hb heartbeat
			if json.Unmarshal(data, &hb) == nil {
				beats <- hb
			}
		}
	}))
	defer srv.Close()

	var logs bytes.Buffer
	l := newLink(t, srv.URL, nil, 10*time.Millisecond, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	for i := 0; i < 3; i++ {
		select {
		case hb := <-beats:
			want := heartbeat{
				Type:         "heartbeat",
				KubeVersion:  "v1.31.2",
				Nodes:        []cluster.Node{{Name: "n1", Ready: true}},
				AgentVersion: "test-version",
			}
			if !reflect.DeepEqual(hb, want) {
				t.Errorf("battement = %+v, attendu %+v", hb, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("battement %d non reçu", i+1)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, attendu context.Canceled", err)
	}
	if strings.Contains(logs.String(), testToken) {
		t.Errorf("jeton présent dans les journaux : %s", logs.String())
	}
}

func TestReconnectsAfterDrop(t *testing.T) {
	var mu sync.Mutex
	connections := 0
	reconnected := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		connections++
		n := connections
		mu.Unlock()
		if n == 2 {
			close(reconnected)
		}
		// Les deux premières connexions sont coupées après un battement.
		if n <= 1 {
			_, _, _ = conn.Read(r.Context())
			conn.Close(websocket.StatusGoingAway, "coupure simulée")
			return
		}
		defer conn.CloseNow()
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{cancelAt: 1000}
	var logs bytes.Buffer
	l := newLink(t, srv.URL, clock, 10*time.Millisecond, &logs)
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("pas de reconnexion après la coupure")
	}
	cancel()
	<-done

	delays := clock.recorded()
	if len(delays) == 0 || delays[0] != time.Second {
		t.Errorf("délai après session réussie = %v, attendu 1s en premier", delays)
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "indisponible", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{cancelAt: 8, cancel: cancel}
	var logs bytes.Buffer
	l := newLink(t, srv.URL, clock, time.Second, &logs)

	if err := l.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, attendu context.Canceled", err)
	}
	want := []time.Duration{
		1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second,
	}
	if got := clock.recorded(); !reflect.DeepEqual(got, want) {
		t.Errorf("délais = %v, attendu %v", got, want)
	}
}

func TestNewRejectsBadScheme(t *testing.T) {
	if _, err := New(Config{PlatformURL: "ftp://x", Logger: newLogger(&bytes.Buffer{})}); err == nil {
		t.Fatal("erreur attendue pour un schéma non HTTP")
	}
}
