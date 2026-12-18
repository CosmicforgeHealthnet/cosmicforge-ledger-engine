// Operator command: creates merchants and controls who can sign in to them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

const usage = `Usage:
  merchant create -name "Shop name" -owner <user ID>
  merchant set    -merchant <merchant ID> -user <user ID> -role <role>
  merchant remove -merchant <merchant ID> -user <user ID>
  merchant list

The user ID is the number shown on the user's page in the login provider.
Roles: `

func main() {
	if e := run(os.Args[1:], os.Stdout); e != nil {
		fmt.Fprintln(os.Stderr, "Error:", e)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	help := errors.New("\n" + usage + strings.Join(store.Roles, ", "))
	if len(args) == 0 {
		return help
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	name, owner := f.String("name", "", ""), f.String("owner", "", "")
	merchant, user, role := f.String("merchant", "", ""), f.String("user", "", ""), f.String("role", "", "")
	if f.Parse(args[1:]) != nil || f.NArg() > 0 {
		return help
	}
	given := []string{}
	f.Visit(func(x *flag.Flag) { given = append(given, x.Name) })
	// Visit returns the options in alphabetical order.
	want, known := map[string]string{"create": "name owner", "set": "merchant role user", "remove": "merchant user", "list": ""}[args[0]]
	if !known || strings.Join(given, " ") != want {
		return help
	}

	c, e := config.LoadRuntime("merchant")
	if e != nil {
		return e
	}
	issuer, e := url.Parse(c.Issuer)
	if e != nil || issuer.Scheme != "https" || issuer.Host == "" {
		return errors.New("OIDC_ISSUER must be the HTTPS address of the login provider")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p, e := store.Connect(ctx, c)
	if e != nil {
		return e
	}
	defer p.Close()
	if e = store.CheckRuntime(ctx, p, "cufs_migrator", c.Environment); e != nil {
		return e
	}
	m := store.Merchants{Pool: p, Issuer: c.Issuer}
	var result any
	switch args[0] {
	case "create":
		result, e = m.Create(ctx, *name, *owner)
	case "set":
		e = m.SetMember(ctx, *merchant, *user, *role)
		result = map[string]string{"merchant_id": *merchant, "user": *user, "role": *role}
	case "remove":
		e = m.RemoveMember(ctx, *merchant, *user)
		result = map[string]string{"merchant_id": *merchant, "removed": *user}
	case "list":
		result, e = m.List(ctx)
	}
	if e != nil {
		return e
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(result)
}
