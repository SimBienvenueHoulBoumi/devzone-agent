// Package online lit la liste des versions essayées, publiée et signée par ce dépôt. Une installation propose ainsi une
// nouvelle version de GitLab ou de Nexus sans attendre un nouvel agent.
package online

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

const (
	// URL : liste signée, remplacée à chaque publication (.github/workflows/services.yml).
	URL = "https://github.com/SimBienvenueHoulBoumi/devzone-agent/releases/download/services/services.signed.json"
	// signer et issuer : seul ce workflow, sur la branche main, peut signer la liste. Pourquoi sans clé : la signature
	// vient de l'identité du workflow (Sigstore), aucun secret ne peut fuiter.
	signer = "https://github.com/SimBienvenueHoulBoumi/devzone-agent/.github/workflows/services.yml@refs/heads/main"
	issuer = "https://token.actions.githubusercontent.com"

	interval = 24 * time.Hour
	retry    = time.Hour
	timeout  = 30 * time.Second
	maxSize  = 256 << 10
)

// trustedRoot : clés publiques de Sigstore, livrées avec l'agent (gh attestation trusted-root). Si elles changent, un
// ancien agent refuse les nouvelles listes et garde la sienne.
//
//go:embed trusted_root.json
var trustedRoot []byte

// signedList : la liste et sa preuve dans un seul fichier, pour ne jamais lire l'une sans l'autre.
type signedList struct {
	Payload []byte          `json:"payload"`
	Bundle  json.RawMessage `json:"bundle"`
}

// Keep lit la liste au démarrage puis chaque jour et la donne à take, qui la refuse si elle est plus ancienne ; rend la
// main avec ctx. Une lecture impossible ne change rien : l'agent garde ses versions.
func Keep(ctx context.Context, url string, take func(bootstrap.Tried) bool, logger *slog.Logger) {
	client := &http.Client{Timeout: timeout}
	last := ""
	for {
		delay := interval
		list, err := read(ctx, client, url)
		if err != nil {
			delay = retry
			if msg := err.Error(); msg != last && ctx.Err() == nil {
				last = msg
				logger.Warn("tried versions not read, keeping the known ones", "err", err)
			}
		} else {
			last = ""
			if take(list) {
				logger.Info("tried versions read", "revision", list.Revision)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func read(ctx context.Context, client *http.Client, url string) (bootstrap.Tried, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return bootstrap.Tried{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return bootstrap.Tried{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return bootstrap.Tried{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return bootstrap.Tried{}, err
	}
	if len(raw) > maxSize {
		return bootstrap.Tried{}, fmt.Errorf("list larger than %d bytes", maxSize)
	}
	var signed signedList
	if err := json.Unmarshal(raw, &signed); err != nil {
		return bootstrap.Tried{}, fmt.Errorf("signed list: %w", err)
	}
	digest := sha256.Sum256(signed.Payload)
	if err := verifyDigest(signed.Bundle, digest[:], signer); err != nil {
		return bootstrap.Tried{}, fmt.Errorf("signature: %w", err)
	}
	return bootstrap.ParseTried(signed.Payload)
}

// verifyDigest vérifie que le workflow signer a signé un contenu de cette empreinte : certificat de Sigstore, présence au
// journal public et date, sans réseau.
func verifyDigest(proof []byte, digest []byte, signer string) error {
	material, err := root.NewTrustedRootFromJSON(trustedRoot)
	if err != nil {
		return err
	}
	b := new(bundle.Bundle)
	if err := b.UnmarshalJSON(bytes.TrimSpace(proof)); err != nil {
		return err
	}
	verifier, err := verify.NewVerifier(material, verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1))
	if err != nil {
		return err
	}
	identity, err := verify.NewShortCertificateIdentity(issuer, "", signer, "")
	if err != nil {
		return err
	}
	_, err = verifier.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha256", digest), verify.WithCertificateIdentity(identity)))
	return err
}
