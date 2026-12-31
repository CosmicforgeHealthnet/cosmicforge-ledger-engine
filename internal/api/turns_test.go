package api

import (
	"context"
	"testing"
	"time"
)

func TestOneShopCannotTakeEveryTurn(t *testing.T) {
	x := newTurns(2)
	a, _ := x.take(context.Background(), "busy")
	b, _ := x.take(context.Background(), "busy")
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, ok := x.take(short, "busy"); ok {
		t.Fatal("a third turn")
	}
	fresh, ok := x.take(context.Background(), "another")
	if !ok {
		t.Fatal("another shop had to wait")
	}
	fresh()
	got := make(chan bool)
	go func() {
		c, ok := x.take(context.Background(), "busy")
		if ok {
			c()
		}
		got <- ok
	}()
	a()
	if !<-got {
		t.Fatal("no turn although one was free")
	}
	b()
	if len(x.shops) != 0 {
		t.Fatal("shops are remembered for ever")
	}
	if done, ok := newTurns(0).take(context.Background(), "x"); !ok {
		t.Fatal("no limit is set")
	} else {
		done()
	}
}
