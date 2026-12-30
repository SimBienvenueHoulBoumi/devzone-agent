package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/console"
)

// refusingExec fails the test when a program of the machine is started.
type refusingExec struct{ t *testing.T }

func (e refusingExec) Output(_ context.Context, _ []string, name string, args ...string) (string, error) {
	e.t.Errorf("%s %v started", name, args)
	return "", nil
}
func (e refusingExec) Run(ctx context.Context, env []string, name string, args ...string) error {
	_, err := e.Output(ctx, env, name, args...)
	return err
}
func (e refusingExec) LookPath(name string) (string, error) { return name, nil }

func TestLocalCommandsRefuseBadInputBeforeAnyProgram(t *testing.T) {
	prev := localExec
	localExec = refusingExec{t}
	t.Cleanup(func() { localExec = prev })
	for _, args := range [][]string{
		{"up", "extra"}, {"up", "--modules", "harbor"}, {"up", "--domain", "x y"}, {"up", "--name", "../../x"},
		{"stop", "--yes"}, {"delete", "--modules", "gitlab"}, {"password", "--name", "no-such-platform"}, {"machine"}, {"machine", "other"},
	} {
		if err := run(t.Context(), args, strings.NewReader("y\n"), io.Discard, nil); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

// Why: without this setting Traefik waits forever for a public address on a local machine.
func TestALocalConsoleKeepsTraefikInternal(t *testing.T) {
	f := &fakeConsole{}
	withConsole(t, f)
	opts := console.Defaults("devzone.internal")
	opts.InternalIngress = true
	if err := installConsole(t.Context(), "", "", "", opts, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !f.req.InternalIngress {
		t.Error("internal ingress not passed to the installation")
	}
}

// Why: every console reads this file; a missing key or a development version would announce nothing, or worse.
func TestVersionsFileOfARelease(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "dev"
	if err := runMachine(t.Context(), []string{"versions"}, io.Discard); err == nil {
		t.Error("versions of a development build published")
	}
	version = "v1.2.3"
	var out strings.Builder
	if err := runMachine(t.Context(), []string{"versions"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, `{"agent":"v1.2.3","sentinel":"v`) || !strings.Contains(got, `,"web":"v`) {
		t.Errorf("%s", got)
	}
}
