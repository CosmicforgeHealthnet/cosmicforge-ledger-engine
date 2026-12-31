# Load and failures
`make test-load` runs the real programs (two APIs and one worker) on a disposable database and Redis, for about 6 minutes. It never talks to
anything outside the computer. Every pull request runs it as the check `load`. Never point it at staging: that server is shared.

Close other programs first. On a computer that is already busy or on battery the same code was more than ten times slower.
`LOAD_TIME=20s make test-load` makes the steady part shorter; it is one minute otherwise.

## What it checks
| Part | What happens | Must hold |
|---|---|---|
| Steady | 50 requests a second for a minute: half reads, the rest payments, confirmations, refunds, transfers and approvals. 3 of 10 are for one shop, and some are sent twice at the same moment with one key. Six shops upload a bank statement of 300 lines meanwhile | 95 of 100 answers within 500 ms, for each kind of request; statements within 3 s; nothing fails |
| Burst | 100 requests a second for 15 seconds, while another shop with money for 50 payouts asks for 150 at once | The same, and exactly 50 are taken on |
| Failures | An API is killed, the database and Redis disappear, the database becomes slow, the worker is killed with refunds in its hands | The other API goes on; without the database or Redis nothing is answered as done; everything works again within 15 s |

After each part the books are compared: debits equal credits, each balance is what came in minus what left, no request exists twice, nothing
approved is left unfinished, and everything that was answered as done is still there.

## Results
31 December 2026, a laptop with 8 processors, two APIs with 12 database connections each.

| | Requests | A second | p50 | p95 | p99 | Slowest | Failed |
|---|---|---|---|---|---|---|---|
| Steady | 3,122 | 52 | 12 ms | 24 ms | 41 ms | 119 ms | 0 |
| Burst | 1,573 | 105 | 13 ms | 42 ms | 155 ms | 259 ms | 0 |
| Statements of 300 lines | 6 | | 141 ms | 929 ms | 929 ms | 929 ms | 0 |

At most 36 database connections and 7 waits for a lock at once. The worker's oldest job was 5 s late in the burst, and it had finished everything
13 s after the last request. After the failures 390 payments and refunds were each there exactly once.

## What it found
- **Work of a worker that died stayed "running" for an hour.** Other workers take it over after 2 to 3 minutes now. No job may therefore work
  longer than 2 minutes without a longer `Timeout` of its own.
- **One busy shop slowed everybody down.** Its payouts wait for each other, and each held a database connection. A shop gets at most a third of an
  API's connections now. A request that waits longer than 5 s for its turn gets 503 `shop_busy` with `Retry-After`: nothing was done, so send it
  again with the same `Idempotency-Key`.

## What it does not show
- How fast the staging or live server is: that needs a server of the same size that nobody else uses.
- Real providers and their limits, the network in between, a database with years of data, or more than one worker.
- An independent security test. That has to come from outside.
