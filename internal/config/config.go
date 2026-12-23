package config

import (
	"errors"
	"net/url"
	"os"
	"strconv"
)

type Config struct {
	Environment, DatabaseURL, RedisURL, Listen, MetricsListen, Origin, EmailFrom, EmailKey, LocalMail, StepKey string
	// CheckoutOrigin is where the hosted checkout page runs. Optional: without it, links use Origin.
	CheckoutOrigin string
	LocalAuth      bool
	PoolSize       int32
	Workers        int
}

func get(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}
func Load() (Config, error) { return LoadRuntime("api") }
func LoadRuntime(role string) (Config, error) {
	c := Config{
		Environment: os.Getenv("APP_ENV"), DatabaseURL: os.Getenv("DATABASE_URL"), RedisURL: os.Getenv("REDIS_URL"),
		Listen: get("HTTP_ADDR", ":8080"), MetricsListen: get("METRICS_ADDR", ":9090"),
		Origin: os.Getenv("CORS_ORIGIN"), CheckoutOrigin: os.Getenv("CHECKOUT_ORIGIN"),
		EmailFrom: os.Getenv("EMAIL_FROM"), EmailKey: os.Getenv("RESEND_API_KEY"), LocalMail: os.Getenv("LOCAL_MAIL_URL"),
		StepKey:   os.Getenv("SECOND_STEP_KEY"),
		LocalAuth: os.Getenv("LOCAL_AUTH") == "true",
	}
	n, e := strconv.Atoi(get("DB_POOL_SIZE", "12"))
	if e != nil || n < 2 || n > 100 {
		return c, errors.New("invalid DB_POOL_SIZE")
	}
	c.PoolSize = int32(n)
	n, e = strconv.Atoi(get("WORKER_COUNT", "4"))
	if e != nil || n < 1 || n > 50 {
		return c, errors.New("invalid WORKER_COUNT")
	}
	c.Workers = n
	return c, c.ValidateFor(role)
}
func (c Config) Validate() error { return c.ValidateFor("api") }
func (c Config) ValidateFor(role string) error {
	switch c.Environment {
	case "local", "staging", "production":
	default:
		return errors.New("APP_ENV must be local, staging or production")
	}
	if os.Getenv("ENABLE_LIVE_PAYMENTS") != "" && os.Getenv("ENABLE_LIVE_PAYMENTS") != "false" {
		return errors.New("live financial execution is not implemented")
	}
	u, err := url.Parse(c.DatabaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.User == nil || u.Path == "" {
		return errors.New("DATABASE_URL must be a PostgreSQL URL")
	}
	if c.Environment != "local" {
		if c.LocalAuth {
			return errors.New("LOCAL_AUTH forbidden outside local")
		}
		if u.Query().Get("sslmode") != "verify-full" {
			return errors.New("non-local database requires sslmode=verify-full")
		}
	}
	if c.RedisURL != "" {
		r, e := url.Parse(c.RedisURL)
		if e != nil || r.Host == "" || (r.Scheme != "redis" && r.Scheme != "rediss") || (c.Environment != "local" && (r.Scheme != "rediss" || r.User == nil)) {
			return errors.New("invalid Redis configuration; non-local requires authenticated rediss")
		}
	} else if c.Environment != "local" && role == "api" {
		return errors.New("REDIS_URL required outside local")
	}
	for name, v := range map[string]string{"CORS_ORIGIN": c.Origin, "CHECKOUT_ORIGIN": c.CheckoutOrigin} {
		if v == "" {
			continue
		}
		o, e := url.Parse(v)
		if e != nil || o.Host == "" || o.User != nil || o.Path != "" || o.RawQuery != "" || o.Fragment != "" || (o.Scheme != "https" && !(c.Environment == "local" && o.Scheme == "http")) {
			return errors.New(name + " must be an exact allowed origin")
		}
	}
	if c.CheckoutOrigin != "" && c.CheckoutOrigin == c.Origin {
		return errors.New("CHECKOUT_ORIGIN must differ from CORS_ORIGIN: the checkout runs apart from the console")
	}
	// The API checks codes and the worker emails them, so both need the same key.
	if (role == "api" || role == "worker") && len(c.StepKey) < 32 {
		return errors.New("SECOND_STEP_KEY must have at least 32 characters")
	}
	if role == "worker" {
		// Local email always goes to the pretend inbox, so that nobody gets a real one by mistake.
		if (c.Environment == "local") != (c.LocalMail != "") || (c.Environment == "local" && c.EmailKey != "") {
			return errors.New("LOCAL_MAIL_URL is required locally, without RESEND_API_KEY, and forbidden elsewhere")
		}
		if c.Environment != "local" && len(c.EmailKey) < 16 {
			return errors.New("RESEND_API_KEY is required")
		}
		if c.EmailFrom == "" || c.Origin == "" {
			return errors.New("EMAIL_FROM and CORS_ORIGIN are required: they are the sender and the links in emails")
		}
	}
	return nil
}
