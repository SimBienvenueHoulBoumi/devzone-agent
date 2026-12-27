package link

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/instruction"
)

// fakeUpdater records the versions it was asked to apply.
type fakeUpdater struct {
	fail    bool
	applied []string
}

func (f *fakeUpdater) Upgrade(_ context.Context, version string) error {
	if f.fail {
		return errors.New("patch refused")
	}
	f.applied = append(f.applied, version)
	return nil
}

func TestUpgradeAnswer(t *testing.T) {
	tests := []struct {
		name     string
		updater  *fakeUpdater
		params   string
		accepted bool
		err      string
	}{
		{"accepted", &fakeUpdater{}, "version=v0.30.0", true, ""},
		{"refused with a bad version", &fakeUpdater{}, "version=latest", false, "invalid_version"},
		{"refused without a version", &fakeUpdater{}, "module=harbor", false, "invalid_version"},
		{"reported when the patch fails", &fakeUpdater{fail: true}, "version=v0.30.0", false, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			l, err := New(Config{PlatformURL: "https://platform.example", Updater: tt.updater, Logger: newLogger(&logs)})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp := l.upgradeAnswer(context.Background(), instruction.Instruction{Nonce: "n1", Params: tt.params})
			if resp.Accepted != tt.accepted || resp.Error != tt.err || resp.Nonce != "n1" || resp.Type != instruction.TypeUpgrade {
				t.Errorf("answer = %+v", resp)
			}
			if tt.accepted != (len(tt.updater.applied) == 1) {
				t.Errorf("applied = %v", tt.updater.applied)
			}
		})
	}
}

func TestUpgradeRefusedWithoutUpdater(t *testing.T) {
	var logs bytes.Buffer
	l, _ := New(Config{PlatformURL: "https://platform.example", Logger: newLogger(&logs)})
	if resp := l.upgradeAnswer(context.Background(), instruction.Instruction{Params: "version=v0.30.0"}); resp.Error != "not_allowed" {
		t.Errorf("answer = %+v", resp)
	}
}
