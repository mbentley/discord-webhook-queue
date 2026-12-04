package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Metrics holds all Prometheus metrics for the daemon.
type Metrics struct {
	QueueDepth       prometheus.GaugeFunc
	RejectedDepth    prometheus.GaugeFunc
	MessagesSent     prometheus.Counter
	MessagesFailed   prometheus.Counter
	MessagesRejected prometheus.Counter
	Retries          prometheus.Counter
	Healthy          prometheus.Gauge
}

// New registers and returns all Prometheus metrics.
// depthFn and rejectedFn are called on each scrape to report the current number
// of messages awaiting delivery and the number of stored rejected messages.
func New(depthFn, rejectedFn func() float64) *Metrics {
	m := &Metrics{
		QueueDepth: promauto.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "discord_queue_depth",
			Help: "Number of messages currently waiting in the queue.",
		}, depthFn),

		RejectedDepth: promauto.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "discord_queue_rejected",
			Help: "Number of messages Discord permanently rejected that are still stored.",
		}, rejectedFn),

		MessagesSent: promauto.NewCounter(prometheus.CounterOpts{
			Name: "discord_queue_messages_sent_total",
			Help: "Total number of messages successfully delivered to Discord.",
		}),

		MessagesFailed: promauto.NewCounter(prometheus.CounterOpts{
			Name: "discord_queue_messages_failed_total",
			Help: "Total number of failed delivery attempts (before retry).",
		}),

		MessagesRejected: promauto.NewCounter(prometheus.CounterOpts{
			Name: "discord_queue_messages_rejected_total",
			Help: "Total number of messages permanently rejected by Discord (4xx) and no longer retried.",
		}),

		Retries: promauto.NewCounter(prometheus.CounterOpts{
			Name: "discord_queue_retry_total",
			Help: "Total number of message retries (including rate-limit retries).",
		}),

		Healthy: promauto.NewGauge(prometheus.GaugeOpts{
			Name: "discord_queue_healthy",
			Help: "1 if the daemon is in healthy delivery state, 0 if in probing mode.",
		}),
	}

	m.Healthy.Set(1)
	return m
}
