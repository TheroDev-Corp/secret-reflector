package reflector

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The MSK pilot: only the two wildcard TLS sources, with their approved targets.
const mskPilot = `
sources:
  - source: cert-manager/wildcard-therodev-tls
    targets: [3xui, argocd, netbird]
  - source: cert-manager/wildcard-403404502-xyz-tls
    targets: [proxy, remnanode-relay-03]
`

func pilotFixture(t *testing.T, namespaces []string, secrets ...*corev1.Secret) *fixture {
	t.Helper()
	f := newFixture(t, namespaces, secrets...)
	a, err := ParseAllowlist([]byte(mskPilot))
	if err != nil {
		t.Fatal(err)
	}
	f.r.Allow = a
	return f
}

func TestParseAllowlistRejectsBadInput(t *testing.T) {
	bad := map[string]string{
		"empty":            `sources: []`,
		"no slash":         "sources:\n  - source: wildcard\n    targets: [a]",
		"no targets":       "sources:\n  - source: cm/w\n    targets: []",
		"regex target":     "sources:\n  - source: cm/w\n    targets: [\"a.*\"]",
		"duplicate":        "sources:\n  - source: cm/w\n    targets: [a]\n  - source: cm/w\n    targets: [b]",
		"self target":      "sources:\n  - source: cm/w\n    targets: [cm]",
		"unknown field":    "sources:\n  - source: cm/w\n    targets: [a]\n    extra: 1",
		"nested name path": "sources:\n  - source: cm/w/x\n    targets: [a]",
	}
	for name, in := range bad {
		if _, err := ParseAllowlist([]byte(in)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := ParseAllowlist([]byte(mskPilot)); err != nil {
		t.Fatalf("pilot allowlist: %v", err)
	}
}

func TestAllowlistIgnoresUnlistedAnnotatedSource(t *testing.T) {
	// Teleport CNPG CA is annotated for Emberstack but not in the pilot: nothing may happen to it.
	ca := source("teleport", "teleport-cnpg-client-ca", "5", "identity,netbird", corev1.SecretTypeOpaque, "ca")
	caCopy := autoCopy("identity", "teleport-cnpg-client-ca", "teleport/teleport-cnpg-client-ca", "4", corev1.SecretTypeOpaque, "old-ca")
	f := pilotFixture(t, []string{"teleport", "identity", "netbird"}, ca, caCopy)
	f.client.ClearActions()
	if err := f.r.Reconcile(context.Background(), "teleport/teleport-cnpg-client-ca"); err != nil {
		t.Fatal(err)
	}
	if len(f.client.Actions()) != 0 {
		t.Errorf("unlisted source caused API calls: %v", f.client.Actions())
	}
	f.absent(t, "netbird", "teleport-cnpg-client-ca")
	if got := f.get(t, "identity", "teleport-cnpg-client-ca"); string(got.Data["tls.crt"]) != "old-ca" {
		t.Error("copy of an unlisted source was changed")
	}
	if f.r.SourceOfAllowed(ca) != "" || f.r.SourceOfAllowed(caCopy) != "" {
		t.Error("events of an unlisted source must not be queued")
	}
}

func TestAllowlistTargetsComeFromListNotAnnotations(t *testing.T) {
	// Source annotations ask for homarr and remnashop; the allowlist says 3xui, argocd, netbird.
	src := source("cert-manager", "wildcard-therodev-tls", "7", "homarr,remnashop,3xui", corev1.SecretTypeTLS, "v7")
	f := pilotFixture(t, []string{"cert-manager", "3xui", "argocd", "netbird", "homarr", "remnashop"}, src)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-therodev-tls"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"3xui", "argocd", "netbird"} {
		f.get(t, n, "wildcard-therodev-tls")
	}
	for _, n := range []string{"homarr", "remnashop"} {
		f.absent(t, n, "wildcard-therodev-tls")
	}
}

func TestAllowlistSourceNeedsNoAnnotations(t *testing.T) {
	src := source("cert-manager", "wildcard-403404502-xyz-tls", "3", "", corev1.SecretTypeTLS, "v3")
	src.Annotations = nil
	f := pilotFixture(t, []string{"cert-manager", "proxy", "remnanode-relay-03"}, src)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-403404502-xyz-tls"); err != nil {
		t.Fatal(err)
	}
	f.get(t, "proxy", "wildcard-403404502-xyz-tls")
	f.get(t, "remnanode-relay-03", "wildcard-403404502-xyz-tls")
}

func TestAllowlistNeverDeletesOutsideList(t *testing.T) {
	src := source("cert-manager", "wildcard-therodev-tls", "7", "3xui", corev1.SecretTypeTLS, "v7")
	// an Emberstack copy in a namespace that is not approved for the pilot
	outside := autoCopy("homarr", "wildcard-therodev-tls", "cert-manager/wildcard-therodev-tls", "6", corev1.SecretTypeTLS, "v6")
	f := pilotFixture(t, []string{"cert-manager", "3xui", "argocd", "netbird", "homarr"}, src, outside)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-therodev-tls"); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, "homarr", "wildcard-therodev-tls")
	if got.UID != outside.UID || string(got.Data["tls.crt"]) != "v6" {
		t.Error("copy outside the allowlist was touched")
	}
}

func TestAllowlistDeletedSourceRemovesOnlyListedCopies(t *testing.T) {
	in := autoCopy("3xui", "wildcard-therodev-tls", "cert-manager/wildcard-therodev-tls", "7", corev1.SecretTypeTLS, "v7")
	outside := autoCopy("homarr", "wildcard-therodev-tls", "cert-manager/wildcard-therodev-tls", "7", corev1.SecretTypeTLS, "v7")
	f := pilotFixture(t, []string{"3xui", "homarr"}, in, outside)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-therodev-tls"); err != nil {
		t.Fatal(err)
	}
	f.absent(t, "3xui", "wildcard-therodev-tls")
	f.get(t, "homarr", "wildcard-therodev-tls")
}

func TestAllowlistForeignTargetUntouched(t *testing.T) {
	// MSK today: an Opaque Secret with the source's name in proxy that is not a copy.
	src := source("cert-manager", "wildcard-403404502-xyz-tls", "3", "", corev1.SecretTypeTLS, "v3")
	fg := foreign("proxy", "wildcard-403404502-xyz-tls", corev1.SecretTypeOpaque)
	f := pilotFixture(t, []string{"cert-manager", "proxy", "remnanode-relay-03"}, src, fg)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-403404502-xyz-tls"); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, "proxy", "wildcard-403404502-xyz-tls"); got.UID != fg.UID || got.Type != corev1.SecretTypeOpaque {
		t.Error("foreign Secret in an approved namespace was changed")
	}
	if testutil.ToFloat64(f.r.Metrics.ForeignSkips) != 1 {
		t.Error("foreign skip not counted")
	}
}

func TestConflictingWriterIsDetected(t *testing.T) {
	src := source("cert-manager", "wildcard-therodev-tls", "8", "3xui", corev1.SecretTypeTLS, "v8")
	cp := autoCopy("3xui", "wildcard-therodev-tls", "cert-manager/wildcard-therodev-tls", "7", corev1.SecretTypeTLS, "v7")
	t1, t2 := metav1.NewTime(time.Now().Add(-time.Hour)), metav1.NewTime(time.Now())
	cp.ManagedFields = []metav1.ManagedFieldsEntry{
		{Manager: FieldManager, Operation: metav1.ManagedFieldsOperationUpdate, Time: &t1},
		{Manager: "ES.Kubernetes.Reflector", Operation: metav1.ManagedFieldsOperationUpdate, Time: &t2},
	}
	f := pilotFixture(t, []string{"cert-manager", "3xui", "argocd", "netbird"}, src, cp)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-therodev-tls"); err != nil {
		t.Fatal(err)
	}
	if testutil.ToFloat64(f.r.Metrics.ConflictingWriter) != 1 {
		t.Error("a second writer after secret-reflector must be reported")
	}
}

func TestAdoptionIsNotAConflict(t *testing.T) {
	// A copy written only by Emberstack before the switch is adopted silently.
	src := source("cert-manager", "wildcard-therodev-tls", "8", "3xui", corev1.SecretTypeTLS, "v8")
	cp := autoCopy("3xui", "wildcard-therodev-tls", "cert-manager/wildcard-therodev-tls", "7", corev1.SecretTypeTLS, "v7")
	t2 := metav1.NewTime(time.Now())
	cp.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "ES.Kubernetes.Reflector", Operation: metav1.ManagedFieldsOperationUpdate, Time: &t2}}
	f := pilotFixture(t, []string{"cert-manager", "3xui", "argocd", "netbird"}, src, cp)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard-therodev-tls"); err != nil {
		t.Fatal(err)
	}
	if testutil.ToFloat64(f.r.Metrics.ConflictingWriter) != 0 {
		t.Error("adoption must not be reported as a conflict")
	}
}

func TestAllowlistSourceKeysAndGauges(t *testing.T) {
	f := pilotFixture(t, nil)
	keys := f.r.SourceKeys()
	if len(keys) != 2 || keys[0] != "cert-manager/wildcard-403404502-xyz-tls" || keys[1] != "cert-manager/wildcard-therodev-tls" {
		t.Errorf("keys=%v", keys)
	}
}
