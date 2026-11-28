// secret-reflector: drop-in replacement for emberstack/kubernetes-reflector (Secrets only).
//
// Reads the same annotations on sources and writes the same annotations on copies,
// so copies made by Emberstack are adopted as they are and Emberstack adopts ours on rollback.
//
// Source annotations (reflector.v1.k8s.emberstack.com/...):
//   reflection-allowed: "true"            reflection-allowed-namespaces: "a,b,re.*"
//   reflection-auto-enabled: "true"       reflection-auto-namespaces:    "a,b,re.*"
// Copy annotations:
//   reflects: "<ns>/<name>"   auto-reflects: "True"   reflected-version: "<source resourceVersion>"
//
// Memory/API: Secrets are watched as metadata only (PartialObjectMetadata), so the controller never
// holds the payload of unrelated Secrets (Helm releases, keys). A full GET is made only for a source
// when it changes, and for a copy only when it must be written.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"
)

const (
	pfx            = "reflector.v1.k8s.emberstack.com/"
	annAllowed     = pfx + "reflection-allowed"
	annAllowedNS   = pfx + "reflection-allowed-namespaces"
	annAutoEnabled = pfx + "reflection-auto-enabled"
	annAutoNS      = pfx + "reflection-auto-namespaces"
	annReflects    = pfx + "reflects"
	annAuto        = pfx + "auto-reflects"
	annVersion     = pfx + "reflected-version"
)

var (
	writes, skips, errorsTotal atomic.Int64
	secretsGVR                 = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

type ctrl struct {
	kc      kubernetes.Interface
	secrets cache.SharedIndexInformer // metadata only
	nsLst   cache.Indexer
	q       workqueue.TypedRateLimitingInterface[string] // keys: source "<ns>/<name>"
	mu      sync.Mutex
}

func truthy(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "true") }

// matchList implements Emberstack's list syntax: comma-separated exact names or regular expressions.
func matchList(list, ns string) bool {
	for _, p := range strings.Split(list, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == ns {
			return true
		}
		if re, err := regexp.Compile("^(?:" + p + ")$"); err == nil && re.MatchString(ns) {
			return true
		}
	}
	return false
}

func isSource(m metav1.Object) bool {
	a := m.GetAnnotations()
	return truthy(a[annAllowed]) && truthy(a[annAutoEnabled])
}

// desiredTargets: namespaces where an auto copy of the source must exist.
func (c *ctrl) desiredTargets(src metav1.Object) map[string]bool {
	a := src.GetAnnotations()
	out := map[string]bool{}
	if !isSource(src) {
		return out
	}
	allowed, auto := a[annAllowedNS], a[annAutoNS]
	for _, o := range c.nsLst.List() {
		ns := o.(*corev1.Namespace)
		if ns.Name == src.GetNamespace() || ns.DeletionTimestamp != nil {
			continue
		}
		if (allowed == "" || matchList(allowed, ns.Name)) && auto != "" && matchList(auto, ns.Name) {
			out[ns.Name] = true
		}
	}
	return out
}

func (c *ctrl) reconcile(ctx context.Context, key string) error {
	ns, name, _ := cache.SplitMetaNamespaceKey(key)
	obj, exists, err := c.secrets.GetIndexer().GetByKey(key)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	var src *corev1.Secret
	if exists && isSource(obj.(metav1.Object)) {
		want = c.desiredTargets(obj.(metav1.Object))
		if src, err = c.kc.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				want, src = map[string]bool{}, nil
			} else {
				return err
			}
		}
	}
	// existing auto copies of this source (from the metadata cache)
	have := map[string]metav1.Object{}
	for _, o := range c.secrets.GetIndexer().List() {
		m := o.(metav1.Object)
		if m.GetName() == name && m.GetAnnotations()[annReflects] == key && truthy(m.GetAnnotations()[annAuto]) {
			have[m.GetNamespace()] = m
		}
	}
	var firstErr error
	for t := range want {
		if err := c.ensureCopy(ctx, src, t, have[t]); err != nil {
			errorsTotal.Add(1)
			slog.Error("copy failed", "source", key, "target", t, "err", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	for t := range have {
		if !want[t] {
			if err := c.kc.CoreV1().Secrets(t).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				errorsTotal.Add(1)
				firstErr = err
			} else {
				slog.Info("copy removed", "source", key, "target", t)
			}
		}
	}
	return firstErr // one bad target does not stop the others; the source is retried with backoff
}

func (c *ctrl) ensureCopy(ctx context.Context, src *corev1.Secret, target string, haveMeta metav1.Object) error {
	key := src.Namespace + "/" + src.Name
	if haveMeta != nil && haveMeta.GetAnnotations()[annVersion] == src.ResourceVersion {
		return nil // up to date, no API call
	}
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: src.Name, Namespace: target, Labels: src.Labels,
			Annotations: map[string]string{annReflects: key, annAuto: "True", annVersion: src.ResourceVersion}},
		Type: src.Type, Data: src.Data,
	}
	cur, err := c.kc.CoreV1().Secrets(target).Get(ctx, src.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = c.kc.CoreV1().Secrets(target).Create(ctx, desired, metav1.CreateOptions{})
		if err == nil {
			writes.Add(1)
			slog.Info("copy created", "source", key, "target", target)
		}
		return err
	case err != nil:
		return err
	}
	if cur.Annotations[annReflects] != key {
		skips.Add(1) // foreign Secret with the same name: never overwrite (same as Emberstack)
		slog.Warn("target exists and is not a copy of this source; left untouched", "source", key, "target", target, "type", cur.Type)
		return nil
	}
	if cur.Type != src.Type { // type is immutable: recreate our own copy
		if err := c.kc.CoreV1().Secrets(target).Delete(ctx, src.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &cur.UID}}); err != nil {
			return err
		}
		_, err = c.kc.CoreV1().Secrets(target).Create(ctx, desired, metav1.CreateOptions{})
		if err == nil {
			writes.Add(1)
			slog.Info("copy recreated (type changed)", "source", key, "target", target)
		}
		return err
	}
	cur.Data, cur.Labels = src.Data, src.Labels
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	for k, v := range desired.Annotations {
		cur.Annotations[k] = v
	}
	_, err = c.kc.CoreV1().Secrets(target).Update(ctx, cur, metav1.UpdateOptions{})
	if err == nil {
		writes.Add(1)
		slog.Info("copy updated", "source", key, "target", target, "version", src.ResourceVersion)
	}
	return err
}

func (c *ctrl) enqueueSources() {
	for _, o := range c.secrets.GetIndexer().List() {
		if m := o.(metav1.Object); isSource(m) {
			c.q.Add(m.GetNamespace() + "/" + m.GetName())
		}
	}
}

func main() {
	kubeconfig := flag.String("kubeconfig", os.Getenv("KUBECONFIG"), "kubeconfig (empty: in-cluster)")
	resync := flag.Duration("resync", 30*time.Minute, "full re-check of all sources")
	addr := flag.String("metrics", ":8080", "metrics and health listen address")
	flag.Parse()

	var cfg *rest.Config
	var err error
	if *kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	cfg.QPS, cfg.Burst = 5, 10
	kc := kubernetes.NewForConfigOrDie(cfg)
	mc := metadata.NewForConfigOrDie(cfg)

	mf := metadatainformer.NewSharedInformerFactory(mc, 0)
	kf := informers.NewSharedInformerFactoryWithOptions(kc, 0)
	c := &ctrl{kc: kc, secrets: mf.ForResource(secretsGVR).Informer(), nsLst: kf.Core().V1().Namespaces().Informer().GetIndexer(),
		q: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())}

	onSecret := func(o any) {
		m, ok := o.(metav1.Object)
		if !ok {
			if t, ok2 := o.(cache.DeletedFinalStateUnknown); ok2 {
				m, _ = t.Obj.(metav1.Object)
			}
		}
		if m == nil {
			return
		}
		if isSource(m) {
			c.q.Add(m.GetNamespace() + "/" + m.GetName())
		} else if r := m.GetAnnotations()[annReflects]; r != "" {
			c.q.Add(r) // a copy changed or was deleted: re-check its source
		}
	}
	c.secrets.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: onSecret, DeleteFunc: onSecret,
		UpdateFunc: func(_, n any) { onSecret(n) }})
	kf.Core().V1().Namespaces().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { c.enqueueSources() }, DeleteFunc: func(any) { c.enqueueSources() }})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	mf.Start(ctx.Done())
	kf.Start(ctx.Done())
	cache.WaitForCacheSync(ctx.Done(), c.secrets.HasSynced, kf.Core().V1().Namespaces().Informer().HasSynced)
	slog.Info("caches synced", "secrets", len(c.secrets.GetIndexer().ListKeys()))
	c.enqueueSources()

	go func() {
		http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
		http.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "secret_reflector_writes_total %d\nsecret_reflector_foreign_skips_total %d\nsecret_reflector_errors_total %d\nsecret_reflector_queue_depth %d\n",
				writes.Load(), skips.Load(), errorsTotal.Load(), c.q.Len())
		})
		_ = http.ListenAndServe(*addr, nil)
	}()
	go func() {
		t := time.NewTicker(*resync)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.enqueueSources()
			}
		}
	}()
	go func() { <-ctx.Done(); c.q.ShutDown() }()
	for {
		key, quit := c.q.Get()
		if quit {
			return
		}
		if err := c.reconcile(ctx, key); err != nil {
			c.q.AddRateLimited(key)
		} else {
			c.q.Forget(key)
		}
		c.q.Done(key)
	}
}
