package reflector

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
)

// Reconciler keeps the automatic copies of one source Secret in line with it.
//
// SecretMeta holds Secrets as metadata only (PartialObjectMetadata) and Namespaces holds
// Namespaces; both are informer indexers in production and plain indexers in tests.
// The payload of a Secret is read with a GET only for a source and for a copy that must be written.
type Reconciler struct {
	Client     kubernetes.Interface
	SecretMeta cache.Indexer
	Namespaces cache.Indexer
	Recorder   record.EventRecorder // may be nil
	Metrics    *Metrics
	Log        *slog.Logger
	// Allow, when set, limits the controller to the listed sources and target namespaces.
	Allow *Allowlist
}

// FieldManager is recorded in managedFields of every write, so other writers can be detected.
const FieldManager = "secret-reflector"

func (r *Reconciler) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func (r *Reconciler) event(obj *corev1.Secret, typ, reason, msg string) {
	if r.Recorder != nil && obj != nil {
		r.Recorder.Event(obj, typ, reason, msg)
	}
}

// Targets returns the namespaces where an automatic copy of the source must exist.
func (r *Reconciler) Targets(src metav1.Object) map[string]bool {
	out := map[string]bool{}
	if r.Allow != nil {
		for _, n := range r.Allow.Targets(src.GetNamespace() + "/" + src.GetName()) {
			if o, ok, _ := r.Namespaces.GetByKey(n); ok {
				if nsObj, ok := o.(*corev1.Namespace); ok && nsObj.DeletionTimestamp == nil {
					out[n] = true
				}
			}
		}
		return out
	}
	if !IsSource(src) {
		return out
	}
	for _, o := range r.Namespaces.List() {
		ns, ok := o.(*corev1.Namespace)
		if !ok || ns.DeletionTimestamp != nil {
			continue
		}
		if Wants(src.GetAnnotations(), src.GetNamespace(), ns.Name) {
			out[ns.Name] = true
		}
	}
	return out
}

// existingCopies returns the automatic copies of key known to the metadata cache, by namespace.
func (r *Reconciler) existingCopies(key, name string) map[string]metav1.Object {
	out := map[string]metav1.Object{}
	for _, o := range r.SecretMeta.List() {
		m, ok := o.(metav1.Object)
		if ok && m.GetName() == name && IsAutoCopyOf(m, key) && r.Allow.TargetAllowed(key, m.GetNamespace()) {
			out[m.GetNamespace()] = m
		}
	}
	return out
}

// Reconcile brings the copies of the source "<ns>/<name>" in line. An error means at least one
// target failed; the others are still written, and the caller retries the source with backoff.
func (r *Reconciler) Reconcile(ctx context.Context, key string) error {
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil // malformed key: nothing to retry
	}
	if !r.Allow.Has(key) {
		return nil // not in the allowlist: not ours
	}
	want := map[string]bool{}
	var src *corev1.Secret
	if obj, exists, _ := r.SecretMeta.GetByKey(key); exists {
		if m, ok := obj.(metav1.Object); ok && (r.Allow != nil || IsSource(m)) {
			src, err = r.Client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
			switch {
			case apierrors.IsNotFound(err):
				src = nil
			case err != nil:
				r.Metrics.Errors.WithLabelValues("get").Inc()
				return fmt.Errorf("get source %s: %w", key, err)
			default:
				if r.Allow != nil || IsSource(src) { // trust the fresh object over the cache
					want = r.Targets(src)
				}
			}
		}
	}

	have := r.existingCopies(key, name)
	var firstErr error
	for t := range want {
		if err := r.ensureCopy(ctx, src, t, have[t]); err != nil {
			r.log().Error("copy failed", "source", key, "target", t, "err", err)
			r.event(src, corev1.EventTypeWarning, "CopyFailed", fmt.Sprintf("copy to %s failed: %v", t, err))
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	for t, m := range have {
		if want[t] {
			continue
		}
		uid := m.GetUID()
		err := r.Client.CoreV1().Secrets(t).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		switch {
		case err == nil:
			r.Metrics.Writes.WithLabelValues("delete").Inc()
			r.log().Info("copy removed", "source", key, "target", t)
		case apierrors.IsNotFound(err) || apierrors.IsConflict(err):
			// already gone, or replaced by another object: not ours to delete
		default:
			r.Metrics.Errors.WithLabelValues("delete").Inc()
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr == nil {
		r.Metrics.LastSync.Set(float64(time.Now().Unix()))
	}
	return firstErr
}

func copyMeta(src *corev1.Secret, target string) metav1.ObjectMeta {
	labels := make(map[string]string, len(src.Labels))
	for k, v := range src.Labels {
		labels[k] = v
	}
	return metav1.ObjectMeta{Name: src.Name, Namespace: target, Labels: labels,
		Annotations: map[string]string{
			AnnReflects: src.Namespace + "/" + src.Name,
			AnnAuto:     "True",
			AnnVersion:  src.ResourceVersion,
		}}
}

func (r *Reconciler) ensureCopy(ctx context.Context, src *corev1.Secret, target string, cached metav1.Object) error {
	key := src.Namespace + "/" + src.Name
	if cached != nil && cached.GetAnnotations()[AnnVersion] == src.ResourceVersion {
		return nil // up to date: no API call
	}
	desired := &corev1.Secret{ObjectMeta: copyMeta(src, target), Type: src.Type, Data: src.Data}
	secrets := r.Client.CoreV1().Secrets(target)

	cur, err := secrets.Get(ctx, src.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err = secrets.Create(ctx, desired, metav1.CreateOptions{FieldManager: FieldManager}); err != nil {
			r.Metrics.Errors.WithLabelValues("create").Inc()
			return err
		}
		r.Metrics.Writes.WithLabelValues("create").Inc()
		r.log().Info("copy created", "source", key, "target", target)
		return nil
	}
	if err != nil {
		r.Metrics.Errors.WithLabelValues("get").Inc()
		return err
	}
	if cur.Annotations[AnnReflects] != key {
		// A Secret with the same name that is not a copy of this source: never overwrite it.
		r.Metrics.ForeignSkips.Inc()
		r.log().Warn("target exists and is not a copy of this source; left untouched", "source", key, "target", target, "type", cur.Type)
		r.event(src, corev1.EventTypeWarning, "ForeignTarget", fmt.Sprintf("%s/%s exists and is not a copy; left untouched", target, src.Name))
		return nil
	}
	if w := otherWriter(cur); w != "" {
		r.Metrics.ConflictingWriter.Inc()
		r.log().Warn("copy was changed by another writer after us; only one controller may own copies", "source", key, "target", target, "writer", w)
		r.event(src, corev1.EventTypeWarning, "ConflictingWriter", fmt.Sprintf("%s/%s was changed by %q after secret-reflector", target, src.Name, w))
	}
	if cur.Type != src.Type { // type is immutable: recreate our own copy
		uid := cur.UID
		if err := secrets.Delete(ctx, src.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			r.Metrics.Errors.WithLabelValues("recreate").Inc()
			return err
		}
		if _, err := secrets.Create(ctx, desired, metav1.CreateOptions{FieldManager: FieldManager}); err != nil {
			r.Metrics.Errors.WithLabelValues("recreate").Inc()
			return err
		}
		r.Metrics.Writes.WithLabelValues("recreate").Inc()
		r.log().Info("copy recreated (type changed)", "source", key, "target", target)
		return nil
	}
	if cur.Annotations[AnnVersion] == src.ResourceVersion {
		return nil // cache was stale, the copy is already current
	}
	cur.Data, cur.Labels = desired.Data, desired.Labels
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	for k, v := range desired.Annotations {
		cur.Annotations[k] = v
	}
	if _, err := secrets.Update(ctx, cur, metav1.UpdateOptions{FieldManager: FieldManager}); err != nil {
		r.Metrics.Errors.WithLabelValues("update").Inc()
		return err
	}
	r.Metrics.Writes.WithLabelValues("update").Inc()
	r.log().Info("copy updated", "source", key, "target", target, "version", src.ResourceVersion)
	return nil
}

// SourceKeys returns the keys of all sources in the metadata cache and updates the gauges.
func (r *Reconciler) SourceKeys() []string {
	if r.Allow != nil {
		keys := r.Allow.Keys()
		copies := 0
		for _, o := range r.SecretMeta.List() {
			if m, ok := o.(metav1.Object); ok && r.Allow.Has(m.GetAnnotations()[AnnReflects]) && r.Allow.TargetAllowed(m.GetAnnotations()[AnnReflects], m.GetNamespace()) && truthy(m.GetAnnotations()[AnnAuto]) {
				copies++
			}
		}
		r.Metrics.Sources.Set(float64(len(keys)))
		r.Metrics.Copies.Set(float64(copies))
		return keys
	}
	var keys []string
	copies := 0
	for _, o := range r.SecretMeta.List() {
		m, ok := o.(metav1.Object)
		if !ok {
			continue
		}
		if IsSource(m) {
			keys = append(keys, m.GetNamespace()+"/"+m.GetName())
		} else if m.GetAnnotations()[AnnReflects] != "" && truthy(m.GetAnnotations()[AnnAuto]) {
			copies++
		}
	}
	r.Metrics.Sources.Set(float64(len(keys)))
	r.Metrics.Copies.Set(float64(copies))
	return keys
}

// SourceOf returns the key of the source a Secret event concerns: the Secret itself when it is a
// source, the source it reflects when it is a copy, or "" when it is unrelated.
func SourceOf(m metav1.Object) string {
	if IsSource(m) {
		return m.GetNamespace() + "/" + m.GetName()
	}
	if r := m.GetAnnotations()[AnnReflects]; r != "" {
		return r
	}
	return ""
}

// otherWriter returns the field manager that last changed the copy after secret-reflector did,
// or "" when secret-reflector has never written it or wrote it last.
func otherWriter(s *corev1.Secret) string {
	var ours time.Time
	for _, f := range s.ManagedFields {
		if f.Manager == FieldManager && f.Time != nil && f.Time.After(ours) {
			ours = f.Time.Time
		}
	}
	if ours.IsZero() {
		return ""
	}
	for _, f := range s.ManagedFields {
		if f.Manager != FieldManager && f.Time != nil && f.Time.After(ours) {
			return f.Manager
		}
	}
	return ""
}

// SourceOfAllowed is SourceOf limited to the allowlist (all sources when it is nil).
func (r *Reconciler) SourceOfAllowed(m metav1.Object) string {
	if r.Allow == nil {
		return SourceOf(m)
	}
	k := m.GetNamespace() + "/" + m.GetName()
	if r.Allow.Has(k) {
		return k
	}
	if src := m.GetAnnotations()[AnnReflects]; r.Allow.Has(src) && r.Allow.TargetAllowed(src, m.GetNamespace()) {
		return src
	}
	return ""
}
