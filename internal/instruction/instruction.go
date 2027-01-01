// Package instruction verifies signed instructions sent by the platform to the agent.
package instruction

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	// TypeInstruction is the envelope type expected on the link.
	TypeInstruction = "instruction"
	// ActionInventory asks for the cluster's raw inventory.
	ActionInventory = "inventory"
	// TypeInventory is the inventory response type.
	TypeInventory = "inventory"
	// ActionBootstrap asks to install Argo CD and the chosen base modules (#29); its params list the modules.
	ActionBootstrap = "bootstrap"
	// TypeBootstrap is the bootstrap response type.
	TypeBootstrap = "bootstrap"
	// ActionRemoveModule asks to remove one base module (#37); its params name the module.
	ActionRemoveModule = "remove-module"
	// TypeRemoveModule is the remove-module response type.
	TypeRemoveModule = "remove-module"
	// ActionUpgrade asks the agent to move its own deployment to another version (#222); its params name it.
	ActionUpgrade = "upgrade"
	// TypeUpgrade is the upgrade response type.
	TypeUpgrade = "upgrade"
	// ActionRepair asks for one repair of a closed list (#233); its params name the kind and the target.
	ActionRepair = "repair"
	// TypeRepair is the repair response type.
	TypeRepair = "repair"
	// ActionStandby asks to put one module to sleep or to wake it up (#253); its params name it and the state.
	ActionStandby = "standby"
	// TypeStandby is the standby response type.
	TypeStandby = "standby"
	// ActionSettings asks to change the automatic sleep and the economical mode of one service (#297).
	ActionSettings = "settings"
	// ActionUpdate asks to move one service to the version the agent knows, or back to the previous one (#285).
	ActionUpdate = "update"
	// TypeSettings is the settings response type.
	TypeSettings = "settings"
	// TypeUpdate is the update response type.
	TypeUpdate = "update"
	// MaxParams bounds the signed parameters of an instruction.
	MaxParams = 1024
	// MaxTTL bounds an instruction's validity: a signed instruction must not stay usable indefinitely.
	MaxTTL = 60 * time.Second
)

var (
	// ErrInvalid reports a malformed, wrong-type or wrongly signed instruction.
	ErrInvalid = errors.New("invalid instruction")
	// ErrUnsupportedAction reports an action outside the closed list.
	ErrUnsupportedAction = errors.New("unsupported action")
	// ErrExpired reports an expired instruction.
	ErrExpired = errors.New("expired instruction")
	// ErrReplay reports an already processed nonce.
	ErrReplay = errors.New("already processed instruction")
)

// Instruction is the contract of an instruction received from the platform.
type Instruction struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Action    string `json:"action"`
	Nonce     string `json:"nonce"`
	IssuedAt  string `json:"issuedAt"`
	ExpiresAt string `json:"expiresAt"`
	// Params are the action's parameters, signed with the rest (bootstrap: "modules=a,b"; remove-module: "module=a").
	Params    string `json:"params,omitempty"`
	Signature string `json:"signature"`
}

// ParsePublicKey decodes a base64url Ed25519 public key (with or without padding).
func ParsePublicKey(encoded string) (ed25519.PublicKey, error) {
	raw := strings.TrimSpace(encoded)
	if raw == "" {
		return nil, errors.New("missing public key")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(raw)
	}
	if err != nil {
		return nil, errors.New("public key: invalid base64url encoding")
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, errors.New("public key: expected 32-byte Ed25519 key")
	}
	return ed25519.PublicKey(decoded), nil
}

// Canonical rebuilds the signed bytes: id, action, nonce, issuedAt, expiresAt separated by newlines,
// then params on a last line when there are any (an instruction without params keeps its former signature).
func Canonical(ins Instruction) []byte {
	fields := []string{ins.ID, ins.Action, ins.Nonce, ins.IssuedAt, ins.ExpiresAt}
	if ins.Params != "" {
		fields = append(fields, ins.Params)
	}
	return []byte(strings.Join(fields, "\n"))
}

// Verifier checks signature, action, expiration and nonce uniqueness.
type Verifier struct {
	pub  ed25519.PublicKey
	now  func() time.Time
	mu   sync.Mutex
	seen map[string]time.Time // nonce -> expiration
}

// NewVerifier builds a verifier from the base64url public key received at registration.
func NewVerifier(encoded string) (*Verifier, error) {
	pub, err := ParsePublicKey(encoded)
	if err != nil {
		return nil, err
	}
	return &Verifier{pub: pub, now: time.Now, seen: map[string]time.Time{}}, nil
}

// Verify checks an instruction at the current time.
func (v *Verifier) Verify(ins Instruction) error {
	if v == nil {
		return ErrInvalid
	}
	return v.VerifyAt(ins, v.now())
}

// VerifyAt checks an instruction at a given instant, injectable for tests.
func (v *Verifier) VerifyAt(ins Instruction, now time.Time) error {
	if v == nil || len(v.pub) != ed25519.PublicKeySize {
		return ErrInvalid
	}
	if ins.Type != TypeInstruction || ins.ID == "" || ins.Nonce == "" {
		return ErrInvalid
	}
	switch ins.Action {
	case ActionInventory, ActionBootstrap, ActionRemoveModule, ActionUpgrade, ActionRepair, ActionStandby, ActionUpdate, ActionSettings:
	default:
		return ErrUnsupportedAction
	}
	if len(ins.Params) > MaxParams || strings.ContainsRune(ins.Params, '\n') {
		return ErrInvalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(ins.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrInvalid
	}
	if !ed25519.Verify(v.pub, Canonical(ins), sig) {
		return ErrInvalid
	}
	issuedAt, err := time.Parse(time.RFC3339Nano, ins.IssuedAt)
	if err != nil {
		return ErrInvalid
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, ins.ExpiresAt)
	if err != nil {
		return ErrInvalid
	}
	if !expiresAt.After(issuedAt) || expiresAt.Sub(issuedAt) > MaxTTL {
		return ErrInvalid
	}
	if !now.Before(expiresAt) {
		return ErrExpired
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = map[string]time.Time{}
	}
	for nonce, expires := range v.seen {
		if !now.Before(expires) {
			delete(v.seen, nonce)
		}
	}
	if _, already := v.seen[ins.Nonce]; already {
		return ErrReplay
	}
	v.seen[ins.Nonce] = expiresAt
	return nil
}
