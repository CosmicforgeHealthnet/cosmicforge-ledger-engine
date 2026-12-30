package financial

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// The types of a financial account. Personal, business and agent accounts say what belongs to a customer; treasury is the
// company's own money; a settlement account is where the money itself lies, at an institution.
const (
	Personal   = "personal"
	Business   = "business"
	Agent      = "agent"
	Treasury   = "treasury"
	Settlement = "settlement"
)

// The states of a financial account.
const (
	Active = "active"
	Frozen = "frozen"
	Closed = "closed"
)

// Currency is one of the fixed list in the database. Amounts are always whole numbers of its smallest unit.
type Currency struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	Decimals int    `json:"decimals"`
	State    string `json:"state"` // approved, test or not_approved
}

// AccountTypes are the types that an account can have.
var AccountTypes = []string{Personal, Business, Agent, Treasury, Settlement}

// AccountCode is the code of the ledger account behind a financial account. The database has the same rule.
func AccountCode(typ string) string { return "SIM_" + strings.ToUpper(typ) + "_ACCOUNT" }

// ForCustomers says whether an account of this type belongs to a customer of the shop.
func ForCustomers(typ string) bool { return typ == Personal || typ == Business || typ == Agent }

// The classes that keep the books of one ledger apart. Customers' money and the company's money are never in the same class.
var accountClasses = map[string]string{Clearing: "provider", Merchant: "merchant", FeeIncome: "corporate", Receiver: "payable", Tax: "statutory", Reserve: "protected",
	ProviderFees: "corporate", Unexplained: "suspense", AccountCode(Personal): "customer", AccountCode(Business): "customer", AccountCode(Agent): "agent",
	AccountCode(Treasury): "treasury", AccountCode(Settlement): "custody"}

// AccountClass gives the class of a ledger account.
func AccountClass(code string) string { return accountClasses[code] }

func init() {
	AccountNames[AccountCode(Personal)] = "Personal accounts"
	AccountNames[AccountCode(Business)] = "Business accounts"
	AccountNames[AccountCode(Agent)] = "Agent accounts"
	AccountNames[AccountCode(Treasury)] = "Treasury accounts"
	AccountNames[AccountCode(Settlement)] = "Money at institutions"
}

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

func label(v string) bool { return v != "" && len(v) <= 100 && validReason(v) }

// NewAccount asks to open an account.
type NewAccount struct {
	Type      string `json:"type"`
	Currency  string `json:"currency"`
	Name      string `json:"name"`
	Reference string `json:"reference,omitempty"` // the app's own number of the owner
	// Only for a settlement account.
	Institution string `json:"institution,omitempty"`
	Holds       string `json:"holds,omitempty"` // customer or company
	Reason      string `json:"reason"`
}

func (a NewAccount) Validate() error {
	switch {
	case !slices.Contains(AccountTypes, a.Type):
		return errors.New("unknown account type")
	case !currencyPattern.MatchString(a.Currency):
		return errors.New("a currency has three capital letters")
	case !label(a.Name) || (a.Reference != "" && !label(a.Reference)):
		return errors.New("an account needs a name")
	case a.Reason == "" || !validReason(a.Reason):
		return errors.New("an account needs a reason")
	case a.Type == Settlement && (!label(a.Institution) || (a.Holds != "customer" && a.Holds != "company")):
		return errors.New("a settlement account names its institution and whose money it holds")
	case a.Type != Settlement && (a.Institution != "" || a.Holds != ""):
		return errors.New("only a settlement account has an institution")
	}
	return nil
}

// NewMove asks to move money: a transfer from one account to another, or a funding, which is money that arrived at the
// institution of a settlement account.
type NewMove struct {
	Kind        string `json:"-"`
	From        string `json:"from_account_id"`
	To          string `json:"to_account_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference,omitempty"` // a funding needs the institution's own number of the credit
	Reason      string `json:"reason"`
}

func (m NewMove) Validate() error {
	switch {
	case !ValidID(m.From) || !ValidID(m.To) || m.From == m.To:
		return errors.New("money moves between two accounts")
	case m.AmountMinor < 1 || m.AmountMinor > MaxAmountMinor:
		return errors.New("amount_minor out of range")
	case !currencyPattern.MatchString(m.Currency):
		return errors.New("a currency has three capital letters")
	case (m.Reference != "" || m.Kind == "funding") && !label(m.Reference):
		return errors.New("invalid reference")
	case m.Reason == "" || !validReason(m.Reason):
		return errors.New("a move needs a reason")
	}
	return nil
}
