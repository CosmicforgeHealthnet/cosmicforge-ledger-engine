// Package banks is the sandbox bank directory: a fixed list of made-up banks and an account check
// that answers the same way every time. Nothing here reaches a real bank.
package banks

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"regexp"
)

// Bank is one bank a recipient can hold an account at.
type Bank struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// List is every bank, by name. All of them are made up, so that none can be taken for a real one.
var List = []Bank{
	{"900001", "CosmicForge Test Bank"},
	{"900002", "Sandbox Bank A"},
	{"900003", "Sandbox Bank B"},
	{"900004", "Sandbox Bank C"},
	{"900005", "Sandbox Microfinance Bank"},
	{"900006", "Sandbox Mobile Money"},
}

// Find gives the bank with this code.
func Find(code string) (Bank, bool) {
	for _, b := range List {
		if b.Code == code {
			return b, true
		}
	}
	return Bank{}, false
}

var (
	ErrNotFound    = errors.New("no account with this number")
	ErrUnavailable = errors.New("the bank does not answer")
	accountNumber  = regexp.MustCompile(`^[0-9]{10}$`)
)

// Numbers that fail on purpose, so that a shop can test what it shows.
const (
	MissingAccount = "0000000000"
	SilentBank     = "9999999999"
)

// ValidNumber says whether a number has the ten digits of a Nigerian account number.
func ValidNumber(n string) bool { return accountNumber.MatchString(n) }

// names are made up. Each account gets one, the same every time it is checked.
var names = []string{
	"Adaeze Okonkwo", "Babatunde Adeyemi", "Chiamaka Eze", "Damilola Ogunleye", "Emeka Nwosu", "Fatima Bello",
	"Gbenga Afolabi", "Halima Yusuf", "Ifeoma Obi", "Jide Balogun", "Kemi Adebayo", "Lanre Okafor",
	"Musa Abdullahi", "Ngozi Chukwu", "Olumide Bankole", "Temitope Alade",
}

// Resolve gives the name on an account, as a bank would. The number must be valid and the bank known.
func Resolve(bank Bank, number string) (string, error) {
	switch number {
	case MissingAccount:
		return "", ErrNotFound
	case SilentBank:
		return "", ErrUnavailable
	}
	h := sha256.Sum256([]byte(bank.Code + ":" + number))
	return names[binary.BigEndian.Uint32(h[:4])%uint32(len(names))], nil
}
