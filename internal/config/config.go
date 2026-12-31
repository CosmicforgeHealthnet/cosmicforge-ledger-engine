package config

import (
	"errors"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Environment, DatabaseURL, RedisURL, Listen, MetricsListen, Origin, EmailFrom, EmailKey, LocalMail, StepKey string
	// OtherKeys are main keys that are being replaced, or will replace StepKey. Empty except during a change.
	OtherKeys []string
	// CheckoutOrigin is where the hosted checkout page runs. Optional: without it, links use Origin.
	CheckoutOrigin string
	// APIOrigin is the API's own public address. Optional: without it, apps cannot offer "Sign in with CosmicForge".
	APIOrigin string
	// StaffOrigin is where CosmicForge's own staff work. Optional: without it they use the console's address.
	StaffOrigin string
	// AlertEmail gets an email when something needs a person. Optional: without it, only the log says so.
	AlertEmail string
	// BackupAge is how old the last tested backup may be before that is a problem. Zero: something else makes the backups.
	BackupAge time.Duration
	LocalAuth bool
	PoolSize  int32
	Workers   int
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
		Origin: os.Getenv("CORS_ORIGIN"), CheckoutOrigin: os.Getenv("CHECKOUT_ORIGIN"), APIOrigin: os.Getenv("API_ORIGIN"), StaffOrigin: os.Getenv("STAFF_ORIGIN"),
		EmailFrom: os.Getenv("EMAIL_FROM"), EmailKey: os.Getenv("RESEND_API_KEY"), LocalMail: os.Getenv("LOCAL_MAIL_URL"),
		StepKey: os.Getenv("SECOND_STEP_KEY"), AlertEmail: os.Getenv("ALERT_EMAIL"),
		LocalAuth: os.Getenv("LOCAL_AUTH") == "true",
	}
	if v := os.Getenv("SECOND_STEP_KEY_OTHERS"); v != "" {
		c.OtherKeys = strings.Split(v, ",")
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
	if v := os.Getenv("BACKUP_MAX_AGE"); v != "" {
		if c.BackupAge, e = time.ParseDuration(v); e != nil || c.BackupAge < time.Hour {
			return c, errors.New("BACKUP_MAX_AGE must be a time such as 26h")
		}
	}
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
	for name, v := range map[string]string{"CORS_ORIGIN": c.Origin, "CHECKOUT_ORIGIN": c.CheckoutOrigin, "API_ORIGIN": c.APIOrigin, "STAFF_ORIGIN": c.StaffOrigin} {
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
	if c.StaffOrigin != "" && (c.StaffOrigin == c.Origin || c.StaffOrigin == c.CheckoutOrigin) {
		return errors.New("STAFF_ORIGIN must differ from CORS_ORIGIN and CHECKOUT_ORIGIN: staff work apart from the shops")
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
		if a, e := mail.ParseAddress(c.AlertEmail); c.AlertEmail != "" && (e != nil || a.Address != c.AlertEmail) {
			return errors.New("ALERT_EMAIL must be one email address")
		}
	}
	return nil
}
