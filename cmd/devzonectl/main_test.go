package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/install"
)

// nopCluster accepts everything and is always ready.
type nopCluster struct{ applied int }

func (n *nopCluster) Apply(context.Context, *unstructured.Unstructured) error {
	n.applied++
	return nil
}
func (n *nopCluster) Delete(context.Context, *unstructured.Unstructured) error { return nil }
func (n *nopCluster) UpsertSecretKey(context.Context, string, string, string, []byte) error {
	return nil
}
func (n *nopCluster) UpsertConfigMapKey(context.Context, string, string, string, string) error {
	return nil
}
func (n *nopCluster) DeploymentReady(context.Context, string, string) (bool, error) { return true, nil }

func opener(c install.Cluster, gotCtx *string) clusterFactory {
	return func(_, kubeContext string) (install.Cluster, string, error) {
		*gotCtx = kubeContext
		return c, "resolved", nil
	}
}

func TestInstallReadsTheTokenFromStdin(t *testing.T) {
	c := &nopCluster{}
	var ctxName string
	var out bytes.Buffer
	args := []string{"agent", "install", "--platform", "https://devzone.example", "--token", "-", "--version", "v1.0.0", "--context", "lab", "--wait", "0s"}
	if err := run(context.Background(), args, strings.NewReader("tok\n"), &out, opener(c, &ctxName)); err != nil {
		t.Fatalf("install: %v", err)
	}
	if ctxName != "lab" || c.applied == 0 || !strings.Contains(out.String(), "context resolved") {
		t.Errorf("context = %q, applied = %d, out = %s", ctxName, c.applied, out.String())
	}
}

func TestInstallRefusesBadInputBeforeTouchingTheCluster(t *testing.T) {
	opened := false
	open := func(string, string) (install.Cluster, string, error) {
		opened = true
		return nil, "", errors.New("unused")
	}
	for _, args := range [][]string{
		{"agent", "install", "--platform", "http://x", "--token", "t", "--version", "v1.0.0"},
		{"agent", "install", "--platform", "https://x", "--token", "t"},
		{"agent", "install", "--platform", "https://x", "--version", "v1.0.0"},
		{"agent", "install", "--platform", "https://x", "--token", "t", "--version", "v1.0.0", "extra"},
		{"agent", "unknown"},
		{"other"},
	} {
		if err := run(context.Background(), args, strings.NewReader(""), &bytes.Buffer{}, open); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if opened {
		t.Error("the cluster was opened for invalid input")
	}
}

func TestOptInCommandsAndVersion(t *testing.T) {
	var ctxName string
	for _, cmd := range []string{"allow-bootstrap", "revoke-bootstrap"} {
		var out bytes.Buffer
		if err := run(context.Background(), []string{"agent", cmd}, nil, &out, opener(&nopCluster{}, &ctxName)); err != nil {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"version"}, nil, &out, nil); err != nil || strings.TrimSpace(out.String()) != version {
		t.Errorf("version = %q, %v", out.String(), err)
	}
}
