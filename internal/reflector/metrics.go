package reflector

import "github.com/prometheus/client_golang/prometheus"

// Metrics of the controller. Registered by NewMetrics on the given registerer.
type Metrics struct {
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
		reg.MustRegister(m.Writes, m.ForeignSkips, m.ConflictingWriter, m.Errors, m.Sources, m.Copies, m.QueueDepth, m.LastSync)
	}
	return m
}
