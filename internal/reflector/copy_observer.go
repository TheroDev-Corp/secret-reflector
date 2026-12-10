package reflector

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/util/workqueue"
)

type copyStatus int

const (
	copyUnavailable copyStatus = iota
	copyCurrent
	copyDrifted
	copyMissing
	copyNamespacePending
	copyForeign
	copySourceMissing
)

const copyObservationInterval = 2 * time.Minute

var secretResource = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

type copyPair struct {
	sourceNamespace string
	secret          string
	targetNamespace string
}

type objectVersion struct {
	uid types.UID
	rv  string
}

func versionOf(obj metav1.Object) objectVersion {
	return objectVersion{uid: obj.GetUID(), rv: obj.GetResourceVersion()}
}

type copyVersion struct {
	source, target   objectVersion
	reflectedVersion string
}

type verifiedCopy struct {
	version copyVersion
	status  copyStatus
}

// CopyObserver checks the startup allowlist through named, read-only API calls.
// It keeps version metadata and a comparison outcome per pair. Secret data is
// used within a single source check and never retained between checks.
type CopyObserver struct {
	client kubernetes.Interface
	meta   metadata.Interface

	pairs       map[string][]copyPair
	bySecret    map[string][]string
	byNamespace map[string][]string
	queue       workqueue.TypedInterface[string]
	verified    map[copyPair]verifiedCopy // owned by the single worker
}

func NewCopyObserver(client kubernetes.Interface, meta metadata.Interface, allow *Allowlist) *CopyObserver {
	o := &CopyObserver{
		client:      client,
		meta:        meta,
		pairs:       map[string][]copyPair{},
		bySecret:    map[string][]string{},
		byNamespace: map[string][]string{},
		queue:       workqueue.NewTyped[string](),
		verified:    map[copyPair]verifiedCopy{},
	}
	for _, key := range allow.Keys() {
		ns, name, _ := strings.Cut(key, "/")
		o.bySecret[key] = append(o.bySecret[key], key)
		for _, target := range allow.Targets(key) {
			o.pairs[key] = append(o.pairs[key], copyPair{ns, name, target})
			targetKey := target + "/" + name
			o.bySecret[targetKey] = append(o.bySecret[targetKey], key)
			o.byNamespace[target] = append(o.byNamespace[target], key)
		}
	}
	return o
}

// SecretChanged queues sources by expected object name, including when a
// target event has no ownership annotation or points to a different source.
func (o *CopyObserver) SecretChanged(obj metav1.Object) {
	for _, key := range o.bySecret[obj.GetNamespace()+"/"+obj.GetName()] {
		o.queue.Add(key)
	}
}

// NamespaceChanged queues sources with an expected copy in the namespace.
func (o *CopyObserver) NamespaceChanged(name string) {
	for _, key := range o.byNamespace[name] {
		o.queue.Add(key)
	}
}

func (o *CopyObserver) enqueueAll() {
	for key := range o.pairs {
		o.queue.Add(key)
	}
}

// Run observes copies for one leadership context. It is called once per observer.
func (o *CopyObserver) Run(ctx context.Context, metrics *Metrics) {
	observations := metrics.copy.start(ctx, o.pairs)
	defer metrics.copy.stop(observations)
	o.enqueueAll()
	go func() {
		ticker := time.NewTicker(copyObservationInterval)
		defer ticker.Stop()
		defer o.queue.ShutDown()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				o.enqueueAll()
			}
		}
	}()
	for ctx.Err() == nil {
		key, quit := o.queue.Get()
		if quit {
			return
		}
		o.checkSource(ctx, key, func(pair copyPair, status copyStatus) {
			metrics.copy.publish(observations, pair, copyReading{status, time.Now().Unix()})
		})
		o.queue.Done(key)
	}
}

func (o *CopyObserver) checkSource(ctx context.Context, key string, publish func(copyPair, copyStatus)) {
	ns, name, _ := strings.Cut(key, "/")
	sourceSecrets := o.meta.Resource(secretResource).Namespace(ns)
	var source *metav1.PartialObjectMetadata
	var loadSource func() *corev1.Secret
	for _, pair := range o.pairs[key] {
		if ctx.Err() != nil {
			return
		}
		if source == nil {
			meta, err := sourceSecrets.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				status := copyUnavailable
				if apierrors.IsNotFound(err) {
					status = copySourceMissing
				}
				publish(pair, status)
				continue
			}
			source, loadSource = meta, lazySourcePayload(ctx, o.client, meta)
		}

		candidate := o.checkTarget(ctx, key, pair, source, loadSource)
		// Bracket the target reads with live source metadata. An unchanged UID
		// and resourceVersion let later pairs reuse the transient source data.
		latest, err := sourceSecrets.Get(ctx, name, metav1.GetOptions{})
		switch {
		case err != nil:
			source, loadSource = nil, nil
			candidate.status = copyUnavailable
			if apierrors.IsNotFound(err) {
				candidate.status = copySourceMissing
			}
		case versionOf(latest) != versionOf(source):
			source, loadSource = latest, lazySourcePayload(ctx, o.client, latest)
			candidate.status = copyUnavailable
		}
		if candidate.status == copyCurrent || candidate.status == copyDrifted {
			o.verified[pair] = candidate
		}
		publish(pair, candidate.status)
	}
}

func lazySourcePayload(ctx context.Context, client kubernetes.Interface, meta *metav1.PartialObjectMetadata) func() *corev1.Secret {
	var source *corev1.Secret
	attempted := false
	return func() *corev1.Secret {
		if !attempted {
			attempted = true
			obj, err := client.CoreV1().Secrets(meta.Namespace).Get(ctx, meta.Name, metav1.GetOptions{})
			if err == nil && versionOf(obj) == versionOf(meta) {
				source = obj
			}
		}
		return source
	}
}

func (o *CopyObserver) checkTarget(ctx context.Context, key string, pair copyPair, source *metav1.PartialObjectMetadata, loadSource func() *corev1.Secret) verifiedCopy {
	ns, err := o.client.CoreV1().Namespaces().Get(ctx, pair.targetNamespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return verifiedCopy{status: copyNamespacePending}
	case err != nil:
		return verifiedCopy{status: copyUnavailable}
	case ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating:
		return verifiedCopy{status: copyNamespacePending}
	}

	target, err := o.meta.Resource(secretResource).Namespace(pair.targetNamespace).Get(ctx, pair.secret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return verifiedCopy{status: copyMissing}
	case err != nil:
		return verifiedCopy{status: copyUnavailable}
	case target.Annotations[AnnReflects] != key:
		return verifiedCopy{status: copyForeign}
	}

	version := copyVersion{versionOf(source), versionOf(target), target.Annotations[AnnVersion]}
	if cached, ok := o.verified[pair]; ok && cached.version == version {
		return cached
	}
	src := loadSource()
	if src == nil {
		return verifiedCopy{status: copyUnavailable}
	}
	dst, err := o.client.CoreV1().Secrets(pair.targetNamespace).Get(ctx, pair.secret, metav1.GetOptions{})
	if err != nil || versionOf(dst) != version.target ||
		dst.Annotations[AnnReflects] != key || dst.Annotations[AnnVersion] != version.reflectedVersion {
		return verifiedCopy{status: copyUnavailable}
	}

	status := copyDrifted
	if maps.EqualFunc(src.Data, dst.Data, bytes.Equal) {
		status = copyCurrent
	}
	return verifiedCopy{version, status}
}
