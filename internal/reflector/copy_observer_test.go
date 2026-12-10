package reflector

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testSource = "src/cert"

func observerFixture(t *testing.T, targets string, namespaces []*corev1.Namespace, secrets ...*corev1.Secret) (*CopyObserver, *fake.Clientset, *metadatafake.FakeMetadataClient) {
	t.Helper()
	allow, err := ParseAllowlist([]byte("sources: [{source: " + testSource + ", targets: [" + targets + "]}]"))
	if err != nil {
		t.Fatal(err)
	}
	scheme := metadatafake.NewTestScheme()
	scheme.AddKnownTypeWithName(corev1.SchemeGroupVersion.WithKind("Secret"), &metav1.PartialObjectMetadata{})
	var objects, metadataObjects []runtime.Object
	for _, namespace := range namespaces {
		objects = append(objects, namespace)
	}
	for _, secret := range secrets {
		objects = append(objects, secret)
		metadataObjects = append(metadataObjects, meta(secret))
	}
	kc := fake.NewClientset(objects...)
	mc := metadatafake.NewSimpleMetadataClient(scheme, metadataObjects...)
	return NewCopyObserver(kc, mc, allow), kc, mc
}

func observe(o *CopyObserver) map[string]copyStatus {
	statuses := map[string]copyStatus{}
	o.checkSource(context.Background(), testSource, func(pair copyPair, status copyStatus) {
		statuses[pair.targetNamespace] = status
	})
	return statuses
}

func assertStatuses(t *testing.T, got, want map[string]copyStatus) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}
}

func secretRequests(t *testing.T, actions []k8stesting.Action) []string {
	t.Helper()
	var keys []string
	for _, action := range actions {
		get, ok := action.(k8stesting.GetAction)
		if !ok || action.GetVerb() != "get" {
			t.Fatalf("observer made %s request to %s", action.GetVerb(), action.GetResource().Resource)
		}
		if action.GetResource().Resource == "secrets" {
			keys = append(keys, action.GetNamespace()+"/"+get.GetName())
		}
	}
	slices.Sort(keys)
	return keys
}

func TestCopyObserverStatusesAndPayloadScope(t *testing.T) {
	src := source("src", "cert", "13", "", corev1.SecretTypeTLS, "fake payload")
	current := autoCopy("current", "cert", testSource, "old", corev1.SecretTypeOpaque, "fake payload")
	delete(current.Annotations, AnnAuto) // a manually annotated copy
	drifted := autoCopy("drifted", "cert", testSource, "13", corev1.SecretTypeTLS, "different")
	keyMismatch := autoCopy("keys", "cert", testSource, "13", corev1.SecretTypeTLS, "fake payload")
	keyMismatch.Data = map[string][]byte{"other-key": []byte("fake payload")}
	terminating := ns("terminating")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	o, kc, mc := observerFixture(t, "current,current,drifted,keys,missing,pending,terminating,foreign,denied",
		[]*corev1.Namespace{ns("current"), ns("drifted"), ns("keys"), ns("missing"), terminating, ns("foreign"), ns("denied")},
		src, current, drifted, keyMismatch, foreign("foreign", "cert", corev1.SecretTypeOpaque),
		foreign("unrelated", "cert", corev1.SecretTypeOpaque), foreign("current", "unrelated", corev1.SecretTypeOpaque))
	mc.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "denied" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "cert", fmt.Errorf("denied"))
		}
		return false, nil, nil
	})
	want := map[string]copyStatus{
		"current": copyCurrent, "drifted": copyDrifted, "keys": copyDrifted, "missing": copyMissing,
		"pending": copyNamespacePending, "terminating": copyNamespacePending, "foreign": copyForeign, "denied": copyUnavailable,
	}
	assertStatuses(t, observe(o), want)
	if got := secretRequests(t, kc.Actions()); !slices.Equal(got, []string{"current/cert", "drifted/cert", "keys/cert", testSource}) {
		t.Fatalf("payload GETs = %v", got)
	}
	wantMetadata := []string{"current/cert", "denied/cert", "drifted/cert", "foreign/cert", "keys/cert", "missing/cert"}
	for range len(want) + 1 {
		wantMetadata = append(wantMetadata, testSource)
	}
	slices.Sort(wantMetadata)
	if got := secretRequests(t, mc.Actions()); !slices.Equal(got, wantMetadata) {
		t.Fatalf("metadata GETs = %v, want %v", got, wantMetadata)
	}
	kc.ClearActions()
	assertStatuses(t, observe(o), want)
	if got := secretRequests(t, kc.Actions()); len(got) != 0 {
		t.Fatalf("payload GETs for unchanged versions = %v", got)
	}
}

func TestCopyObserverMissingSource(t *testing.T) {
	o, kc, _ := observerFixture(t, "pending,current", []*corev1.Namespace{ns("current")})
	assertStatuses(t, observe(o), map[string]copyStatus{"pending": copySourceMissing, "current": copySourceMissing})
	if len(kc.Actions()) != 0 {
		t.Fatal("missing source triggered target or payload requests")
	}
}

func TestCopyObserverRacesAndRetries(t *testing.T) {
	for _, raced := range []string{"source UID", "source resource version", "target UID", "target resource version", "reflected version", "target disappears"} {
		t.Run(raced, func(t *testing.T) {
			src := source("src", "cert", "13", "", corev1.SecretTypeTLS, "fake")
			dst := autoCopy("target", "cert", testSource, "13", corev1.SecretTypeTLS, "fake")
			o, kc, _ := observerFixture(t, "target", []*corev1.Namespace{ns("target")}, src, dst)
			hit := false
			kc.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if hit {
					return false, nil, nil
				}
				sourceRace := raced == "source UID" || raced == "source resource version"
				if (a.GetNamespace() == "src") != sourceRace {
					return false, nil, nil
				}
				hit = true
				obj := dst.DeepCopy()
				if sourceRace {
					obj = src.DeepCopy()
				}
				switch raced {
				case "source UID", "target UID":
					obj.UID = "recreated"
				case "source resource version", "target resource version":
					obj.ResourceVersion = "20"
				case "reflected version":
					obj.Annotations[AnnVersion] = "12"
				case "target disappears":
					return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "cert")
				}
				return true, obj, nil
			})
			assertStatuses(t, observe(o), map[string]copyStatus{"target": copyUnavailable})
			assertStatuses(t, observe(o), map[string]copyStatus{"target": copyCurrent})
		})
	}
}

func TestCopyObserverSourceRotatesBetweenTargets(t *testing.T) {
	src := source("src", "cert", "13", "", corev1.SecretTypeTLS, "A")
	first := autoCopy("first", "cert", testSource, "13", corev1.SecretTypeTLS, "A")
	second := autoCopy("second", "cert", testSource, "13", corev1.SecretTypeTLS, "B")
	o, kc, mc := observerFixture(t, "first,second", []*corev1.Namespace{ns("first"), ns("second")}, src, first, second)
	kc.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != "first" || src.ResourceVersion != "13" {
			return false, nil, nil
		}
		src.ResourceVersion = "20"
		src.Data["tls.crt"] = []byte("C")
		second.ResourceVersion = "21"
		second.Data["tls.crt"] = []byte("A")
		for _, secret := range []*corev1.Secret{src, second} {
			if err := kc.Tracker().Update(secretResource, secret, secret.Namespace); err != nil {
				t.Fatal(err)
			}
			if err := mc.Tracker().Update(secretResource, meta(secret), secret.Namespace); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})

	assertStatuses(t, observe(o), map[string]copyStatus{"first": copyUnavailable, "second": copyDrifted})
	assertStatuses(t, observe(o), map[string]copyStatus{"first": copyDrifted, "second": copyDrifted})
	kc.ClearActions()
	assertStatuses(t, observe(o), map[string]copyStatus{"first": copyDrifted, "second": copyDrifted})
	if got := secretRequests(t, kc.Actions()); len(got) != 0 {
		t.Fatalf("payload GETs for unchanged versions after rotation = %v", got)
	}
}

func TestCopyObserverRejectsStatusesWhenSourceDisappears(t *testing.T) {
	for name, was := range map[string]copyStatus{
		"current": copyCurrent,
		"foreign": copyForeign,
		"missing": copyMissing,
		"pending": copyNamespacePending,
	} {
		t.Run(name, func(t *testing.T) {
			src := source("src", "cert", "13", "", corev1.SecretTypeTLS, "fake")
			o, kc, mc := observerFixture(t, name, []*corev1.Namespace{ns("current"), ns("foreign"), ns("missing")},
				src, autoCopy("current", "cert", testSource, "13", corev1.SecretTypeTLS, "fake"),
				foreign("foreign", "cert", corev1.SecretTypeOpaque))
			assertStatuses(t, observe(o), map[string]copyStatus{name: was})
			kc.ClearActions()
			kc.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
				if err := mc.Tracker().Delete(secretResource, src.Namespace, src.Name); err != nil {
					t.Fatal(err)
				}
				return false, nil, nil
			})
			assertStatuses(t, observe(o), map[string]copyStatus{name: copySourceMissing})
			if got := secretRequests(t, kc.Actions()); len(got) != 0 {
				t.Fatalf("unexpected payload GETs = %v", got)
			}
		})
	}
}

func TestCopyObserverReuseAfterTemporaryOutageAndRotation(t *testing.T) {
	src := source("src", "cert", "13", "", corev1.SecretTypeTLS, "fake")
	dst := autoCopy("target", "cert", testSource, "13", corev1.SecretTypeTLS, "fake")
	dst.ResourceVersion = "21"
	o, kc, mc := observerFixture(t, "target", []*corev1.Namespace{ns("target")}, src, dst)
	var outage bool
	mc.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if outage && a.GetNamespace() == "src" {
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})
	assertStatuses(t, observe(o), map[string]copyStatus{"target": copyCurrent})
	kc.ClearActions()
	outage = true
	assertStatuses(t, observe(o), map[string]copyStatus{"target": copyUnavailable})
	outage = false
	assertStatuses(t, observe(o), map[string]copyStatus{"target": copyCurrent})
	if got := secretRequests(t, kc.Actions()); len(got) != 0 {
		t.Fatalf("payload GETs after outage with unchanged versions = %v", got)
	}

	src.ResourceVersion = "14"
	src.Data["tls.crt"] = []byte("rotated")
	if err := mc.Tracker().Update(secretResource, meta(src), src.Namespace); err != nil {
		t.Fatal(err)
	}
	if err := kc.Tracker().Update(secretResource, src, src.Namespace); err != nil {
		t.Fatal(err)
	}
	assertStatuses(t, observe(o), map[string]copyStatus{"target": copyDrifted})
	if got := secretRequests(t, kc.Actions()); !slices.Equal(got, []string{testSource, "target/cert"}) {
		t.Fatalf("payload GETs after rotation = %v", got)
	}
}

func TestCopyObserverEventMapping(t *testing.T) {
	o, _, _ := observerFixture(t, "target", nil)
	o.SecretChanged(foreign("target", "other", corev1.SecretTypeOpaque))
	o.SecretChanged(foreign("outside", "cert", corev1.SecretTypeOpaque))
	o.NamespaceChanged("outside")
	if o.queue.Len() != 0 {
		t.Fatal("unrelated events enqueued a source")
	}
	o.SecretChanged(foreign("target", "cert", corev1.SecretTypeOpaque))
	o.SecretChanged(foreign("src", "cert", corev1.SecretTypeOpaque))
	o.NamespaceChanged("target")
	if o.queue.Len() != 1 {
		t.Fatal("expected source and target events to coalesce")
	}
	key, _ := o.queue.Get()
	o.queue.Done(key)
	if key != testSource {
		t.Fatalf("enqueued %s, want %s", key, testSource)
	}
}

func scrapeCopyReadings(t *testing.T, reg *prometheus.Registry) map[copyPair]copyReading {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	readings := map[copyPair]copyReading{}
	statusCount, timestampCount := 0, 0
	for _, family := range families {
		switch family.GetName() {
		case "secret_reflector_copy_status", "secret_reflector_copy_last_check_timestamp_seconds":
		default:
			continue
		}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if len(labels) != 3 || labels["source_namespace"] == "" || labels["secret"] == "" || labels["target_namespace"] == "" {
				t.Fatalf("unexpected copy metric labels %v", labels)
			}
			pair := copyPair{labels["source_namespace"], labels["secret"], labels["target_namespace"]}
			reading := readings[pair]
			value := metric.GetGauge().GetValue()
			if family.GetName() == "secret_reflector_copy_status" {
				statusCount++
				reading.status = copyStatus(value)
			} else {
				timestampCount++
				reading.checkedAt = int64(value)
			}
			readings[pair] = reading
		}
	}
	if statusCount != len(readings) || timestampCount != len(readings) {
		t.Fatalf("inconsistent status/timestamp counts %d/%d for %d pairs", statusCount, timestampCount, len(readings))
	}
	return readings
}

func TestCopyCollectorLifecycleAndCoherentScrape(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics := NewMetrics(reg, nil)
	old := copyPair{"src", "cert", "old-target"}
	current := copyPair{"src", "cert", "target"}
	if got := scrapeCopyReadings(t, reg); len(got) != 0 {
		t.Fatalf("inactive observer emitted %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := metrics.copy.start(ctx, map[string][]copyPair{testSource: {old, current}})
	if got := scrapeCopyReadings(t, reg); len(got) != 2 || got[old] != (copyReading{}) || got[current] != (copyReading{}) {
		t.Fatalf("initial readings = %v", got)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			metrics.copy.publish(first, current, copyReading{copyCurrent, 20})
			metrics.copy.publish(first, current, copyReading{copyUnavailable, 21})
		}
	}()
	for range 50 {
		got := scrapeCopyReadings(t, reg)[current]
		if got != (copyReading{}) && got != (copyReading{copyCurrent, 20}) && got != (copyReading{copyUnavailable, 21}) {
			t.Fatalf("incoherent status/timestamp: %+v", got)
		}
	}
	<-done
	cancel()
	if got := scrapeCopyReadings(t, reg); len(got) != 0 {
		t.Fatalf("canceled observer emitted %v", got)
	}
	second := metrics.copy.start(context.Background(), map[string][]copyPair{testSource: {current}})
	metrics.copy.stop(first)
	metrics.copy.publish(first, current, copyReading{copyCurrent, 22})
	if got := scrapeCopyReadings(t, reg); len(got) != 1 || got[current] != (copyReading{}) {
		t.Fatalf("new generation did not prune old readings: %v", got)
	}
	metrics.copy.stop(second)
}

func TestCopyObserverPublishesFailedAttemptTimestamp(t *testing.T) {
	o, _, mc := observerFixture(t, "target", nil)
	mc.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	ctx, cancel := context.WithCancel(t.Context())
	reg := prometheus.NewRegistry()
	metrics := NewMetrics(reg, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.Run(ctx, metrics)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	pair := copyPair{"src", "cert", "target"}
	timeout := time.After(5 * time.Second)
	for {
		if got := scrapeCopyReadings(t, reg)[pair]; got.checkedAt > 0 {
			if got.status != copyUnavailable {
				t.Fatalf("failed attempt reading = %+v", got)
			}
			break
		}
		select {
		case <-timeout:
			t.Fatal("failed attempt did not publish a timestamp")
		case <-time.After(5 * time.Millisecond):
		}
	}
}
