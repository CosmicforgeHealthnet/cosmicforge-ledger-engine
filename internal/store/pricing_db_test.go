package store_test

import (
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/jackc/pgx/v5"
)

func TestAPaymentKeepsItsFee(t *testing.T) {
	x := setup(t)
	if p, e := x.f.Pricing(ctx, x.As("auditor")); e != nil || p.Version != "SIM-TAR-001" || p.Live || len(p.Rates) != 2 || p.Rates[0] != (store.Rate{Channel: "card", BasisPoints: 150}) {
		t.Fatal(p, e)
	}
	_, e := x.f.Pricing(ctx, x.As("unknown"))
	wantErr(t, e, store.ErrForbidden)
	if pay := x.create("payment"); pay.FeeMinor != 0 || pay.Tariff != "" {
		t.Fatalf("a fee before the payment is confirmed: %+v", pay)
	}
	pay := x.confirmed()
	if pay.FeeMinor != 38 || pay.Tariff != "SIM-TAR-001" {
		t.Fatalf("%+v", pay)
	}
	// Too small for a fee: still confirmed, with the price list but without a ledger entry of zero.
	in := intent("payment")
	in.AmountMinor = 1
	small, _, e := x.f.Create(ctx, x.As("maker"), in, "small-payment-key")
	if e != nil {
		t.Fatal(e)
	}
	if small, e = x.f.ConfirmSandbox(ctx, x.As("owner"), small.ID); e != nil || small.FeeMinor != 0 || small.Tariff == "" {
		t.Fatal(small, e)
	}
	x.wantCounts(map[string]int{"journal": 3})
	x.wantBalance("2463")
	wantCode(t, x.exec(x.migrator, "update cufs.tariffs set rate_bps=1"), raised)
	wantCode(t, x.exec(x.api, "insert into cufs.tariffs values('MINE','card',0,now())"), denied)
	wantCode(t, x.exec(x.api, "update cufs.intents set fee_minor=0 where id=$1", pay.ID), raised)
}

// The database must refuse a wrong fee by itself, whatever the program does.
func TestTheDatabaseChecksTheFee(t *testing.T) {
	x := setup(t)
	x.confirmed() // makes the ledger accounts
	confirm := func(fee, booked any) error {
		pay := x.create("payment")
		return store.Scoped(ctx, x.api, x.ID, func(tx pgx.Tx) error {
			const book = `insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
    select $1,'sandbox',$2,d.id,c.id,$3,'NGN','sandbox_simulation',$4 from cufs.ledger_accounts d cross join cufs.ledger_accounts c where d.tenant_id=$1 and c.tenant_id=$1 and d.code=$5 and c.code=$6`
			if _, e := tx.Exec(ctx, book, x.ID, pay.ID, 2500, "payment", "SIM_CLEARING", "SIM_MERCHANT_PAYABLE"); e != nil {
				return e
			}
			if booked != nil {
				if _, e := tx.Exec(ctx, book, x.ID, pay.ID, booked, "fee", "SIM_MERCHANT_PAYABLE", "SIM_FEE_INCOME"); e != nil {
					return e
				}
			}
			_, e := tx.Exec(ctx, "update cufs.intents set state='sandbox_confirmed',fee_minor=$2,tariff=case when $2::bigint is not null then 'SIM-TAR-001' end where id=$1", pay.ID, fee)
			return e
		})
	}
	if e := confirm(38, 38); e != nil {
		t.Fatal(e)
	}
	if e := confirm(nil, nil); e != nil {
		t.Fatal("the previous release confirms without a fee", e)
	}
	for _, v := range [][2]any{{37, 37}, {0, nil}, {38, nil}, {38, 30}, {nil, 38}} {
		wantCode(t, confirm(v[0], v[1]), raised)
	}
}
