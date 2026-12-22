package link

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/inventory"
)

func TestNewRejectsInvalidSigningPublicKey(t *testing.T) {
	for _, key := range []string{"not-a-key", base64.RawURLEncoding.EncodeToString(make([]byte, 31))} {
		if _, err := New(Config{
			PlatformURL:      "https://platform.example",
			SigningPublicKey: key,
			Logger:           newLogger(&bytes.Buffer{}),
		}); err == nil {
			t.Errorf("invalid public key accepted: %q", key)
		}
	}
}

// fakeInventoryCollector returns a fixed inventory and counts its calls.
type fakeInventoryCollector struct {
	mu    sync.Mutex
	inv   inventory.Inventory
	calls int
}

func (f *fakeInventoryCollector) Inventory(context.Context) (inventory.Inventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.inv, nil
}

func (f *fakeInventoryCollector) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func signTestInstruction(t *testing.T, priv ed25519.PrivateKey, id, action, nonce string, issued time.Time) instruction.Instruction {
	t.Helper()
	ins := instruction.Instruction{
		Type:      instruction.TypeInstruction,
		ID:        id,
		Action:    action,
		Nonce:     nonce,
		IssuedAt:  issued.UTC().Format(time.RFC3339Nano),
		ExpiresAt: issued.Add(instruction.MaxTTL).UTC().Format(time.RFC3339Nano),
	}
	ins.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, instruction.Canonical(ins)))
	return ins
}

func TestLinkAnswersSignedInventoryInstructionAndRefusesUnknownAction(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Now().UTC()
	bad := signTestInstruction(t, priv, "ins-bad", "apply-gitops", "nonce-bad", now)
	good := signTestInstruction(t, priv, "ins-good", instruction.ActionInventory, "nonce-good", now)
	badJSON, err := json.Marshal(bad)
	if err != nil {
		t.Fatalf("marshal bad: %v", err)
	}
	goodJSON, err := json.Marshal(good)
	if err != nil {
		t.Fatalf("marshal good: %v", err)
	}

	responses := make(chan []byte, 1)
	serverErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/connect" || r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := conn.Write(ctx, websocket.MessageText, badJSON); err != nil {
			serverErr <- err
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, goodJSON); err != nil {
			serverErr <- err
			return
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				serverErr <- err
				return
			}
			var env struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &env) == nil && env.Type == instruction.TypeInventory {
				responses <- data
				// Keeps the link open until the client stops.
				for {
					if _, _, err := conn.Read(r.Context()); err != nil {
						return
					}
				}
			}
		}
	}))
	defer srv.Close()

	wantInv := inventory.Inventory{
		Namespaces:  []string{"default"},
		Deployments: []inventory.Deployment{},
		Pods:        []inventory.Pod{},
		Ingresses:   []inventory.Ingress{},
		Metrics:     []inventory.Metric{},
		Events:      []inventory.EventRecord{},
	}
	collector := &fakeInventoryCollector{inv: wantInv}
	var logs bytes.Buffer
	l, err := New(Config{
		PlatformURL:        srv.URL,
		Token:              testToken,
		AgentVersion:       "test-version",
		HTTP:               &http.Client{},
		Collector:          fakeCollector{},
		InventoryCollector: collector,
		SigningPublicKey:   base64.RawURLEncoding.EncodeToString(pub),
		Logger:             newLogger(&logs),
		HeartbeatInterval:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	select {
	case data := <-responses:
		var out inventoryResponse
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unreadable inventory response: %v", err)
		}
		if out.Type != instruction.TypeInventory || out.Nonce != "nonce-good" {
			t.Errorf("response header = %+v", out)
		}
		if !reflect.DeepEqual(out.Inventory, wantInv) {
			t.Errorf("inventory = %+v, want %+v", out.Inventory, wantInv)
		}
	case err := <-serverErr:
		t.Fatalf("server: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no inventory response received")
	}

	if calls := collector.callCount(); calls != 1 {
		t.Errorf("collections = %d, want 1 (unknown action must not collect)", calls)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run does not stop")
	}
	logText := logs.String()
	if strings.Contains(logText, testToken) {
		t.Errorf("token present in logs: %s", logText)
	}
	if !strings.Contains(logText, "instruction rejected") {
		t.Errorf("unknown action rejection not logged: %s", logText)
	}
	if !strings.Contains(logText, "inventory sent") {
		t.Errorf("inventory send not logged: %s", logText)
	}
}

func TestHandleMessageWithoutSigningKeyRefusesInstruction(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	ins := signTestInstruction(t, priv, "ins-1", instruction.ActionInventory, "nonce-1", time.Now().UTC())
	raw, err := json.Marshal(ins)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	collector := &fakeInventoryCollector{}
	var logs bytes.Buffer
	l, err := New(Config{
		PlatformURL:        "https://platform.example",
		InventoryCollector: collector,
		Logger:             newLogger(&logs),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := l.handleMessage(context.Background(), nil, &sync.Mutex{}, raw); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	if calls := collector.callCount(); calls != 0 {
		t.Errorf("collections = %d, want 0 without public key", calls)
	}
	if !strings.Contains(logs.String(), "missing signing public key") {
		t.Errorf("rejection not logged: %s", logs.String())
	}
}
