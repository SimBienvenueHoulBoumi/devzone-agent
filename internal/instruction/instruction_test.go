package instruction

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParsePublicKey(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(pub)
	got, err := ParsePublicKey(raw)
	if err != nil || !got.Equal(pub) {
		t.Fatalf("ParsePublicKey(raw) = %v, %v", got, err)
	}
	if _, err := ParsePublicKey(base64.URLEncoding.EncodeToString(pub)); err != nil {
		t.Fatalf("padded public key rejected: %v", err)
	}
	for _, bad := range []string{"", "!!!", base64.RawURLEncoding.EncodeToString(pub[:31])} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("invalid key accepted: %q", bad)
		}
	}
	if _, err := NewVerifier(""); err == nil {
		t.Fatal("NewVerifier accepted a missing key")
	}
}

func mustSign(t *testing.T, priv ed25519.PrivateKey, id, action, nonce string, issued time.Time, ttl time.Duration) Instruction {
	t.Helper()
	ins := Instruction{
		Type:      TypeInstruction,
		ID:        id,
		Action:    action,
		Nonce:     nonce,
		IssuedAt:  issued.UTC().Format(time.RFC3339Nano),
		ExpiresAt: issued.Add(ttl).UTC().Format(time.RFC3339Nano),
	}
	ins.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, Canonical(ins)))
	return ins
}

func TestVerifyInstruction(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	v, err := NewVerifier(base64.RawURLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	valid := mustSign(t, priv, "id-1", ActionInventory, "nonce-1", now, MaxTTL)
	if err := v.VerifyAt(valid, now.Add(30*time.Second)); err != nil {
		t.Fatalf("valid instruction rejected: %v", err)
	}
	if err := v.VerifyAt(valid, now.Add(31*time.Second)); !errors.Is(err, ErrReplay) {
		t.Fatalf("nonce replay: %v, want ErrReplay", err)
	}

	expired := mustSign(t, priv, "id-2", ActionInventory, "nonce-2", now, MaxTTL)
	if err := v.VerifyAt(expired, now.Add(MaxTTL)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired instruction: %v, want ErrExpired", err)
	}

	long := mustSign(t, priv, "id-3", ActionInventory, "nonce-3", now, 2*MaxTTL)
	if err := v.VerifyAt(long, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("validity > 60 s: %v, want ErrInvalid", err)
	}
	unsupported := mustSign(t, priv, "id-4", "apply-gitops", "nonce-4", now, MaxTTL)
	if err := v.VerifyAt(unsupported, now); !errors.Is(err, ErrUnsupportedAction) {
		t.Fatalf("action outside contract: %v, want ErrUnsupportedAction", err)
	}

	tampered := valid
	tampered.Nonce = "other-nonce"
	if err := v.VerifyAt(tampered, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tampered nonce: %v, want ErrInvalid", err)
	}
	tampered = valid
	tampered.ID = "other-id"
	if err := v.VerifyAt(tampered, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tampered identifier: %v, want ErrInvalid", err)
	}
	tampered = valid
	tampered.Type = "heartbeat"
	if err := v.VerifyAt(tampered, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tampered type: %v, want ErrInvalid", err)
	}

	otherPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	other, err := NewVerifier(base64.RawURLEncoding.EncodeToString(otherPub))
	if err != nil {
		t.Fatalf("NewVerifier other key: %v", err)
	}
	fresh := mustSign(t, priv, "id-5", ActionInventory, "nonce-5", now, MaxTTL)
	if err := other.VerifyAt(fresh, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signature from another key: %v, want ErrInvalid", err)
	}

	var missing *Verifier
	if err := missing.Verify(fresh); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing verifier: %v, want ErrInvalid", err)
	}
}

func TestVerifierForgetsExpiredNonces(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	v, err := NewVerifier(base64.RawURLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	first := mustSign(t, priv, "id-1", ActionInventory, "shared-nonce", now, time.Minute)
	if err := v.VerifyAt(first, now); err != nil {
		t.Fatalf("first instruction: %v", err)
	}
	later := mustSign(t, priv, "id-2", ActionInventory, "shared-nonce", now.Add(2*time.Minute), time.Minute)
	if err := v.VerifyAt(later, laterTime(t, later)); err != nil {
		t.Fatalf("expired nonce not forgotten: %v", err)
	}
}

func laterTime(t *testing.T, ins Instruction) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, ins.IssuedAt)
	if err != nil {
		t.Fatalf("date: %v", err)
	}
	return parsed
}

func TestParamsAreSignedAndBounded(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewVerifier(base64.RawURLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sign := func(nonce, params string) Instruction {
		ins := Instruction{Type: TypeInstruction, ID: "b1", Action: ActionBootstrap, Nonce: nonce, Params: params,
			IssuedAt: now.Format(time.RFC3339Nano), ExpiresAt: now.Add(MaxTTL).Format(time.RFC3339Nano)}
		ins.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, Canonical(ins)))
		return ins
	}

	if err := v.VerifyAt(sign("n1", "modules=traefik"), now); err != nil {
		t.Errorf("signed bootstrap refused: %v", err)
	}
	tampered := sign("n2", "modules=traefik")
	tampered.Params = "modules=harbor"
	if err := v.VerifyAt(tampered, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("tampered params: err = %v, want ErrInvalid", err)
	}
	if err := v.VerifyAt(sign("n3", strings.Repeat("a", MaxParams+1)), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("params too long: err = %v", err)
	}
	removal := sign("n5", "module=harbor")
	removal.Action = ActionRemoveModule
	removal.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, Canonical(removal)))
	if err := v.VerifyAt(removal, now); err != nil {
		t.Errorf("signed remove-module refused: %v", err)
	}
	upgrade := sign("n6", "version=v0.30.0")
	upgrade.Action = ActionUpgrade
	upgrade.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, Canonical(upgrade)))
	if err := v.VerifyAt(upgrade, now); err != nil {
		t.Errorf("signed upgrade refused: %v", err)
	}
	if err := v.VerifyAt(sign("n4", "modules=a\nb"), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("params with a newline: err = %v", err)
	}
	// An instruction without params keeps its former signed bytes.
	plain := Instruction{ID: "i", Action: ActionInventory, Nonce: "n", IssuedAt: "a", ExpiresAt: "b"}
	if string(Canonical(plain)) != "i\ninventory\nn\na\nb" {
		t.Errorf("canonical without params changed: %q", Canonical(plain))
	}
}
