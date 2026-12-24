package jobs_test

import (
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestReceiptAfterCheckout(t *testing.T) {
	w := newWorld(t)
	maker := w.member("maker")
	w.run()
	link := testdb.Steps().CheckoutToken
	s, _, e := w.finance.CreateCheckout(w.ctx, w.as(maker, "maker"), checkout.New{AmountMinor: 250050, Reference: "ORDER-" + testdb.Key(), ReturnURL: "https://shop.example/done",
		Customer: checkout.Customer{Email: "buyer@example.com"}}, testdb.Key(), link)
	if e != nil {
		t.Fatal(e)
	}
	l, e := w.finance.OpenCheckout(w.ctx, link(s.ID))
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = w.finance.PayByCard(w.ctx, l, checkout.TestCards["4111111111111111"], "1111", 12, 2030, false); e != nil {
		t.Fatal(e)
	}
	w.settled()
	w.wait("receipt", func() bool { return len(w.mail.to("buyer@example.com")) == 1 })
	m := w.mail.to("buyer@example.com")[0]
	// The test shop's name holds markup, so the receipt does not show it.
	if m.Subject != "Your payment receipt" || m.Amount != "₦2,500.50" || !strings.Contains(m.Text, "the shop") || m.Facts[1] != [2]string{"Reference", s.Reference} ||
		m.Facts[2] != [2]string{"Paid with", "Card ···· 1111"} || m.Key != "receipt-"+s.ID || m.Link != "" {
		t.Fatalf("%+v", m)
	}
	w.wait("receipt recorded", func() bool {
		got, e := w.finance.CheckoutSession(w.ctx, w.as(maker, "maker"), s.ID)
		return e == nil && got.ReceiptState == "sent"
	})
	// The shop is told about the payment as about any other.
	if n := w.topic(maker, "payments"); len(n) != 1 || n[0].Title != "Payment confirmed" {
		t.Fatalf("%+v", n)
	}
	if strings.Contains(w.log.String(), "job failed") {
		t.Fatal(w.log)
	}
}
