package reflector

import (
	"context"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics of the controller. Registered by NewMetrics on the given registerer.
type Metrics struct {
	copy              *copyCollector
	Writes            *prometheus.CounterVec // op=create|update|recreate|delete
	ForeignSkips      prometheus.Counter
	ConflictingWriter prometheus.Counter
	Errors            *prometheus.CounterVec // op=get|create|update|recreate|delete
	Sources           prometheus.Gauge
	Copies            prometheus.Gauge
	QueueDepth        prometheus.GaugeFunc
	LastSync          prometheus.Gauge
}

func NewMetrics(reg prometheus.Registerer, queueLen func() int) *Metrics {
	m := &Metrics{
		copy: newCopyCollector(),
		Writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "secret_reflector_writes_total", Help: "Writes of copies to the API, by operation."}, []string{"op"}),
		ForeignSkips: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "secret_reflector_foreign_skips_total", Help: "Targets left untouched because a Secret with the same name is not a copy of the source."}),
		ConflictingWriter: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "secret_reflector_conflicting_writer_total", Help: "Own copies changed by another field manager after secret-reflector wrote them."}),
		Errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "secret_reflector_errors_total", Help: "Failed API operations on copies, by operation."}, []string{"op"}),
		Sources: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "secret_reflector_sources", Help: "Source Secrets with automatic reflection enabled."}),
		Copies: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "secret_reflector_copies", Help: "Automatic copies known to the controller."}),
		QueueDepth: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "secret_reflector_queue_depth", Help: "Sources waiting to be reconciled."}, func() float64 {
			if queueLen == nil {
				return 0
			}
			return float64(queueLen())
		}),
		LastSync: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "secret_reflector_last_success_timestamp_seconds", Help: "Unix time of the last source reconciled without errors."}),
	}
	if reg != nil {
		reg.MustRegister(m.Writes, m.ForeignSkips, m.ConflictingWriter, m.Errors, m.Sources, m.Copies, m.QueueDepth, m.LastSync, m.copy)
	}
	return m
}

type copyReading struct {
	status    copyStatus
	checkedAt int64
}

type copyObservations struct {
	ctx      context.Context
	readings map[copyPair]copyReading
}

// copyCollector emits both gauges from the same observation on each scrape.
type copyCollector struct {
	mu        sync.Mutex
	active    *copyObservations
	status    *prometheus.Desc
	checkedAt *prometheus.Desc
}

func newCopyCollector() *copyCollector {
	labels := []string{"source_namespace", "secret", "target_namespace"}
	return &copyCollector{
		status: prometheus.NewDesc("secret_reflector_copy_status",
			"Copy status: 0 unavailable, 1 current, 2 drifted, 3 missing copy, 4 pending namespace, 5 foreign Secret, 6 missing source.", labels, nil),
		checkedAt: prometheus.NewDesc("secret_reflector_copy_last_check_timestamp_seconds",
			"Unix time of the last completed copy check, or zero before the first check.", labels, nil),
	}
}

func (c *copyCollector) start(ctx context.Context, pairs map[string][]copyPair) *copyObservations {
	view := &copyObservations{ctx: ctx, readings: map[copyPair]copyReading{}}
	for _, source := range pairs {
		for _, pair := range source {
			view.readings[pair] = copyReading{}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() == nil {
		c.active = view
	}
	return view
}

func (c *copyCollector) stop(view *copyObservations) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == view {
		c.active = nil
	}
}

func (c *copyCollector) publish(view *copyObservations, pair copyPair, reading copyReading) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == view && view.ctx.Err() == nil {
		view.readings[pair] = reading
	}
}

func (c *copyCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.status
	ch <- c.checkedAt
}

func (c *copyCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || c.active.ctx.Err() != nil {
		return
	}
	for pair, reading := range c.active.readings {
		ch <- prometheus.MustNewConstMetric(c.status, prometheus.GaugeValue, float64(reading.status), pair.sourceNamespace, pair.secret, pair.targetNamespace)
		ch <- prometheus.MustNewConstMetric(c.checkedAt, prometheus.GaugeValue, float64(reading.checkedAt), pair.sourceNamespace, pair.secret, pair.targetNamespace)
	}
}
