// Package deploy embarque les manifestes de l'agent : ils sont appliqués tels quels par
// « devzonectl agent install » (cmd/devzonectl), sans copie à resynchroniser.
package deploy

import _ "embed"

// Agent est le manifeste de l'agent (namespace, RBAC en lecture seule, Deployment).
//
//go:embed devzone-agent.yaml
var Agent []byte

// Installer est l'opt-in au bootstrap du socle (compte devzone-installer et droit d'impersonation).
//
//go:embed devzone-installer.yaml
var Installer []byte
