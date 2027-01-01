package link

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
)

// fakeBase records the modules it was asked to install.
type fakeBase struct {
	allowed bool
	busy    bool
	// startErr: failure of the next installation.
	startErr error
	started  [][]string
	removed  []string
	// erased: the last removal erases the data. shared: the namespace holds something else.
	erased, shared bool
	// standby: modules put to sleep (true) or woken up (false).
	standby map[string]bool
	// standbyErr: failure of the next standby.
	standbyErr error
	// updated: services asked to move, and which way; updateErr: failure of the next one.
	updated   []string
	updateErr error
	// configured: settings asked for; configureErr: failure of the next ones.
	configured   []string
	configureErr error
}

func (f *fakeBase) Standby(_ context.Context, m bootstrap.Module, asleep bool) error {
	if f.standbyErr != nil {
		return f.standbyErr
	}
	f.standby = map[string]bool{m.Name: asleep}
	return nil
}

func (f *fakeBase) Configure(_ context.Context, m bootstrap.Module, s bootstrap.ServiceSettings) error {
	f.configured = append(f.configured, m.Name+" "+s.String())
	return f.configureErr
}

func (f *fakeBase) SetMemoryPolicy(_ context.Context, p bootstrap.MemoryPolicy) error {
	f.configured = append(f.configured, "memory "+p.String())
	return f.configureErr
}

func (f *fakeBase) Update(_ context.Context, m bootstrap.Module, to string) error {
	f.updated = append(f.updated, m.Name+" to="+to)
	return f.updateErr
}

func (f *fakeBase) Remove(_ context.Context, m bootstrap.Module, erase bool) error {
	if f.busy {
		return bootstrap.ErrBusy
	}
	if f.shared {
		return bootstrap.ErrNotErasable
	}
	f.removed, f.erased = append(f.removed, m.Name), erase
	return nil
}

func (f *fakeBase) Status(context.Context) *bootstrap.Status {
	return &bootstrap.Status{Allowed: f.allowed, Modules: []bootstrap.ModuleStatus{}}
}
func (f *fakeBase) Allowed(context.Context) bool { return f.allowed }
func (f *fakeBase) Start(_ context.Context, req bootstrap.Request) error {
	if f.startErr != nil {
		return f.startErr
	}
	if f.busy {
		return errors.New("busy")
	}
	names := []string{}
	for _, m := range req.Modules {
		names = append(names, m.Name)
	}
	f.started = append(f.started, names)
	return nil
}

func TestBootstrapAnswer(t *testing.T) {
	tests := []struct {
		name     string
		base     *fakeBase
		params   string
		accepted bool
		err      string
	}{
		{"accepted with the opt-in", &fakeBase{allowed: true}, "modules=traefik,harbor", true, ""},
		{"refused without the opt-in", &fakeBase{}, "modules=traefik", false, "not_allowed"},
		{"refused outside the catalog", &fakeBase{allowed: true}, "modules=evil", false, "invalid_modules"},
		{"refused without a dependency", &fakeBase{allowed: true}, "modules=nexus;domain=example.org", false, "invalid_modules"},
		{"refused with an invalid domain", &fakeBase{allowed: true}, "modules=traefik;domain=Evil_Domain", false, "invalid_modules"},
		{"refused while running", &fakeBase{allowed: true, busy: true}, "modules=traefik", false, "busy"},
		{"refused with another domain", &fakeBase{allowed: true, startErr: bootstrap.ErrDomainLocked}, "modules=traefik;domain=other.org", false, "domain_locked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			l, err := New(Config{PlatformURL: "https://platform.example", Base: tt.base, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.bootstrapAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != tt.accepted || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeBootstrap {
				t.Errorf("answer = %+v", resp)
			}
			if tt.accepted && (len(tt.base.started) != 1 || len(tt.base.started[0]) != 2) {
				t.Errorf("started = %v", tt.base.started)
			}
			if !tt.accepted && len(tt.base.started) != 0 {
				t.Errorf("install started on a refusal: %v", tt.base.started)
			}
		})
	}
}

func TestBootstrapRefusedWithoutBase(t *testing.T) {
	var logs bytes.Buffer
	l, _ := New(Config{PlatformURL: "https://platform.example", Logger: newLogger(&logs)})
	if resp := l.bootstrapAnswer(context.Background(), instruction.Instruction{Params: "modules=traefik"}); resp.Error != "not_allowed" {
		t.Errorf("answer = %+v", resp)
	}
}

func TestRemoveAnswer(t *testing.T) {
	tests := []struct {
		name     string
		base     *fakeBase
		params   string
		accepted bool
		err      string
	}{
		{"accepted with the opt-in", &fakeBase{allowed: true}, "module=harbor", true, ""},
		{"accepted with the data", &fakeBase{allowed: true}, "module=gitlab;data=erase", true, ""},
		{"refused in a shared namespace", &fakeBase{allowed: true, shared: true}, "module=gitlab;data=erase", false, "not_erasable"},
		{"refused for a platform module", &fakeBase{allowed: true}, "module=zitadel;data=erase", false, "invalid_modules"},
		{"refused without the opt-in", &fakeBase{}, "module=harbor", false, "not_allowed"},
		{"refused outside the catalog", &fakeBase{allowed: true}, "module=evil", false, "invalid_modules"},
		{"refused while installing", &fakeBase{allowed: true, busy: true}, "module=harbor", false, "busy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			l, err := New(Config{PlatformURL: "https://platform.example", Base: tt.base, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.removeAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != tt.accepted || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeRemoveModule {
				t.Errorf("answer = %+v", resp)
			}
			if tt.base.erased != (tt.accepted && strings.HasSuffix(tt.params, "erase")) {
				t.Errorf("erased = %v", tt.base.erased)
			}
			if tt.accepted != (len(tt.base.removed) == 1) {
				t.Errorf("removed = %v", tt.base.removed)
			}
		})
	}
}

func TestStandbyAnswer(t *testing.T) {
	const sleep = "module=gitlab;state=asleep"
	tests := []struct {
		name     string
		base     *fakeBase
		params   string
		accepted bool
		err      string
	}{
		{"sleep", &fakeBase{allowed: true}, sleep, true, ""},
		{"wake up", &fakeBase{allowed: true}, "module=gitlab;state=awake", true, ""},
		{"refused without the opt-in", &fakeBase{}, sleep, false, "not_allowed"},
		{"refused for a module the platform needs", &fakeBase{allowed: true}, "module=zitadel;state=asleep", false, "invalid_modules"},
		{"refused with an unknown state", &fakeBase{allowed: true}, "module=gitlab;state=off", false, "invalid_modules"},
		{"refused while installing", &fakeBase{allowed: true, standbyErr: bootstrap.ErrBusy}, sleep, false, "busy"},
		{"refused when absent", &fakeBase{allowed: true, standbyErr: bootstrap.ErrNotInstalled}, sleep, false, "not_installed"},
		{"cluster failure", &fakeBase{allowed: true, standbyErr: errors.New("boom")}, sleep, false, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			l, err := New(Config{PlatformURL: "https://platform.example", Base: tt.base, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.standbyAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != tt.accepted || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeStandby {
				t.Errorf("answer = %+v", resp)
			}
			if asleep, asked := tt.base.standby["gitlab"]; asked != tt.accepted || asleep != (tt.accepted && tt.params == sleep) {
				t.Errorf("standby = %v", tt.base.standby)
			}
		})
	}
}

func TestSettingsAnswer(t *testing.T) {
	const params = "module=gitlab;idle=7200;economy=on"
	for _, tt := range []struct {
		name, params, err string
		base              *fakeBase
	}{
		{"settings", params, "", &fakeBase{allowed: true}},
		{"refused without the opt-in", params, "not_allowed", &fakeBase{}},
		{"refused for a module the platform needs", "module=zitadel;idle=7200;economy=off", "invalid_modules", &fakeBase{allowed: true}},
		{"refused when too short", "module=gitlab;idle=60;economy=off", "invalid_modules", &fakeBase{allowed: true}},
		{"refused for a mode the service lacks", params, "invalid_modules", &fakeBase{allowed: true, configureErr: bootstrap.ErrNoSetting}},
		{"refused while installing", params, "busy", &fakeBase{allowed: true, configureErr: bootstrap.ErrBusy}},
		{"refused when absent", params, "not_installed", &fakeBase{allowed: true, configureErr: bootstrap.ErrNotInstalled}},
		{"cluster failure", params, "failed", &fakeBase{allowed: true, configureErr: errors.New("boom")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			l, err := New(Config{PlatformURL: "https://platform.example", Base: tt.base, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.settingsAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != (tt.err == "") || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeSettings {
				t.Errorf("answer = %+v", resp)
			}
			if resp.Accepted && (len(tt.base.configured) != 1 || tt.base.configured[0] != "gitlab 7200;on") {
				t.Errorf("configured = %v", tt.base.configured)
			}
		})
	}
}

func TestMemoryPolicyAnswer(t *testing.T) {
	for _, tt := range []struct {
		name, params, err string
		base              *fakeBase
	}{
		{"policy", "memory=off;limit=80", "", &fakeBase{allowed: true}},
		{"refused without the opt-in", "memory=off;limit=80", "not_allowed", &fakeBase{}},
		{"refused out of bounds", "memory=on;limit=10", "invalid_modules", &fakeBase{allowed: true}},
		{"cluster failure", "memory=off;limit=80", "failed", &fakeBase{allowed: true, configureErr: errors.New("boom")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, err := New(Config{PlatformURL: "https://platform.example", Base: tt.base, Logger: newLogger(&bytes.Buffer{})})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.settingsAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != (tt.err == "") || resp.Error != tt.err {
				t.Errorf("answer = %+v", resp)
			}
			if resp.Accepted && (len(tt.base.configured) != 1 || tt.base.configured[0] != "memory off;80") {
				t.Errorf("configured = %v", tt.base.configured)
			}
		})
	}
}

func TestUpdateAnswer(t *testing.T) {
	const forward = "module=gitlab;to=new"
	tests := []struct {
		name     string
		base     *fakeBase
		params   string
		accepted bool
		err      string
	}{
		{"update", &fakeBase{allowed: true}, forward, true, ""},
		{"go back", &fakeBase{allowed: true}, "module=gitlab;to=previous", true, ""},
		{"refused without the opt-in", &fakeBase{}, forward, false, "not_allowed"},
		{"refused for a module of the base", &fakeBase{allowed: true}, "module=zitadel;to=new", false, "invalid_modules"},
		{"a chosen version", &fakeBase{allowed: true}, "module=gitlab;to=19.7.0", true, ""},
		{"refused with a version the agent did not try", &fakeBase{allowed: true, updateErr: bootstrap.ErrNoVersion}, "module=gitlab;to=1.2.3", false, "no_version"},
		{"refused with an image tag", &fakeBase{allowed: true}, "module=gitlab;to=latest", false, "invalid_modules"},
		{"refused during another operation", &fakeBase{allowed: true, updateErr: bootstrap.ErrBusy}, forward, false, "busy"},
		{"refused when absent", &fakeBase{allowed: true, updateErr: bootstrap.ErrNotInstalled}, forward, false, "not_installed"},
		{"refused when asleep", &fakeBase{allowed: true, updateErr: bootstrap.ErrAsleep}, forward, false, "asleep"},
		{"refused when up to date", &fakeBase{allowed: true, updateErr: bootstrap.ErrNoVersion}, forward, false, "no_version"},
		{"cluster failure", &fakeBase{allowed: true, updateErr: errors.New("boom")}, forward, false, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			l, err := New(Config{PlatformURL: "https://platform.example", Base: tt.base, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.updateAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != tt.accepted || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeUpdate {
				t.Errorf("answer = %+v", resp)
			}
			if tt.accepted && (len(tt.base.updated) != 1 || !strings.HasSuffix(tt.params, tt.base.updated[0][strings.Index(tt.base.updated[0], "to="):])) {
				t.Errorf("updated = %v", tt.base.updated)
			}
		})
	}
}
