package financial

import "errors"

// The accounts of a shop's ledger.
const (
	Clearing     = "SIM_CLEARING"         // the money itself, at the provider or bank
	Merchant     = "SIM_MERCHANT_PAYABLE" // what belongs to the shop
	FeeIncome    = "SIM_FEE_INCOME"       // what CosmicForge Pay earned
	Receiver     = "SIM_RECEIVER_PAYABLE" // what belongs to one receiver of shares; each has an account of their own
	Tax          = "SIM_TAX_PAYABLE"      // set aside for the tax office
	Reserve      = "SIM_RESERVE"          // the shop's own money, kept back
	ProviderFees = "SIM_PROVIDER_FEES"    // what the provider charged
	Unexplained  = "SIM_UNEXPLAINED"      // arrived, and nobody knows yet what it is for
)

// AccountNames are the names that people see.
var AccountNames = map[string]string{Clearing: "Money at the provider", Merchant: "Owed to the shop", FeeIncome: "Fees earned", Receiver: "Owed to a receiver",
	Tax: "Set aside for tax", Reserve: "Reserve", ProviderFees: "Provider fees", Unexplained: "Unexplained money"}

// MaxShares is how many receivers one split can have.
const MaxShares = 20

// Share is one part of a payment that is not for the shop itself.
type Share struct {
	To          string `json:"to"` // recipient, tax or reserve
	RecipientID string `json:"recipient_id,omitempty"`
	AmountMinor int64  `json:"amount_minor"`
}

// CheckShares also gives the sum of the shares.
func CheckShares(shares []Share) (total int64, e error) {
	if len(shares) == 0 || len(shares) > MaxShares {
		return 0, errors.New("a split has between 1 and 20 shares")
	}
	seen := map[string]bool{}
	for _, s := range shares {
		if s.AmountMinor < 1 || s.AmountMinor > MaxAmountMinor {
			return 0, errors.New("amount_minor out of range")
		}
		if s.To == "recipient" {
			if !ValidID(s.RecipientID) {
				return 0, errors.New("a share for a recipient needs recipient_id")
			}
		} else if (s.To != "tax" && s.To != "reserve") || s.RecipientID != "" {
			return 0, errors.New("unknown receiver of a share")
		}
		if seen[s.To+s.RecipientID] {
			return 0, errors.New("a receiver has one share in a split")
		}
		seen[s.To+s.RecipientID] = true
		if total += s.AmountMinor; total > MaxAmountMinor {
			return 0, errors.New("amount_minor out of range")
		}
	}
	return total, nil
}

// Reversal is the request that corrects an entry with its mirror image.
const Reversal = "reversal"

// Move takes money from one account to another. The database has the same list (validate_posting).
type Move struct {
	Debit, Credit string
	Operator      bool // a fact of the provider or tax office, which the sandbox operator plays
}

var Moves = map[string]Move{
	"set_aside_tax":     {Debit: Merchant, Credit: Tax},
	"release_tax":       {Debit: Tax, Credit: Merchant},
	"set_aside_reserve": {Debit: Merchant, Credit: Reserve},
	"release_reserve":   {Debit: Reserve, Credit: Merchant},
	"pay_tax":           {Tax, Clearing, true},
	"provider_fee":      {ProviderFees, Clearing, true},
	"money_found":       {Clearing, Unexplained, true},
	"money_matched":     {Unexplained, Merchant, true},
	"money_returned":    {Unexplained, Clearing, true},
}

// LedgerRequest asks for a correction or a move. A reversal always has the whole amount of its entry.
type LedgerRequest struct {
	Kind        string `json:"kind"`
	EntryID     string `json:"entry_id,omitempty"`
	AmountMinor int64  `json:"amount_minor,omitempty"`
	Reason      string `json:"reason"`
}

func (r LedgerRequest) Validate() error {
	if r.Reason == "" || !validReason(r.Reason) {
		return errors.New("a ledger request needs a reason")
	}
	if r.Kind == Reversal {
		if !ValidID(r.EntryID) || r.AmountMinor != 0 {
			return errors.New("a reversal names its entry and has no amount of its own")
		}
		return nil
	}
	if _, ok := Moves[r.Kind]; !ok || r.EntryID != "" || r.AmountMinor < 1 || r.AmountMinor > MaxAmountMinor {
		return errors.New("invalid move")
	}
	return nil
}
