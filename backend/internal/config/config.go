// Package config loads runtime configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Port              string
	DatabaseURL       string
	RedisURL          string
	JWTSecret         string
	AdminToken        string
	CORSOrigins       []string
	HoldTTL           time.Duration
	PaymentLease      time.Duration
	SweepInterval     time.Duration
	ReconcileInterval time.Duration
	GlobalRPS         float64
	GlobalBurst       int
	UserRPS           float64
	UserBurst         int
	PSPLatency        time.Duration
	PSPJitter         time.Duration
	PSPFailRate       float64
	PSPTimeoutRate    float64
	PSPTimeout        time.Duration
	PGMaxConns        int32
	RedisPoolSize     int
	RedisMinIdle      int
	PipelineWorkers   int
	SoldOutCache      time.Duration
	AutoMigrate       bool
	SeedDemo          bool
	InstanceID        string
	LogLevel          string
	PprofAddr         string
}

func Load() (Config, error) {
	host, _ := os.Hostname()
	var errs []string
	c := Config{
		Port:              str("PORT", "8080"),
		DatabaseURL:       str("DATABASE_URL", "postgres://flash:flash@localhost:5432/flashsale?sslmode=disable"),
		RedisURL:          str("REDIS_URL", "redis://localhost:6379/0"),
		JWTSecret:         str("JWT_SECRET", "dev-jwt-secret"),
		AdminToken:        str("ADMIN_TOKEN", "dev-admin-token"),
		CORSOrigins:       list("CORS_ORIGINS", "http://localhost:3000,https://*.vercel.app"),
		HoldTTL:           time.Duration(num("HOLD_TTL_SECONDS", 600, &errs)) * time.Second,
		PaymentLease:      time.Duration(num("PAYMENT_LEASE_SECONDS", 120, &errs)) * time.Second,
		SweepInterval:     time.Duration(num("SWEEP_INTERVAL_MS", 1000, &errs)) * time.Millisecond,
		ReconcileInterval: time.Duration(num("RECONCILE_INTERVAL_SECONDS", 30, &errs)) * time.Second,
		GlobalRPS:         flt("RATE_LIMIT_GLOBAL_RPS", 50000, &errs),
		GlobalBurst:       num("RATE_LIMIT_GLOBAL_BURST", 10000, &errs),
		UserRPS:           flt("RATE_LIMIT_USER_RPS", 5, &errs),
		UserBurst:         num("RATE_LIMIT_USER_BURST", 10, &errs),
		PSPLatency:        time.Duration(num("PSP_LATENCY_MS", 80, &errs)) * time.Millisecond,
		PSPJitter:         time.Duration(num("PSP_JITTER_MS", 40, &errs)) * time.Millisecond,
		PSPFailRate:       flt("PSP_FAIL_RATE", 0, &errs),
		PSPTimeoutRate:    flt("PSP_TIMEOUT_AFTER_SUCCESS_RATE", 0, &errs),
		PSPTimeout:        time.Duration(num("PSP_TIMEOUT_MS", 2000, &errs)) * time.Millisecond,
		PGMaxConns:        int32(num("PG_MAX_CONNS", 50, &errs)),
		RedisPoolSize:     num("REDIS_POOL_SIZE", 0, &errs),
		RedisMinIdle:      num("REDIS_MIN_IDLE_CONNS", 32, &errs),
		PipelineWorkers:   num("REDIS_PIPELINE_WORKERS", 16, &errs),
		SoldOutCache:      time.Duration(num("SOLD_OUT_CACHE_MS", 250, &errs)) * time.Millisecond,
		AutoMigrate:       boolean("AUTO_MIGRATE", true, &errs),
		SeedDemo:          boolean("SEED_DEMO", true, &errs),
		InstanceID:        str("INSTANCE_ID", host),
		LogLevel:          str("LOG_LEVEL", "info"),
		PprofAddr:         str("PPROF_ADDR", ""),
	}
	if c.HoldTTL <= 0 || c.PaymentLease <= 0 || c.SweepInterval <= 0 || c.ReconcileInterval <= 0 {
		errs = append(errs, "durations must be positive")
	}
	if c.GlobalRPS <= 0 || c.UserRPS <= 0 || c.GlobalBurst <= 0 || c.UserBurst <= 0 {
		errs = append(errs, "rate limits must be positive")
	}
	if c.PSPFailRate < 0 || c.PSPFailRate > 1 || c.PSPTimeoutRate < 0 || c.PSPTimeoutRate > 1 {
		errs = append(errs, "PSP rates must be within [0,1]")
	}
	if c.PGMaxConns <= 0 {
		errs = append(errs, "PG_MAX_CONNS must be positive")
	}
	if len(errs) > 0 {
		return c, fmt.Errorf("invalid config: %s", strings.Join(errs, "; "))
	}
	return c, nil
}

func str(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func list(k, def string) []string {
	var out []string
	for _, p := range strings.Split(str(k, def), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func num(k string, def int, errs *[]string) int {
	v := str(k, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: %v", k, err))
		return def
	}
	return n
}

func flt(k string, def float64, errs *[]string) float64 {
	v := str(k, "")
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: %v", k, err))
		return def
	}
	return f
}

func boolean(k string, def bool, errs *[]string) bool {
	v := str(k, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: %v", k, err))
		return def
	}
	return b
}
