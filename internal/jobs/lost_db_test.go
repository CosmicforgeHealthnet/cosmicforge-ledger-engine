package jobs_test

import (
	"testing"
	"time"
)

// A worker that dies keeps its jobs marked as running. Another one takes them over within minutes, not after an hour.
func TestJobsOfADeadWorkerAreTakenOver(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	// What the dead worker left: everything about this shop was begun three minutes ago, and nobody works on it.
	w.exec("update river_job set state='running',attempt=1,attempted_at=now()-interval '3 minutes',attempted_by='{dead}' where args->'event'->>'tenant_id'=$1", w.shop)
	w.run()
	end := time.Now().Add(50 * time.Second) // the worker looks for lost jobs every 30 seconds
	for w.count("select count(*) from cufs.intents where id=$1 and state='succeeded'", i.ID) == 0 {
		if time.Now().After(end) {
			t.Fatalf("the refund was never taken over\n%s", w.log)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
