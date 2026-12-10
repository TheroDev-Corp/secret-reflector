package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/TheroDev-Corp/secret-reflector/internal/reflector"
)

type testElectionContextKey struct{}

type stalledReleaseLock struct {
	resourcelock.Interface
	failRenewal atomic.Bool
	releasing   chan struct{}
	released    chan struct{}
	finishGet   chan struct{}
	finishWrite chan struct{}
}

func (l *stalledReleaseLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	if ctx.Value(testElectionContextKey{}) == nil {
		close(l.releasing)
		<-l.finishGet
	}
	return l.Interface.Get(ctx)
}

func (l *stalledReleaseLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if record.HolderIdentity == "" {
		err := l.Interface.Update(ctx, record)
		close(l.released)
		<-l.finishWrite
		return err
	}
	if l.failRenewal.Load() {
		return errors.New("injected Lease renewal failure")
	}
	return l.Interface.Update(ctx, record)
}

func TestCopyMetricsStopBeforeInvoluntaryLeaseRelease(t *testing.T) {
	for _, lateStart := range []bool{false, true} {
		name := "active observer"
		if lateStart {
			name = "delayed leader callback"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), testElectionContextKey{}, true))
			defer cancel()
			kc := fake.NewClientset()
			lock := &stalledReleaseLock{
				Interface: &resourcelock.LeaseLock{
					LeaseMeta:  metav1.ObjectMeta{Name: "reflector", Namespace: "test"},
					Client:     kc.CoordinationV1(),
					LockConfig: resourcelock.ResourceLockConfig{Identity: "old-leader"},
				},
				releasing: make(chan struct{}), released: make(chan struct{}),
				finishGet: make(chan struct{}), finishWrite: make(chan struct{}),
			}
			finishGet := sync.OnceFunc(func() { close(lock.finishGet) })
			finishWrite := sync.OnceFunc(func() { close(lock.finishWrite) })
			defer finishGet()
			defer finishWrite()
			allow, err := reflector.ParseAllowlist([]byte("sources: [{source: src/cert, targets: [target]}]"))
			if err != nil {
				t.Fatal(err)
			}
			reg := prometheus.NewRegistry()
			metrics := reflector.NewMetrics(reg, nil)
			observer := reflector.NewCopyObserver(kc, metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme()), allow)
			leaderStarted := make(chan context.Context, 1)
			beginObserving := make(chan struct{})
			startObserver := sync.OnceFunc(func() { close(beginObserving) })
			defer startObserver()
			observerDone := make(chan struct{})
			electionDone := make(chan struct{})
			go func() {
				defer close(electionDone)
				runLeaderElection(ctx, leaderelection.LeaderElectionConfig{
					Lock: lock, Name: "reflector", ReleaseOnCancel: true,
					LeaseDuration: time.Second, RenewDeadline: 200 * time.Millisecond, RetryPeriod: 10 * time.Millisecond,
					Callbacks: leaderelection.LeaderCallbacks{OnStoppedLeading: func() {}},
				}, func(leaderCtx, observerCtx context.Context) {
					leaderStarted <- leaderCtx
					<-beginObserving
					observer.Run(observerCtx, metrics)
					close(observerDone)
				})
			}()
			var leaderCtx context.Context
			select {
			case leaderCtx = <-leaderStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("leader callback did not start")
			}
			if !lateStart {
				startObserver()
				want := []string{"secret_reflector_copy_last_check_timestamp_seconds", "secret_reflector_copy_status"}
				timeout := time.After(5 * time.Second)
				for !slices.Equal(copyMetricFamilies(t, reg), want) {
					select {
					case <-timeout:
						t.Fatal("active leader did not expose both copy gauges")
					case <-time.After(time.Millisecond):
					}
				}
			}

			lock.failRenewal.Store(true)
			awaitSignal(t, lock.releasing, "release GET")
			if ctx.Err() != nil || leaderCtx.Err() != nil {
				t.Fatal("expected involuntary loss with parent and leader callback contexts still active")
			}
			if lateStart {
				startObserver()
				awaitSignal(t, observerDone, "observer started after renewal loss to return")
			}
			if got := copyMetricFamilies(t, reg); len(got) != 0 {
				t.Fatalf("former leader emitted %v while release GET was stalled", got)
			}

			finishGet()
			awaitSignal(t, lock.released, "committed release update")
			lease, err := kc.CoordinationV1().Leases("test").Get(ctx, "reflector", metav1.GetOptions{})
			if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "" {
				t.Fatalf("Lease was not released: %v", err)
			}
			if got := copyMetricFamilies(t, reg); len(got) != 0 {
				t.Fatalf("former leader emitted %v after release committed", got)
			}
			finishWrite()
			awaitSignal(t, electionDone, "election to return")
			awaitSignal(t, observerDone, "observer to return")
		})
	}
}

func copyMetricFamilies(t *testing.T, reg *prometheus.Registry) []string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "secret_reflector_copy_") {
			names = append(names, family.GetName())
		}
	}
	return names
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}
