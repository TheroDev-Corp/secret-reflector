package reflector

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The allowlist shipped in deploy/msk-pilot.yaml must parse and must not include the Teleport CA.
func TestShippedPilotAllowlist(t *testing.T) {
	b, err := os.ReadFile("../../deploy/msk-pilot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.SplitN(string(b), "\n---\n", 2)[0]
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
		t.Fatal(err)
	}
	a, err := ParseAllowlist([]byte(cm.Data["allowlist.yaml"]))
	if err != nil {
		t.Fatal(err)
	}
	if got := a.Keys(); len(got) != 2 || got[0] != "cert-manager/wildcard-403404502-xyz-tls" || got[1] != "cert-manager/wildcard-therodev-tls" {
		t.Fatalf("pilot sources = %v", got)
	}
	if a.Has("teleport/teleport-cnpg-client-ca") {
		t.Fatal("Teleport CA must not be in the pilot")
	}
	if len(a.Targets("cert-manager/wildcard-therodev-tls")) != 13 || len(a.Targets("cert-manager/wildcard-403404502-xyz-tls")) != 5 {
		t.Fatal("unexpected target count")
	}
}
