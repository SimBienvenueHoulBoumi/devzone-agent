package link

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
)

// fakeBase records the modules it was asked to install.
type fakeBase struct {
	allowed bool
	busy    bool
	started [][]string
	removed []string
}

func (f *fakeBase) Remove(_ context.Context, m bootstrap.Module) error {
	if f.busy {
		return bootstrap.ErrBusy
	}
	f.removed = append(f.removed, m.Name)
	return nil
}

func (f *fakeBase) Status(context.Context) *bootstrap.Status {
	return &bootstrap.Status{Allowed: f.allowed, Modules: []bootstrap.ModuleStatus{}}
}
func (f *fakeBase) Allowed(context.Context) bool { return f.allowed }
func (f *fakeBase) Start(_ context.Context, req bootstrap.Request) error {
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
			if tt.accepted != (len(tt.base.removed) == 1) {
				t.Errorf("removed = %v", tt.base.removed)
			}
		})
	}
}
