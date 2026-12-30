package provider

import (
	"context"
	"slices"
	"strings"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/checkout"
)

// The other things that a provider can be asked for. Each is a small interface of its own, because hardly anybody offers all of them.

// Card and Receive are the ways money comes in; AccountName finds who holds a bank account.
const (
	Card        = "card"
	Receive     = "receive"
	AccountName = "account_name"
)

// Charge asks for one payment from a card. As with Request, the key is the same on every try.
type Charge struct {
	ShopID      string
	PaymentID   string
	Key         string
	Currency    string
	AmountMinor int64
	// Card is the provider's own name for the card. The number never comes this far.
	Card string
	// Saved means that the shop asks, and no customer is there to give a code.
	Saved bool
}

// Collected is the answer about a charge.
type Collected struct {
	Evidence
	// NeedsCode: the customer's bank asks for a code first. WrongCode: it did not accept the one it got.
	NeedsCode, WrongCode bool
	// Keep is the provider's name for the card in later charges, when it paid.
	Keep string
}

// CardTaker takes payments by card. An error means that the money may or may not have been taken.
type CardTaker interface {
	Charge(context.Context, Charge) (Collected, error)
	GiveCode(ctx context.Context, c Charge, code string) (Collected, error)
	// VerifyCharge asks what became of a charge. It never takes money.
	VerifyCharge(context.Context, Charge) (Collected, error)
}

// Address is a bank account that customers can send money to. It is only an address: what a shop has is in the ledger, whatever the number.
type Address struct{ Bank, Number string }

// Receiver gives out addresses for bank transfers.
type Receiver interface {
	Address(ctx context.Context, shop, session string) (Address, error)
}

// Names finds the holder of a bank account. banks.ErrNotFound and banks.ErrUnavailable are answers of that bank, not problems of the provider.
type Names interface {
	Holder(ctx context.Context, bank banks.Bank, number string) (string, error)
}

// Provider is one connected company, or a part that stands in for one. What it does not offer is nil.
type Provider struct {
	Code  string
	Out   Adapter
	Cards CardTaker
	In    Receiver
	Names Names
	// Messages reads what it sends us, and Credits looks up money that it says came in.
	Messages Messenger
	Credits  Credits
}

// Sandbox has the only providers there are: two test banks that behave the same.
var Sandbox = []Provider{sandbox("simulator"), sandbox(Standby)}

func sandbox(code string) Provider {
	s := Simulator{Code: code}
	return Provider{Code: code, Out: s, Cards: s, In: s, Names: s}
}

// Knows lists the providers in all that can do something.
func Knows(all []Provider, able func(Provider) bool) (codes []string) {
	for _, p := range all {
		if able(p) {
			codes = append(codes, p.Code)
		}
	}
	return
}

// Find gives the provider with this code. One that this release does not know offers nothing.
func Find(all []Provider, code string) Provider {
	if i := slices.IndexFunc(all, func(p Provider) bool { return p.Code == code }); i >= 0 {
		return all[i]
	}
	return Provider{Code: code}
}

// TestCardName is what the test banks call a test card.
func TestCardName(brand, last4 string) string { return "test_" + brand + "_" + last4 }

func testCard(name string) checkout.TestCard {
	for number, c := range checkout.TestCards {
		if name == TestCardName(c.Brand, number[len(number)-4:]) {
			return c
		}
	}
	return checkout.TestCard{Outcome: checkout.Declined, Then: checkout.Declined}
}

func (s Simulator) charged(c Charge, card checkout.TestCard, o checkout.Outcome) Collected {
	switch o {
	case checkout.Approved:
		keep := "approve"
		if card.Later != checkout.Approved {
			keep = "decline"
		}
		return Collected{Evidence: s.signed(c.Key, Succeeded), Keep: keep}
	case checkout.AskBank:
		return Collected{Evidence: s.signed(c.Key, Unknown), NeedsCode: true}
	case checkout.Silent:
		return Collected{Evidence: s.signed(c.Key, Unknown)}
	}
	e := s.signed(c.Key, Failed)
	e.Reason = "The test card was declined"
	return Collected{Evidence: e}
}

func (s Simulator) Charge(_ context.Context, c Charge) (Collected, error) {
	if c.Saved {
		return s.VerifyCharge(context.Background(), c)
	}
	card := testCard(c.Card)
	return s.charged(c, card, card.Outcome), nil
}
func (s Simulator) GiveCode(_ context.Context, c Charge, code string) (Collected, error) {
	if strings.TrimSpace(code) != checkout.BankCode {
		return Collected{Evidence: s.signed(c.Key, Unknown), WrongCode: true}, nil
	}
	card := testCard(c.Card)
	return s.charged(c, card, card.Then), nil
}
func (s Simulator) VerifyCharge(_ context.Context, c Charge) (Collected, error) {
	if c.Saved { // a saved card is called by what it does
		o := checkout.Declined
		if c.Card == "approve" {
			o = checkout.Approved
		}
		return s.charged(c, checkout.TestCard{}, o), nil
	}
	card := testCard(c.Card)
	return s.charged(c, card, card.Then), nil
}
func (Simulator) Address(_ context.Context, _, session string) (Address, error) {
	return Address{checkout.TransferBank, checkout.TransferAccount(session)}, nil
}
func (Simulator) Holder(_ context.Context, bank banks.Bank, number string) (string, error) {
	return banks.Resolve(bank, number)
}
