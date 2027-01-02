package link

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
)

// The console must see an installation begin: the state follows the answer, without waiting for the next beat.
func TestStateFollowsAnInstructionAtOnce(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ins := signTestInstruction(t, priv, "ins-1", instruction.ActionRemoveModule, "n1", time.Now().UTC())
	raw, err := json.Marshal(ins)
	if err != nil {
		t.Fatal(err)
	}
	types := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for first := true; ; first = false {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var msg struct{ Type string }
			_ = json.Unmarshal(data, &msg)
			types <- msg.Type
			if first {
				_ = conn.Write(r.Context(), websocket.MessageText, raw)
			}
		}
	}))
	defer srv.Close()
	var logs bytes.Buffer
	l, err := New(Config{PlatformURL: srv.URL, Token: testToken, HTTP: &http.Client{}, Collector: fakeCollector{}, Base: &fakeBase{allowed: true},
		SigningPublicKey: base64.RawURLEncoding.EncodeToString(pub), Logger: newLogger(&logs), HeartbeatInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { _ = l.Run(ctx); close(done) }()
	for _, want := range []string{heartbeatType, instruction.TypeRemoveModule, heartbeatType} {
		select {
		case got := <-types:
			if got != want {
				t.Fatalf("message = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q received: %s", want, logs.String())
		}
	}
	cancel()
	<-done
}
