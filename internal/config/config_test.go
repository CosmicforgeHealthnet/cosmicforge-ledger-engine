package config

import "testing"

const stepKey = "0123456789abcdef0123456789abcdef"

func TestFailClosed(t *testing.T) {
	t.Setenv("ENABLE_LIVE_PAYMENTS", "false")
	c := Config{Environment: "local", DatabaseURL: "postgres://a:b@db:5432/local?sslmode=disable", LocalAuth: true, StepKey: stepKey}
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
	c.Environment = "production"
	if c.Validate() == nil {
		t.Fatal("local auth accepted")
	}
	c.LocalAuth = false
	c.DatabaseURL = "postgres://a:b@db:5432/live?sslmode=disable"
	if c.Validate() == nil {
		t.Fatal("plaintext database accepted")
	}
	c.DatabaseURL = "postgres://a:b@db:5432/live?sslmode=verify-full"
	c.RedisURL = "rediss://:password@cache:6379"
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
	t.Setenv("ENABLE_LIVE_PAYMENTS", "true")
	if c.Validate() == nil {
		t.Fatal("live execution accepted")
	}
}

func TestWorkerEmail(t *testing.T) {
	t.Setenv("ENABLE_LIVE_PAYMENTS", "false")
	local := Config{Environment: "local", DatabaseURL: "postgres://a:b@db:5432/x", Origin: "http://localhost:4200", EmailFrom: "a@b.test", LocalMail: "http://inbox:8025", StepKey: stepKey}
	staging := Config{Environment: "staging", DatabaseURL: "postgres://a:b@db:5432/x?sslmode=verify-full", Origin: "https://pay.example", EmailFrom: "a@b.test", EmailKey: "a-long-enough-key", StepKey: stepKey}
	for _, c := range []Config{local, staging} {
		if e := c.ValidateFor("worker"); e != nil {
			t.Fatal(e)
		}
	}
	realLocally, inboxOnStaging, noKey, noSender, noStepKey := local, staging, staging, staging, staging
	noStepKey.StepKey = "short"
	realLocally.EmailKey, inboxOnStaging.LocalMail, noKey.EmailKey, noSender.EmailFrom = "a-long-enough-key", "http://inbox:8025", "", ""
	for i, c := range []Config{realLocally, inboxOnStaging, noKey, noSender, noStepKey} {
		if c.ValidateFor("worker") == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
