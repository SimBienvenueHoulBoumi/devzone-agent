package link

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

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
	if ins.Action != instruction.ActionInventory {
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

// writeText serializes WebSocket writes: heartbeats and inventory responses share the link.
func writeText(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, payload []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	return conn.Write(ctx, websocket.MessageText, payload)
}
