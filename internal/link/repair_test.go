package link

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/repair"
)

// fakeRepairer records the repairs it was asked to start.
type fakeRepairer struct {
	err     error
	started []string
}

func (f *fakeRepairer) Start(_ context.Context, id string, req repair.Request) error {
	if f.err != nil {
		return f.err
	}
	f.started = append(f.started, id+" "+req.Target())
	return nil
}
func (f *fakeRepairer) Results() []repair.Result { return nil }
func (f *fakeRepairer) Kinds() []string          { return []string{repair.KindRestart} }

func TestRepairAnswer(t *testing.T) {
	const resync = "kind=resync;module=gitlab"
	tests := []struct {
		name    string
		allowed bool
		fail    error
		params  string
		err     string
	}{
		{"accepted with the opt-in", true, nil, resync, ""},
		{"refused without the opt-in", false, nil, resync, "not_allowed"},
		{"refused outside the list", true, nil, "kind=delete;module=gitlab", "unsupported"},
		{"refused without a target", true, nil, "kind=resync", "invalid_target"},
		{"refused on a protected target", true, repair.ErrProtected, resync, "protected"},
		{"refused while another one runs", true, repair.ErrBusy, resync, "busy"},
		{"refused without a previous version", true, repair.ErrNoPreviousVersion, resync, "no_previous_version"},
		{"refused without a memory limit", true, repair.ErrNoMemoryLimit, resync, "no_memory_limit"},
		{"refused at the ceiling", true, repair.ErrLimitReached, resync, "limit_reached"},
		{"reported when the cluster refuses", true, errors.New("forbidden"), resync, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			r := &fakeRepairer{err: tt.fail}
			l, err := New(Config{PlatformURL: "https://platform.example", Base: &fakeBase{allowed: tt.allowed}, Repairer: r, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatal(err)
			}
			resp := l.repairAnswer(context.Background(), instruction.Instruction{ID: "i1", Nonce: "n1", Params: tt.params})
			if resp.Accepted != (tt.err == "") || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeRepair {
				t.Errorf("answer = %+v", resp)
			}
			if resp.Accepted != (len(r.started) == 1) {
				t.Errorf("started = %v", r.started)
			}
		})
	}
	l, _ := New(Config{PlatformURL: "https://platform.example", Base: &fakeBase{allowed: true}})
	if resp := l.repairAnswer(context.Background(), instruction.Instruction{Params: resync}); resp.Error != "not_allowed" {
		t.Errorf("without a repairer: %+v", resp)
	}
}
