package config

import "testing"

func TestFailClosed(t *testing.T) {
	t.Setenv("ENABLE_LIVE_PAYMENTS", "false")
	c := Config{Environment: "local", DatabaseURL: "postgres://a:b@db:5432/local?sslmode=disable", LocalAuth: true}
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
	c.Issuer = "https://identity.example"
	c.IntrospectionURL = "https://identity.example/introspect"
	c.Audience = "cufs"
	c.ClientID = "cufs-api"
	c.ClientSecret = "some-long-test-secret"
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
	t.Setenv("ENABLE_LIVE_PAYMENTS", "true")
	if c.Validate() == nil {
		t.Fatal("live execution accepted")
	}
}
