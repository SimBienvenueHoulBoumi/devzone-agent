package install

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Console : ce que la console du cluster donne à l'agent qui s'y enregistre (#158).
type Console struct {
	Platform string
	Token    string
	// CA : autorité autosignée de la console ; vide avec un émetteur adopté (autorité publique).
	CA []byte
}

// pollEvery : intervalle de lecture des Secrets ; raccourci dans les tests.
var pollEvery = 3 * time.Second

// Registered indique si l'agent du cluster a déjà échangé son jeton (agentToken dans son Secret).
func Registered(ctx context.Context, c Cluster) (bool, error) {
	v, err := secretValue(ctx, c, Namespace, SecretName, "agentToken")
	return v != "", err
}

// FromConsole lit l'URL de la console, son autorité et le jeton d'enregistrement qu'elle tient pour son cluster ;
// le jeton est attendu jusqu'à wait (la console l'écrit à son démarrage).
func FromConsole(ctx context.Context, c Cluster, namespace, secret, key string, wait time.Duration) (Console, error) {
	var out Console
	dep := &unstructured.Unstructured{}
	dep.SetAPIVersion("apps/v1")
	dep.SetKind("Deployment")
	dep.SetNamespace(namespace)
	dep.SetName("sentinel")
	cur, found, err := c.Get(ctx, dep)
	if err != nil {
		return out, fmt.Errorf("console: %w", err)
	}
	if !found {
		return out, fmt.Errorf("no console in namespace %s: run devzonectl console install first", namespace)
	}
	containers, _, _ := unstructured.NestedSlice(cur.Object, "spec", "template", "spec", "containers")
	for _, ct := range containers {
		env, _, _ := unstructured.NestedSlice(ct.(map[string]any), "env")
		for _, e := range env {
			if m := e.(map[string]any); m["name"] == "PLATFORM_URL" {
				out.Platform, _ = m["value"].(string)
			}
		}
	}
	if err := ValidatePlatform(out.Platform); err != nil {
		return out, fmt.Errorf("console PLATFORM_URL: %w", err)
	}
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace(namespace)
	cm.SetName("devzone-ca")
	if cur, found, err := c.Get(ctx, cm); err != nil {
		return out, fmt.Errorf("console certificate authority: %w", err)
	} else if found {
		ca, _, _ := unstructured.NestedString(cur.Object, "data", "devzone-ca.crt")
		out.CA = []byte(ca)
	}
	deadline := time.Now().Add(wait)
	for {
		tok, err := secretValue(ctx, c, namespace, secret, key)
		if err != nil {
			return out, fmt.Errorf("registration token: %w", err)
		}
		if tok != "" {
			out.Token = tok
			return out, nil
		}
		if !time.Now().Before(deadline) {
			return out, fmt.Errorf("no registration token in %s/%s after %s: is the console started with --local-cluster?", namespace, secret, wait)
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// WaitRegistered attend que l'agent ait échangé son jeton, jusqu'à wait.
func WaitRegistered(ctx context.Context, c Cluster, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		ok, err := Registered(ctx, c)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("the agent did not register in time: see kubectl -n devzone-agent logs deploy/devzone-agent")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// secretValue lit une clé d'un Secret ; Secret ou clé absents donnent une chaîne vide.
func secretValue(ctx context.Context, c Cluster, namespace, name, key string) (string, error) {
	s := &unstructured.Unstructured{}
	s.SetAPIVersion("v1")
	s.SetKind("Secret")
	s.SetNamespace(namespace)
	s.SetName(name)
	cur, found, err := c.Get(ctx, s)
	if err != nil || !found {
		return "", err
	}
	raw, _, _ := unstructured.NestedString(cur.Object, "data", key)
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", fmt.Errorf("secret %s/%s: %w", namespace, name, err)
	}
	return string(b), nil
}
