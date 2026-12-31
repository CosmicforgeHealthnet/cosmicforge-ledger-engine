package api

import (
	"context"
	"sync"
	"time"
)

// maxWait is how long a request waits for its turn. The shop is told to try again after that.
const maxWait = 5 * time.Second

// turns lets each shop have only so many requests at work at once. Requests of one shop that need the same balance wait for each
// other while each holds a database connection: without this, one shop could hold them all and everybody else would wait too.
// The API gives each shop a third of its connections, so that two busy shops still leave a third for the others.
type turns struct {
	most  int
	mu    sync.Mutex
	shops map[string]*queue
}
type queue struct {
	slots chan struct{}
	users int
}

func newTurns(most int) *turns { return &turns{most: most, shops: map[string]*queue{}} }

// take waits for a turn. When it got one, the caller must call done.
func (t *turns) take(ctx context.Context, shop string) (done func(), ok bool) {
	if t.most < 1 {
		return func() {}, true
	}
	t.mu.Lock()
	q := t.shops[shop]
	if q == nil {
		q = &queue{slots: make(chan struct{}, t.most)}
		t.shops[shop] = q
	}
	q.users++
	t.mu.Unlock()
	leave := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if q.users--; q.users == 0 {
			delete(t.shops, shop)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	select {
	case q.slots <- struct{}{}:
		return func() { <-q.slots; leave() }, true
	case <-ctx.Done():
		leave()
		return nil, false
	}
}
