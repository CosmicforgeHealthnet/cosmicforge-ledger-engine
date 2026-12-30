package store_test

import (
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// The database itself keeps emails, closed accounts and proofs away from every program, and a proof as it was written.
func TestOwnDataIsOutOfReach(t *testing.T) {
	x, worker := setup(t), testdb.Worker(t)
	for _, table := range []string{"account_mails", "closed_accounts", "proofs"} {
		for _, sql := range []string{"select 1 from cufs." + table, "insert into cufs." + table + " default values", "delete from cufs." + table} {
			wantCode(t, x.exec(x.api, sql), denied)
			wantCode(t, x.exec(worker, sql), denied)
		}
	}
	for _, sql := range []string{"select cufs.person_check('x',true)", "select cufs.same_person(gen_random_uuid())"} {
		wantCode(t, x.exec(x.api, sql), denied)
		wantCode(t, x.exec(worker, sql), denied)
	}
	for _, sql := range []string{"select cufs.email_change_code(gen_random_uuid(),'x')", "select * from cufs.account_mail(gen_random_uuid())"} {
		wantCode(t, x.exec(x.api, sql), denied)
	}
	for _, sql := range []string{"select * from cufs.my_data('x')", "select * from cufs.close_account('x','x')", "select * from cufs.shop_proofs(gen_random_uuid())", "select * from cufs.staff_proofs('x',null,'')"} {
		wantCode(t, x.exec(worker, sql), denied)
	}

	var a, b, id string
	for _, p := range []*string{&a, &b} {
		if e := x.migrator.QueryRow(ctx, "with n as (insert into cufs.accounts(email) values($1) returning id) insert into cufs.staff(id,name,role) select id,'Ada','compliance' from n returning id::text", strings.ToLower(testdb.Key())+"@example.test").Scan(p); e != nil {
			t.Fatal(e)
		}
	}
	if e := x.migrator.QueryRow(ctx, "insert into cufs.proofs(shop_id,kind,source,source_ref,issued_on,ends_on,recorded_by) values($1,'company','Register','1',current_date,current_date+9,$2) returning id::text", x.ID, a).Scan(&id); e != nil {
		t.Fatal(e)
	}
	try := func(set string) error { return x.exec(x.migrator, "update cufs.proofs set "+set+" where id='"+id+"'") }
	if try("confirmed_by='"+a+"',confirmed_at=now()") == nil {
		t.Fatal("confirmed by the one who wrote it")
	}
	if e := try("confirmed_by='" + b + "',confirmed_at=now()"); e != nil {
		t.Fatal(e)
	}
	for _, set := range []string{"ends_on=ends_on+1", "source='x'", "confirmed_by=null,confirmed_at=null", "confirmed_at=now()+interval '1 day'", "digest=repeat('a',64)"} {
		wantCode(t, try(set), raised)
	}
	if e := try("withdrawn_by='" + a + "',withdraw_reason='x',withdrawn_at=now()"); e != nil {
		t.Fatal(e)
	}
	wantCode(t, try("withdrawn_by=null,withdraw_reason=null,withdrawn_at=null"), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.proofs where id='"+id+"'"), raised)
}
