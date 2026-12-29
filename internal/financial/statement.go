package financial

import (
	"errors"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxStatementLines is how many lines one bank statement can have.
const MaxStatementLines = 1000

// BankLine is one movement on a bank statement: above zero the money came in, below zero it went out.
type BankLine struct {
	Day         string `json:"day"`
	AmountMinor int64  `json:"amount_minor"`
	Reference   string `json:"reference"`
	Description string `json:"description"`
}

// BankStatement is what the bank says happened on some days. Both days count.
type BankStatement struct {
	From         string     `json:"from"`
	To           string     `json:"to"`
	OpeningMinor int64      `json:"opening_minor"`
	ClosingMinor int64      `json:"closing_minor"`
	Lines        []BankLine `json:"lines"`
}

func (s BankStatement) Validate() error {
	from, e1 := time.Parse(time.DateOnly, s.From)
	to, e2 := time.Parse(time.DateOnly, s.To)
	if e1 != nil || e2 != nil || from.Year() < 2000 || to.Before(from) || len(s.Lines) > MaxStatementLines {
		return errors.New("invalid days, or too many lines")
	}
	const most = 1_000_000_000_000_000 // so that no sum below can overflow
	if max(s.OpeningMinor, s.ClosingMinor) > most || min(s.OpeningMinor, s.ClosingMinor) < -most {
		return errors.New("balance out of range")
	}
	sum := s.OpeningMinor
	for _, l := range s.Lines {
		day, e := time.Parse(time.DateOnly, l.Day)
		if e != nil || day.Before(from) || day.After(to) || l.AmountMinor == 0 || l.AmountMinor > MaxAmountMinor || l.AmountMinor < -MaxAmountMinor || !oneLine(l.Reference) || !oneLine(l.Description) {
			return errors.New("invalid line")
		}
		sum += l.AmountMinor
	}
	if sum != s.ClosingMinor {
		return errors.New("the lines do not lead from the opening to the closing balance")
	}
	return nil
}
func oneLine(v string) bool {
	return utf8.ValidString(v) && utf8.RuneCountInString(v) <= 200 && !slices.ContainsFunc([]rune(v), unicode.IsControl)
}

// LineMatch says which ledger entries a line of a statement stands for. With a kind, what is missing to the amount of the
// line is corrected in the ledger, after an approval.
type LineMatch struct {
	EntryIDs []string `json:"entry_ids"`
	Kind     string   `json:"kind,omitempty"`
	Reason   string   `json:"reason"`
}

func (m LineMatch) Validate() error {
	if m.Reason == "" || !validReason(m.Reason) || len(m.EntryIDs) > 50 || (m.Kind == "" && len(m.EntryIDs) == 0) {
		return errors.New("a match needs a reason, and between 1 and 50 entries")
	}
	if move := Moves[m.Kind]; m.Kind != "" && move.Debit != Clearing && move.Credit != Clearing {
		return errors.New("this correction does not change what is at the bank")
	}
	for i, id := range m.EntryIDs {
		if !ValidID(id) || slices.Contains(m.EntryIDs[:i], id) {
			return errors.New("invalid entry")
		}
	}
	return nil
}
