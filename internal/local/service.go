package local

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"strings"
)

// service : programme tenu en marche par launchd (macOS) ou systemd (Linux).
type service struct {
	Label, Description string
	Command            []string
	Log                string
	// System : service de la machine (relais) ; sinon service de la session de l'utilisateur.
	System bool
}

// launchd rend la définition macOS.
func (s service) launchd() []byte {
	var b bytes.Buffer
	str := func(v string) {
		b.WriteString("<string>")
		_ = xml.EscapeText(&b, []byte(v))
		b.WriteString("</string>\n")
	}
	b.WriteString(xml.Header + `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
<key>Label</key>
`)
	str(s.Label)
	b.WriteString("<key>ProgramArguments</key>\n<array>\n")
	for _, a := range s.Command {
		str(a)
	}
	b.WriteString("</array>\n<key>RunAtLoad</key>\n<true/>\n<key>KeepAlive</key>\n<true/>\n<key>ThrottleInterval</key>\n<integer>10</integer>\n<key>StandardOutPath</key>\n")
	str(s.Log)
	b.WriteString("<key>StandardErrorPath</key>\n")
	str(s.Log)
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

// systemd rend l'unité Linux. Le relais tourne sans root : utilisateur éphémère qui n'a que le droit d'ouvrir les
// ports 80 et 443.
func (s service) systemd() []byte {
	quoted := make([]string, len(s.Command))
	for i, a := range s.Command {
		quoted[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(a) + `"`
	}
	target, limits := "default.target", ""
	if s.System {
		target = "multi-user.target"
		limits = `DynamicUser=yes
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
`
	}
	return fmt.Appendf(nil, `# Managed by devzonectl: do not edit.
[Unit]
Description=%s

[Service]
Type=simple
ExecStart=%s
Restart=always
RestartSec=10
%s
[Install]
WantedBy=%s
`, s.Description, strings.Join(quoted, " "), limits, target)
}
