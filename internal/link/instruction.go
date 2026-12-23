package link

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/inventory"
)

// inventoryTimeout bounds collecting and sending an inventory requested by the platform.
const inventoryTimeout = 15 * time.Second

// inventoryResponse is the response to an "inventory" instruction.
type inventoryResponse struct {
	Type      string              `json:"type"`
	Nonce     string              `json:"nonce"`
	Inventory inventory.Inventory `json:"inventory"`
}

// bootstrapResponse answers a "bootstrap" instruction: accepted, or the reason of the refusal.
// Progress then travels in the heartbeats (base).
type bootstrapResponse struct {
	Type     string `json:"type"`
	Nonce    string `json:"nonce"`
	Accepted bool   `json:"accepted"`
	Error    string `json:"error,omitempty"`
}

// handleMessage verifies a received instruction and answers an inventory request.
// Any invalid, expired, replayed or out-of-contract instruction is refused without execution.
func (l *Link) handleMessage(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, data []byte) error {
	var ins instruction.Instruction
	if err := json.Unmarshal(data, &ins); err != nil {
		l.cfg.Logger.Warn("unreadable platform message")
		return nil
	}
	if ins.Type != instruction.TypeInstruction {
		l.cfg.Logger.Warn("platform message ignored", "type", ins.Type)
		return nil
	}
	if l.verifier == nil {
		l.cfg.Logger.Warn("instruction rejected: missing signing public key")
		return nil
	}
	if err := l.verifier.Verify(ins); err != nil {
		l.cfg.Logger.Warn("instruction rejected", "action", ins.Action, "err", err)
		return nil
	}
	switch ins.Action {
	case instruction.ActionInventory:
	case instruction.ActionBootstrap:
		return l.handleBootstrap(ctx, conn, writeMu, ins)
	default:
		l.cfg.Logger.Warn("instruction rejected: action outside contract", "action", ins.Action)
		return nil
	}
	if l.cfg.InventoryCollector == nil {
		l.cfg.Logger.Warn("inventory instruction ignored: no inventory collector")
		return nil
	}
	invCtx, cancel := context.WithTimeout(ctx, inventoryTimeout)
	inv, err := l.cfg.InventoryCollector.Inventory(invCtx)
	cancel()
	if err != nil {
		l.cfg.Logger.Warn("inventory collection failed", "err", err)
		return nil
	}
	payload, err := json.Marshal(inventoryResponse{
		Type:      instruction.TypeInventory,
		Nonce:     ins.Nonce,
		Inventory: inv,
	})
	if err != nil {
		l.cfg.Logger.Warn("inventory encoding failed", "err", err)
		return nil
	}
	if err := writeText(ctx, conn, writeMu, payload); err != nil {
		return fmt.Errorf("send inventory: %w", err)
	}
	l.cfg.Logger.Info("inventory sent", "instructionId", ins.ID)
	return nil
}

// handleBootstrap starts the base bootstrap when the cluster owner opted in, then answers at once.
// Refusals: not_allowed (no --allow-bootstrap), invalid_modules (outside the catalog), busy (already running).
func (l *Link) handleBootstrap(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, ins instruction.Instruction) error {
	resp := l.bootstrapAnswer(ctx, ins)
	l.cfg.Logger.Info("bootstrap instruction", "instructionId", ins.ID, "accepted", resp.Accepted, "error", resp.Error)
	payload, err := json.Marshal(resp)
	if err != nil {
		return nil
	}
	if err := writeText(ctx, conn, writeMu, payload); err != nil {
		return fmt.Errorf("send bootstrap response: %w", err)
	}
	return nil
}

// bootstrapAnswer decides on a verified bootstrap instruction and starts the install when it is accepted.
func (l *Link) bootstrapAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeBootstrap, Nonce: ins.Nonce}
	modules, err := bootstrap.ParseModules(ins.Params)
	switch {
	case l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx):
		resp.Error = "not_allowed"
	case err != nil:
		resp.Error = "invalid_modules"
	default:
		if err := l.cfg.Base.Start(ctx, modules); err != nil {
			resp.Error = "busy"
		} else {
			resp.Accepted = true
		}
	}
	return resp
}

// writeText serializes WebSocket writes: heartbeats and inventory responses share the link.
func writeText(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, payload []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	return conn.Write(ctx, websocket.MessageText, payload)
}
