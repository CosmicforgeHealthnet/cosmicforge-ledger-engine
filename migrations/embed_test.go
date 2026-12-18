package migrations

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
)

func TestCompatible(t *testing.T) {
	if Compatible(Required() - 1) {
		t.Fatal("schema older than the build accepted")
	}
	if !Compatible(Required()) || !Compatible(Required()+1) {
		t.Fatal("current or newer schema refused; rollback would fail")
	}
}
func TestOrderedListsEveryFile(t *testing.T) {
	files, e := fs.Glob(Files, "*.sql")
	if e != nil || len(files) != len(Ordered) {
		t.Fatalf("embedded %v, ordered %v, error %v", files, Ordered, e)
	}
	for i, name := range Ordered {
		if !strings.HasPrefix(name, fmt.Sprintf("%03d_", i+1)) || files[i] != name {
			t.Fatalf("position %d: ordered %s, embedded %s", i+1, name, files[i])
		}
	}
}
