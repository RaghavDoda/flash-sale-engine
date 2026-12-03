// Package metrics defines Prometheus collectors for the engine.
package metrics

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/redis/go-redis/v9"
)

type Metrics struct {
	Registry     *prometheus.Registry
	HTTPDuration *prometheus.HistogramVec
	Reservations *prometheus.CounterVec
	Checkouts    *prometheus.CounterVec
	RateLimited  *prometheus.CounterVec
	Available    *prometheus.GaugeVec
	Holds        *prometheus.GaugeVec
	Paying       *prometheus.GaugeVec
	Drift        *prometheus.GaugeVec
	SweptHolds   prometheus.Counter
	Recovered    *prometheus.CounterVec
}

func New(pool *pgxpool.Pool, rdb *redis.Client) *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		Registry: reg,
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP request latency by route.",
			Buckets: []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"route", "method", "status"}),
		Reservations: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "reservations_total", Help: "Reservation outcomes."}, []string{"outcome"}),
		Checkouts:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "checkout_total", Help: "Checkout outcomes."}, []string{"outcome"}),
		RateLimited:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ratelimited_total", Help: "Requests shed by rate limiters."}, []string{"scope"}),
		Available:    prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "inventory_available", Help: "Redis available stock."}, []string{"sku"}),
		Holds:        prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "inventory_active_holds", Help: "Active reservation holds."}, []string{"sku"}),
		Paying:       prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "inventory_paying", Help: "Holds with payment in flight."}, []string{"sku"}),
		Drift:        prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "inventory_drift", Help: "redis_available+holds+paying-pg_stock."}, []string{"sku"}),
		SweptHolds:   prometheus.NewCounter(prometheus.CounterOpts{Name: "holds_expired_total", Help: "Holds reclaimed by the sweeper."}),
		Recovered:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "payments_recovered_total", Help: "Payments settled by recovery."}, []string{"result"}),
	}
	reg.MustRegister(m.HTTPDuration, m.Reservations, m.Checkouts, m.RateLimited, m.Available, m.Holds, m.Paying, m.Drift, m.SweptHolds, m.Recovered,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if pool != nil {
		reg.MustRegister(&poolCollector{pool: pool})
	}
	if rdb != nil {
		reg.MustRegister(&redisCollector{rdb: rdb})
	}
	return m
}

type poolCollector struct{ pool *pgxpool.Pool }

var (
	pgAcquired     = prometheus.NewDesc("pgxpool_acquired_conns", "Acquired connections.", nil, nil)
	pgIdle         = prometheus.NewDesc("pgxpool_idle_conns", "Idle connections.", nil, nil)
	pgTotal        = prometheus.NewDesc("pgxpool_total_conns", "Total connections.", nil, nil)
	pgMax          = prometheus.NewDesc("pgxpool_max_conns", "Max connections.", nil, nil)
	pgAcquireCount = prometheus.NewDesc("pgxpool_acquire_total", "Successful acquires.", nil, nil)
	pgEmptyAcquire = prometheus.NewDesc("pgxpool_empty_acquire_total", "Acquires that had to wait for a connection.", nil, nil)
	pgAcquireDur   = prometheus.NewDesc("pgxpool_acquire_duration_seconds_total", "Total time spent acquiring.", nil, nil)
)

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{pgAcquired, pgIdle, pgTotal, pgMax, pgAcquireCount, pgEmptyAcquire, pgAcquireDur} {
		ch <- d
	}
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(pgAcquired, prometheus.GaugeValue, float64(s.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(pgIdle, prometheus.GaugeValue, float64(s.IdleConns()))
	ch <- prometheus.MustNewConstMetric(pgTotal, prometheus.GaugeValue, float64(s.TotalConns()))
	ch <- prometheus.MustNewConstMetric(pgMax, prometheus.GaugeValue, float64(s.MaxConns()))
	ch <- prometheus.MustNewConstMetric(pgAcquireCount, prometheus.CounterValue, float64(s.AcquireCount()))
	ch <- prometheus.MustNewConstMetric(pgEmptyAcquire, prometheus.CounterValue, float64(s.EmptyAcquireCount()))
	ch <- prometheus.MustNewConstMetric(pgAcquireDur, prometheus.CounterValue, s.AcquireDuration().Seconds())
}

type redisCollector struct{ rdb *redis.Client }

var (
	rdHits     = prometheus.NewDesc("redis_pool_hits_total", "Pool hits.", nil, nil)
	rdMisses   = prometheus.NewDesc("redis_pool_misses_total", "Pool misses.", nil, nil)
	rdTimeouts = prometheus.NewDesc("redis_pool_timeouts_total", "Pool wait timeouts.", nil, nil)
	rdTotal    = prometheus.NewDesc("redis_pool_total_conns", "Total connections.", nil, nil)
	rdIdle     = prometheus.NewDesc("redis_pool_idle_conns", "Idle connections.", nil, nil)
)

func (c *redisCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{rdHits, rdMisses, rdTimeouts, rdTotal, rdIdle} {
		ch <- d
	}
}

func (c *redisCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.rdb.PoolStats()
	ch <- prometheus.MustNewConstMetric(rdHits, prometheus.CounterValue, float64(s.Hits))
	ch <- prometheus.MustNewConstMetric(rdMisses, prometheus.CounterValue, float64(s.Misses))
	ch <- prometheus.MustNewConstMetric(rdTimeouts, prometheus.CounterValue, float64(s.Timeouts))
	ch <- prometheus.MustNewConstMetric(rdTotal, prometheus.GaugeValue, float64(s.TotalConns))
	ch <- prometheus.MustNewConstMetric(rdIdle, prometheus.GaugeValue, float64(s.IdleConns))
}
