// Local provisioning only. Generates fresh, short-lived synthetic tenant credentials.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"os"
	"time"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	c, e := config.LoadRuntime("seed")
	if e != nil {
		return e
	}
	if c.Environment != "local" || !c.LocalAuth {
		return errors.New("seed command only allowed in local with LOCAL_AUTH=true")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p, e := store.Connect(ctx, c)
	if e != nil {
		return e
	}
	defer p.Close()
	tx, e := p.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(context.Background())
	var dbEnv string
	if e = tx.QueryRow(ctx, "select environment from cufs.database_environment where singleton=true").Scan(&dbEnv); e != nil || dbEnv != "local" {
		return errors.New("refusing seed on non-local database")
	}
	var tenant string
	if e = tx.QueryRow(ctx, "insert into cufs.tenants(name) values('Synthetic merchant') returning id::text").Scan(&tenant); e != nil {
		return errors.New("tenant seed failed")
	}
	result := map[string]string{"tenant_id": tenant, "mode": "sandbox", "expires_in": "8h"}
	for _, role := range []string{"owner", "maker", "checker", "developer", "auditor", "sandbox_operator"} {
		var b [32]byte
		if _, e = rand.Read(b[:]); e != nil {
			return e
		}
		token := "cf_local_" + base64.RawURLEncoding.EncodeToString(b[:])
		h := sha256.Sum256([]byte(token))
		if _, e = tx.Exec(ctx, "insert into cufs.memberships(tenant_id,issuer,subject,role) values($1,'local',$2,$2)", tenant, role); e != nil {
			return errors.New("member seed failed")
		}
		if _, e = tx.Exec(ctx, "insert into cufs.local_tokens(token_hash,tenant_id,subject,expires_at) values($1,$2,$3,now()+interval '8 hours')", hex.EncodeToString(h[:]), tenant, role); e != nil {
			return errors.New("token seed failed")
		}
		result[role+"_token"] = token
	}
	if e = tx.Commit(ctx); e != nil {
		return errors.New("seed commit failed")
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
