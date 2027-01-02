package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/inventory"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/repair"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/selfupdate"
)

// inventoryTimeout bounds collecting and sending an inventory requested by the platform.
const inventoryTimeout = 15 * time.Second

// repairStartTimeout borne la vérification de la cible et le lancement d'une réparation.
const repairStartTimeout = 15 * time.Second

// inventoryResponse is the response to an "inventory" instruction.
type inventoryResponse struct {
	Type      string              `json:"type"`
	Nonce     string              `json:"nonce"`
	Inventory inventory.Inventory `json:"inventory"`
}

// bootstrapResponse answers a "bootstrap" or "remove-module" instruction: accepted, or the reason of the refusal.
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
		return l.answer(ctx, conn, writeMu, ins, l.bootstrapAnswer(ctx, ins))
	case instruction.ActionRemoveModule:
		return l.answer(ctx, conn, writeMu, ins, l.removeAnswer(ctx, ins))
	case instruction.ActionStandby:
		return l.answer(ctx, conn, writeMu, ins, l.standbyAnswer(ctx, ins))
	case instruction.ActionSettings:
		return l.answer(ctx, conn, writeMu, ins, l.settingsAnswer(ctx, ins))
	case instruction.ActionUpdate:
		return l.answer(ctx, conn, writeMu, ins, l.updateAnswer(ctx, ins))
	case instruction.ActionUpgrade:
		return l.answer(ctx, conn, writeMu, ins, l.upgradeAnswer(ctx, ins))
	case instruction.ActionRepair:
		return l.answer(ctx, conn, writeMu, ins, l.repairAnswer(ctx, ins))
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

// answer sends the immediate response to a bootstrap or remove-module instruction.
func (l *Link) answer(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, ins instruction.Instruction, resp bootstrapResponse) error {
	l.cfg.Logger.Info("base instruction", "action", ins.Action, "instructionId", ins.ID, "accepted", resp.Accepted, "error", resp.Error)
	payload, err := json.Marshal(resp)
	if err != nil {
		return nil
	}
	if err := writeText(ctx, conn, writeMu, payload); err != nil {
		return fmt.Errorf("send %s response: %w", ins.Action, err)
	}
	// The console reads the new state right after the answer.
	select {
	case l.due <- struct{}{}:
	default:
	}
	return nil
}

// bootstrapAnswer decides on a verified bootstrap instruction and starts the install when it is accepted.
// invalid_modules also covers a missing dependency, a missing or invalid domain, and an unknown issuer.
// domain_locked: the installed services already have another domain.
func (l *Link) bootstrapAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeBootstrap, Nonce: ins.Nonce}
	req, err := bootstrap.ParseRequest(ins.Params)
	switch {
	case l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx):
		resp.Error = "not_allowed"
	case err != nil:
		resp.Error = "invalid_modules"
	default:
		switch err := l.cfg.Base.Start(ctx, req); {
		case errors.Is(err, bootstrap.ErrDomainLocked):
			resp.Error = "domain_locked"
		case err != nil:
			resp.Error = "busy"
		default:
			resp.Accepted = true
		}
	}
	return resp
}

// removeAnswer decides on a verified remove-module instruction and removes the module when accepted; its data only with data=erase.
// Refusals: not_allowed (no --allow-bootstrap), invalid_modules (outside the catalog), busy (install running), not_erasable (namespace shared).
func (l *Link) removeAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeRemoveModule, Nonce: ins.Nonce}
	module, erase, err := bootstrap.ParseRemoval(ins.Params)
	switch {
	case l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx):
		resp.Error = "not_allowed"
	case err != nil:
		resp.Error = "invalid_modules"
	default:
		if err := l.cfg.Base.Remove(ctx, module, erase); errors.Is(err, bootstrap.ErrNotErasable) {
			resp.Error = "not_erasable"
		} else if err != nil {
			if !errors.Is(err, bootstrap.ErrBusy) {
				l.cfg.Logger.Warn("module removal failed", "module", module.Name, "err", err)
			}
			resp.Error = "busy"
		} else {
			resp.Accepted = true
		}
	}
	return resp
}

// standbyAnswer met un module en veille ou le réveille ; son état suit dans les messages de vie.
// Refus : not_allowed (sans opt-in), invalid_modules (hors liste), not_installed, busy (installation en cours), failed.
func (l *Link) standbyAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeStandby, Nonce: ins.Nonce}
	if l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx) {
		resp.Error = "not_allowed"
		return resp
	}
	module, asleep, err := bootstrap.ParseStandby(ins.Params)
	if err != nil {
		resp.Error = "invalid_modules"
		return resp
	}
	switch err := l.cfg.Base.Standby(ctx, module, asleep); {
	case err == nil:
		resp.Accepted = true
	case errors.Is(err, bootstrap.ErrBusy):
		resp.Error = "busy"
	case errors.Is(err, bootstrap.ErrNotInstalled):
		resp.Error = "not_installed"
	default:
		l.cfg.Logger.Warn("standby failed", "module", module.Name, "asleep", asleep, "err", err)
		resp.Error = "failed"
	}
	return resp
}

// settingsAnswer change la veille automatique et le mode économe d'un service, ou la gestion générale de la mémoire.
// Refus : not_allowed, invalid_modules (hors liste, ou réglage que le service n'a pas), not_installed, busy, failed.
func (l *Link) settingsAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeSettings, Nonce: ins.Nonce}
	if l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx) {
		resp.Error = "not_allowed"
		return resp
	}
	if bootstrap.IsMemoryPolicy(ins.Params) {
		policy, err := bootstrap.ParseMemoryPolicy(ins.Params)
		if err != nil {
			resp.Error = "invalid_modules"
		} else if err := l.cfg.Base.SetMemoryPolicy(ctx, policy); err != nil {
			l.cfg.Logger.Warn("memory policy not applied", "err", err)
			resp.Error = "failed"
		} else {
			resp.Accepted = true
		}
		return resp
	}
	module, settings, err := bootstrap.ParseSettings(ins.Params)
	if err != nil {
		resp.Error = "invalid_modules"
		return resp
	}
	switch err := l.cfg.Base.Configure(ctx, module, settings); {
	case err == nil:
		resp.Accepted = true
	case errors.Is(err, bootstrap.ErrBusy):
		resp.Error = "busy"
	case errors.Is(err, bootstrap.ErrNotInstalled):
		resp.Error = "not_installed"
	case errors.Is(err, bootstrap.ErrNoSetting):
		resp.Error = "invalid_modules"
	default:
		l.cfg.Logger.Warn("settings not applied", "module", module.Name, "err", err)
		resp.Error = "failed"
	}
	return resp
}

// updateAnswer lance la mise à jour d'un service, ou son retour en arrière ; ses étapes suivent dans les messages de vie.
// Refus : not_allowed, invalid_modules, not_installed, asleep (à réveiller d'abord), no_version (rien de plus récent, ou
// aucune copie), busy, failed.
func (l *Link) updateAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeUpdate, Nonce: ins.Nonce}
	if l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx) {
		resp.Error = "not_allowed"
		return resp
	}
	module, to, err := bootstrap.ParseUpdate(ins.Params)
	if err != nil {
		resp.Error = "invalid_modules"
		return resp
	}
	switch err := l.cfg.Base.Update(ctx, module, to); {
	case err == nil:
		resp.Accepted = true
	case errors.Is(err, bootstrap.ErrBusy):
		resp.Error = "busy"
	case errors.Is(err, bootstrap.ErrNotInstalled):
		resp.Error = "not_installed"
	case errors.Is(err, bootstrap.ErrAsleep):
		resp.Error = "asleep"
	case errors.Is(err, bootstrap.ErrNoVersion):
		resp.Error = "no_version"
	default:
		l.cfg.Logger.Warn("update failed", "module", module.Name, "to", to, "err", err)
		resp.Error = "failed"
	}
	return resp
}

// upgradeAnswer passe l'agent à la version signée ; le déploiement redémarre ensuite le pod, qui se reconnecte seul.
func (l *Link) upgradeAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeUpgrade, Nonce: ins.Nonce}
	version, err := selfupdate.ParseVersion(ins.Params)
	switch {
	case l.cfg.Updater == nil:
		resp.Error = "not_allowed"
	case err != nil:
		resp.Error = "invalid_version"
	default:
		if err := l.cfg.Updater.Upgrade(ctx, version); err != nil {
			l.cfg.Logger.Warn("agent upgrade failed", "version", version, "err", err)
			resp.Error = "failed"
		} else {
			l.cfg.Logger.Info("agent upgrade requested by the console", "version", version)
			resp.Accepted = true
		}
	}
	return resp
}

// repairAnswer lance une réparation signée ; son issue vérifiée suit dans les messages de vie.
// Refus : not_allowed (sans opt-in), unsupported, invalid_target, protected, busy, no_previous_version,
// no_memory_limit, limit_reached, failed.
func (l *Link) repairAnswer(ctx context.Context, ins instruction.Instruction) bootstrapResponse {
	resp := bootstrapResponse{Type: instruction.TypeRepair, Nonce: ins.Nonce}
	if l.cfg.Repairer == nil || l.cfg.Base == nil || !l.cfg.Base.Allowed(ctx) {
		resp.Error = "not_allowed"
		return resp
	}
	req, err := repair.Parse(ins.Params)
	if err == nil {
		startCtx, cancel := context.WithTimeout(ctx, repairStartTimeout)
		defer cancel()
		err = l.cfg.Repairer.Start(startCtx, ins.ID, req)
	}
	switch {
	case err == nil:
		resp.Accepted = true
	case errors.Is(err, repair.ErrUnsupported):
		resp.Error = "unsupported"
	case errors.Is(err, repair.ErrInvalidTarget):
		resp.Error = "invalid_target"
	case errors.Is(err, repair.ErrProtected):
		resp.Error = "protected"
	case errors.Is(err, repair.ErrBusy):
		resp.Error = "busy"
	case errors.Is(err, repair.ErrNoPreviousVersion):
		resp.Error = "no_previous_version"
	case errors.Is(err, repair.ErrNoMemoryLimit):
		resp.Error = "no_memory_limit"
	case errors.Is(err, repair.ErrLimitReached):
		resp.Error = "limit_reached"
	default:
		l.cfg.Logger.Warn("repair failed to start", "target", req.Target(), "err", err)
		resp.Error = "failed"
	}
	return resp
}

// writeText serializes WebSocket writes: heartbeats and inventory responses share the link.
func writeText(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, payload []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	return conn.Write(ctx, websocket.MessageText, payload)
}
