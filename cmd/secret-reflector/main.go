// secret-reflector: drop-in replacement for emberstack/kubernetes-reflector (automatic
// reflection of Secrets). See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"

	"github.com/TheroDev-Corp/secret-reflector/internal/reflector"
)

var version = "dev"

func main() {
	kubeconfig := flag.String("kubeconfig", os.Getenv("KUBECONFIG"), "kubeconfig path; empty means in-cluster")
	addr := flag.String("listen", ":8080", "address for /metrics, /healthz and /readyz")
	resync := flag.Duration("resync", 30*time.Minute, "period of a full re-check of all sources")
	workers := flag.Int("workers", 2, "parallel reconcilers")
	qps := flag.Float64("kube-api-qps", 5, "client-side QPS limit to the API server")
	burst := flag.Int("kube-api-burst", 10, "client-side burst limit to the API server")
	leaderElect := flag.Bool("leader-elect", true, "use a Lease so only one replica writes copies")
	leaseNS := flag.String("leader-election-namespace", envOr("POD_NAMESPACE", "kube-system"), "namespace of the Lease")
	leaseName := flag.String("leader-election-id", "secret-reflector", "name of the Lease")
	logJSON := flag.Bool("log-json", true, "JSON logs")
	allowPath := flag.String("allowlist", "", "YAML file that limits the controller to listed sources and target namespaces (see README)")
	flag.Parse()

	var h slog.Handler = slog.NewTextHandler(os.Stderr, nil)
	if *logJSON {
		h = slog.NewJSONHandler(os.Stderr, nil)
	}
	log := slog.New(h)
	slog.SetDefault(log)

	var allow *reflector.Allowlist
	if *allowPath != "" {
		a, err := reflector.LoadAllowlist(*allowPath)
		if err != nil {
			log.Error("allowlist", "err", err)
			os.Exit(1)
		}
		allow = a
		log.Info("allowlist mode", "sources", a.Keys())
	}

	cfg, err := restConfig(*kubeconfig)
	if err != nil {
		log.Error("kubernetes config", "err", err)
		os.Exit(1)
	}
	cfg.QPS, cfg.Burst = float32(*qps), *burst
	cfg.UserAgent = "secret-reflector/" + version
	kc := kubernetes.NewForConfigOrDie(cfg)
	mc := metadata.NewForConfigOrDie(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "sources"})
	metrics := reflector.NewMetrics(reg, queue.Len)

	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kc.CoreV1().Events("")})
	defer broadcaster.Shutdown()
	recorder := broadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "secret-reflector"})

	var ready atomic.Bool
	go serve(ctx, log, *addr, reg, &ready)

	run := func(ctx, observationCtx context.Context) {
		var observer *reflector.CopyObserver
		if allow != nil {
			observerConfig := rest.CopyConfig(cfg)
			observerConfig.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(1, 2)
			observerConfig.Timeout = 10 * time.Second
			observer = reflector.NewCopyObserver(kubernetes.NewForConfigOrDie(observerConfig),
				metadata.NewForConfigOrDie(observerConfig), allow)
			go observer.Run(observationCtx, metrics)
		}

		secretInf := metadatainformer.NewFilteredMetadataInformer(mc, schema.GroupVersionResource{Version: "v1", Resource: "secrets"},
			metav1.NamespaceAll, 0, cache.Indexers{}, nil).Informer()
		nsFactory := informers.NewSharedInformerFactory(kc, 0)
		nsInf := nsFactory.Core().V1().Namespaces().Informer()
		r := &reflector.Reconciler{Client: kc, SecretMeta: secretInf.GetIndexer(), Namespaces: nsInf.GetIndexer(),
			Recorder: recorder, Metrics: metrics, Log: log, Allow: allow}

		enqueue := func(obj any) {
			if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = t.Obj
			}
			if m, ok := obj.(metav1.Object); ok {
				if observer != nil {
					observer.SecretChanged(m)
				}
				if k := r.SourceOfAllowed(m); k != "" {
					queue.Add(k)
				}
			}
		}
		enqueueAll := func(any) {
			for _, k := range r.SourceKeys() {
				queue.Add(k)
			}
		}
		if _, err := secretInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    enqueue,
			DeleteFunc: enqueue,
			// both sides: a source that loses its annotations must still get its copies removed
			UpdateFunc: func(o, n any) { enqueue(o); enqueue(n) },
		}); err != nil {
			log.Error("secret handler", "err", err)
			os.Exit(1)
		}
		namespaceChanged := func(obj any) {
			if observer == nil {
				return
			}
			if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = t.Obj
			}
			if ns, ok := obj.(metav1.Object); ok {
				observer.NamespaceChanged(ns.GetName())
			}
		}
		namespaceAddedOrDeleted := func(obj any) {
			enqueueAll(obj)
			namespaceChanged(obj)
		}
		if _, err := nsInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    namespaceAddedOrDeleted,
			DeleteFunc: namespaceAddedOrDeleted,
			UpdateFunc: func(_, n any) { namespaceChanged(n) },
		}); err != nil {
			log.Error("namespace handler", "err", err)
			os.Exit(1)
		}

		go secretInf.Run(ctx.Done())
		nsFactory.Start(ctx.Done())
		if !cache.WaitForCacheSync(ctx.Done(), secretInf.HasSynced, nsInf.HasSynced) {
			return
		}
		log.Info("caches synced", "secrets", len(secretInf.GetIndexer().ListKeys()), "namespaces", len(nsInf.GetIndexer().ListKeys()))
		enqueueAll(nil)
		ready.Store(true)

		go func() {
			t := time.NewTicker(*resync)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					enqueueAll(nil)
				}
			}
		}()
		for i := 0; i < *workers; i++ {
			go func() {
				for {
					key, quit := queue.Get()
					if quit {
						return
					}
					if err := r.Reconcile(ctx, key); err != nil {
						queue.AddRateLimited(key)
					} else {
						queue.Forget(key)
					}
					queue.Done(key)
				}
			}()
		}
		<-ctx.Done()
		queue.ShutDown()
	}

	if !*leaderElect {
		run(ctx, ctx)
		return
	}
	id, _ := os.Hostname()
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: *leaseName, Namespace: *leaseNS},
		Client:     kc.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: id, EventRecorder: recorder},
	}
	ready.Store(true) // a standby replica is healthy; only the leader writes
	runLeaderElection(ctx, leaderelection.LeaderElectionConfig{
		Lock: lock, ReleaseOnCancel: true, Name: *leaseName,
		LeaseDuration: 30 * time.Second, RenewDeadline: 20 * time.Second, RetryPeriod: 5 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStoppedLeading: func() {
				log.Info("lost leadership, exiting", "id", id)
				os.Exit(0) // restart clean: informers and queue are not reusable
			},
		},
	}, func(ctx, observationCtx context.Context) {
		log.Info("leading", "id", id)
		run(ctx, observationCtx)
	})
}

type leaseElectionRequestKey struct{}

type observedLeaseLock struct {
	resourcelock.Interface
	stopObserving context.CancelFunc
}

func (l *observedLeaseLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	// client-go v0.36.0 starts release with a detached Get before canceling
	// OnStartedLeading's context. Stop publishing before that Get can block.
	if ctx.Value(leaseElectionRequestKey{}) == nil {
		l.stopObserving()
	}
	return l.Interface.Get(ctx)
}

func runLeaderElection(ctx context.Context, config leaderelection.LeaderElectionConfig, run func(context.Context, context.Context)) {
	observationCtx, stopObserving := context.WithCancel(ctx)
	defer stopObserving()
	config.Lock = &observedLeaseLock{config.Lock, stopObserving}
	config.Callbacks.OnStartedLeading = func(leaderCtx context.Context) { run(leaderCtx, observationCtx) }
	// The acquire and renew requests inherit this marker. Release uses a
	// background context so it can complete after the parent is canceled.
	leaderelection.RunOrDie(context.WithValue(ctx, leaseElectionRequestKey{}, true), config)
}

func serve(ctx context.Context, log *slog.Logger, addr string, reg *prometheus.Registry, ready *atomic.Bool) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "caches not synced", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Shutdown(context.Background()) }()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("http server", "err", err)
	}
}

func restConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
