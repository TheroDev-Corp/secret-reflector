package reflector

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func ns(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func source(ns, name, rv, auto string, typ corev1.SecretType, data string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, ResourceVersion: rv, UID: types.UID("src-" + rv),
			Labels: map[string]string{"app": "certs"},
			Annotations: map[string]string{
				AnnAllowed: "true", AnnAllowedNS: ".*", AnnAutoEnabled: "true", AnnAutoNS: auto,
			}},
		Type: typ, Data: map[string][]byte{"tls.crt": []byte(data)},
	}
}

func autoCopy(ns, name, sourceKey, version string, typ corev1.SecretType, data string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("copy-" + ns),
			Annotations: map[string]string{AnnReflects: sourceKey, AnnAuto: "True", AnnVersion: version}},
		Type: typ, Data: map[string][]byte{"tls.crt": []byte(data)},
	}
}

func foreign(ns, name string, typ corev1.SecretType) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("foreign-" + ns)},
		Type: typ, Data: map[string][]byte{"tls.crt": []byte("old")}}
}

// meta turns a Secret into what the metadata informer stores.
func meta(s *corev1.Secret) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: *s.ObjectMeta.DeepCopy()}
}

type fixture struct {
	r      *Reconciler
	client *fake.Clientset
}

func newFixture(t *testing.T, namespaces []string, secrets ...*corev1.Secret) *fixture {
	t.Helper()
	var objs []runtime.Object
	nsIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, n := range namespaces {
		objs = append(objs, ns(n))
		_ = nsIdx.Add(ns(n))
	}
	secIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, s := range secrets {
		objs = append(objs, s)
		_ = secIdx.Add(meta(s))
	}
	c := fake.NewClientset(objs...)
	return &fixture{client: c, r: &Reconciler{Client: c, SecretMeta: secIdx, Namespaces: nsIdx, Metrics: NewMetrics(nil, nil)}}
}

func (f *fixture) get(t *testing.T, ns, name string) *corev1.Secret {
	t.Helper()
	s, err := f.client.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s/%s: %v", ns, name, err)
	}
	return s
}

func (f *fixture) absent(t *testing.T, ns, name string) {
	t.Helper()
	if _, err := f.client.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("%s/%s should not exist (err=%v)", ns, name, err)
	}
}

func (f *fixture) writes() (n int) {
	for _, a := range f.client.Actions() {
		switch a.GetVerb() {
		case "create", "update", "delete", "patch":
			n++
		}
	}
	return n
}

func TestMatchList(t *testing.T) {
	cases := []struct {
		list, ns string
		want     bool
	}{
		{"a,b", "b", true},
		{"a, b ", "b", true},
		{"a,b", "bb", false},
		{"remnanode-relay-.*", "remnanode-relay-04", true},
		{"remnanode-relay-.*", "x-remnanode-relay-04", false}, // anchored
		{".*", "anything", true},
		{"[invalid", "[invalid", true}, // exact match still works
		{"[invalid", "x", false},
		{"", "x", false},
	}
	for _, c := range cases {
		if got := MatchList(c.list, c.ns); got != c.want {
			t.Errorf("MatchList(%q,%q)=%v want %v", c.list, c.ns, got, c.want)
		}
	}
}

func TestWants(t *testing.T) {
	a := map[string]string{AnnAllowedNS: "identity,netbird,teleport", AnnAutoNS: "identity,netbird,teleport,extra"}
	if !Wants(a, "teleport", "netbird") {
		t.Error("netbird must be wanted")
	}
	if Wants(a, "teleport", "teleport") {
		t.Error("source namespace must never be a target")
	}
	if Wants(a, "teleport", "extra") {
		t.Error("auto namespace outside the allowed list must not be wanted")
	}
	if !Wants(map[string]string{AnnAutoNS: "x"}, "s", "x") {
		t.Error("empty allowed list means allowed everywhere")
	}
	if Wants(map[string]string{AnnAllowedNS: ".*"}, "s", "x") {
		t.Error("no auto list means no automatic copies")
	}
}

func TestCreatesCopiesOnlyInMatchingNamespaces(t *testing.T) {
	src := source("cert-manager", "wildcard", "10", "a,b,missing", corev1.SecretTypeTLS, "v10")
	f := newFixture(t, []string{"cert-manager", "a", "b", "c"}, src)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		c := f.get(t, n, "wildcard")
		if string(c.Data["tls.crt"]) != "v10" || c.Type != corev1.SecretTypeTLS {
			t.Errorf("%s: wrong copy %v %s", n, c.Data, c.Type)
		}
		if c.Annotations[AnnReflects] != "cert-manager/wildcard" || c.Annotations[AnnAuto] != "True" || c.Annotations[AnnVersion] != "10" {
			t.Errorf("%s: wrong annotations %v", n, c.Annotations)
		}
		if c.Labels["app"] != "certs" {
			t.Errorf("%s: labels not copied", n)
		}
	}
	f.absent(t, "c", "wildcard")
	if got := testutil.ToFloat64(f.r.Metrics.Writes.WithLabelValues("create")); got != 2 {
		t.Errorf("creates=%v want 2", got)
	}
}

func TestSkipsNamespaceBeingDeleted(t *testing.T) {
	src := source("cert-manager", "wildcard", "10", "a", corev1.SecretTypeTLS, "v10")
	f := newFixture(t, []string{"cert-manager"}, src)
	now := metav1.Now()
	_ = f.r.Namespaces.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a", DeletionTimestamp: &now}})
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	f.absent(t, "a", "wildcard")
}

func TestUpToDateCopyMakesNoWrites(t *testing.T) {
	src := source("cert-manager", "wildcard", "10", "a", corev1.SecretTypeTLS, "v10")
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "10", corev1.SecretTypeTLS, "v10")
	f := newFixture(t, []string{"cert-manager", "a"}, src, cp)
	f.client.ClearActions()
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	if w := f.writes(); w != 0 {
		t.Errorf("writes=%d want 0", w)
	}
	// only the source is read; the up-to-date copy is not fetched at all
	gets := 0
	for _, a := range f.client.Actions() {
		if a.GetVerb() == "get" {
			gets++
		}
	}
	if gets != 1 {
		t.Errorf("gets=%d want 1 (source only)", gets)
	}
}

func TestRotationUpdatesCopyInPlace(t *testing.T) {
	src := source("cert-manager", "wildcard", "11", "a", corev1.SecretTypeTLS, "v11")
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "10", corev1.SecretTypeTLS, "v10")
	cp.Annotations["keep.me/too"] = "yes"
	f := newFixture(t, []string{"cert-manager", "a"}, src, cp)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, "a", "wildcard")
	if string(got.Data["tls.crt"]) != "v11" || got.Annotations[AnnVersion] != "11" {
		t.Errorf("not updated: %s %v", got.Data["tls.crt"], got.Annotations)
	}
	if got.UID != cp.UID {
		t.Errorf("UID changed: %s -> %s", cp.UID, got.UID)
	}
	if got.Annotations["keep.me/too"] != "yes" {
		t.Error("foreign annotation on the copy was dropped")
	}
}

func TestAdoptsEmberstackCopyWithoutRewrite(t *testing.T) {
	// A copy written by Emberstack carries the same annotations; with a matching version
	// it must be left exactly as is.
	src := source("cert-manager", "wildcard", "42", "a", corev1.SecretTypeTLS, "v42")
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "42", corev1.SecretTypeTLS, "v42")
	f := newFixture(t, []string{"cert-manager", "a"}, src, cp)
	f.client.ClearActions()
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	if f.writes() != 0 || f.get(t, "a", "wildcard").UID != cp.UID {
		t.Error("Emberstack copy was rewritten")
	}
}

func TestForeignSecretIsNeverTouched(t *testing.T) {
	src := source("cert-manager", "wildcard", "10", "proxy,a", corev1.SecretTypeTLS, "v10")
	fg := foreign("proxy", "wildcard", corev1.SecretTypeOpaque)
	f := newFixture(t, []string{"cert-manager", "proxy", "a"}, src, fg)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, "proxy", "wildcard")
	if got.UID != fg.UID || string(got.Data["tls.crt"]) != "old" || got.Type != corev1.SecretTypeOpaque {
		t.Error("foreign Secret was modified")
	}
	if testutil.ToFloat64(f.r.Metrics.ForeignSkips) != 1 {
		t.Error("foreign skip not counted")
	}
	f.get(t, "a", "wildcard") // the other target is still served
}

func TestTypeChangeRecreatesOwnCopy(t *testing.T) {
	src := source("cert-manager", "wildcard", "11", "a", corev1.SecretTypeTLS, "v11")
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "10", corev1.SecretTypeOpaque, "v10")
	f := newFixture(t, []string{"cert-manager", "a"}, src, cp)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, "a", "wildcard")
	if got.Type != corev1.SecretTypeTLS || string(got.Data["tls.crt"]) != "v11" {
		t.Errorf("not recreated: %s %s", got.Type, got.Data["tls.crt"])
	}
	if testutil.ToFloat64(f.r.Metrics.Writes.WithLabelValues("recreate")) != 1 {
		t.Error("recreate not counted")
	}
}

func TestDeletedSourceRemovesOnlyItsCopies(t *testing.T) {
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "10", corev1.SecretTypeTLS, "v10")
	other := autoCopy("b", "wildcard", "other-ns/wildcard", "3", corev1.SecretTypeTLS, "x")
	fg := foreign("c", "wildcard", corev1.SecretTypeTLS)
	f := newFixture(t, []string{"a", "b", "c"}, cp, other, fg) // source is gone
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	f.absent(t, "a", "wildcard")
	f.get(t, "b", "wildcard")
	f.get(t, "c", "wildcard")
}

func TestSourceWithoutAnnotationsRemovesItsCopies(t *testing.T) {
	src := source("cert-manager", "wildcard", "12", "a", corev1.SecretTypeTLS, "v12")
	src.Annotations = nil // e.g. secretTemplate removed from the Certificate
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "11", corev1.SecretTypeTLS, "v11")
	f := newFixture(t, []string{"cert-manager", "a"}, src, cp)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	f.absent(t, "a", "wildcard")
}

func TestNamespaceLeavingListRemovesCopy(t *testing.T) {
	src := source("cert-manager", "wildcard", "10", "a", corev1.SecretTypeTLS, "v10")
	cp := autoCopy("b", "wildcard", "cert-manager/wildcard", "10", corev1.SecretTypeTLS, "v10")
	f := newFixture(t, []string{"cert-manager", "a", "b"}, src, cp)
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatal(err)
	}
	f.absent(t, "b", "wildcard")
	f.get(t, "a", "wildcard")
}

func TestReplacedCopyIsNotDeleted(t *testing.T) {
	// The cache still shows our copy, but the object was replaced by someone else (new UID):
	// the UID precondition must keep the new object.
	cp := autoCopy("a", "wildcard", "cert-manager/wildcard", "10", corev1.SecretTypeTLS, "v10")
	f := newFixture(t, []string{"a"}, cp)
	f.client.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "wildcard", errors.New("uid precondition failed"))
	})
	if err := f.r.Reconcile(context.Background(), "cert-manager/wildcard"); err != nil {
		t.Fatalf("conflict on delete must not be an error: %v", err)
	}
	if testutil.ToFloat64(f.r.Metrics.Writes.WithLabelValues("delete")) != 0 {
		t.Error("delete counted although precondition failed")
	}
}

func TestOneFailingTargetDoesNotBlockOthers(t *testing.T) {
	src := source("cert-manager", "wildcard", "10", "a,b,c", corev1.SecretTypeTLS, "v10")
	f := newFixture(t, []string{"cert-manager", "a", "b", "c"}, src)
	f.client.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "b" {
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "wildcard", errors.New("denied by policy"))
		}
		return false, nil, nil
	})
	err := f.r.Reconcile(context.Background(), "cert-manager/wildcard")
	if err == nil {
		t.Fatal("expected an error so the source is retried")
	}
	f.get(t, "a", "wildcard")
	f.get(t, "c", "wildcard")
	f.absent(t, "b", "wildcard")
	if testutil.ToFloat64(f.r.Metrics.Errors.WithLabelValues("create")) != 1 {
		t.Error("error not counted")
	}
}

func TestSourceOf(t *testing.T) {
	src := source("cert-manager", "w", "1", "a", corev1.SecretTypeTLS, "")
	if SourceOf(src) != "cert-manager/w" {
		t.Error("source key")
	}
	if SourceOf(autoCopy("a", "w", "cert-manager/w", "1", corev1.SecretTypeTLS, "")) != "cert-manager/w" {
		t.Error("copy maps to its source")
	}
	if SourceOf(foreign("a", "w", corev1.SecretTypeTLS)) != "" {
		t.Error("unrelated Secret")
	}
}

func TestSourceKeysCountsGauges(t *testing.T) {
	src := source("cert-manager", "w", "1", "a", corev1.SecretTypeTLS, "")
	cp := autoCopy("a", "w", "cert-manager/w", "1", corev1.SecretTypeTLS, "")
	f := newFixture(t, []string{"a"}, src, cp, foreign("b", "x", corev1.SecretTypeOpaque))
	if keys := f.r.SourceKeys(); len(keys) != 1 || keys[0] != "cert-manager/w" {
		t.Errorf("keys=%v", keys)
	}
	if testutil.ToFloat64(f.r.Metrics.Sources) != 1 || testutil.ToFloat64(f.r.Metrics.Copies) != 1 {
		t.Error("gauges")
	}
}
